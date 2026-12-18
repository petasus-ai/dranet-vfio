/*
Copyright The Kubernetes Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package driver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/vishvananda/netlink"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	drapbv1 "k8s.io/kubelet/pkg/apis/dra/v1"
	drapbv1beta1 "k8s.io/kubelet/pkg/apis/dra/v1beta1"
	"k8s.io/utils/ptr"
	"k8s.io/utils/set"
	"sigs.k8s.io/dranet/pkg/vfio"
	"sigs.k8s.io/dranet/pkg/vfio/cdi"
)

// withoutHostRDMADevicesCarry runs f with an empty tmpfs over the host's
// /dev/infiniband. buildRDMAConfig stats rdma_cm and the device's uverbs nodes
// there, and a test must read the same thing on a host with RDMA hardware as
// on one without. The caller's subprocess needs its own mount namespace
// (syscall.CLONE_NEWNS), so the mount ends with it.
func withoutHostRDMADevicesCarry(f func(*testing.T)) func(*testing.T) {
	return func(t *testing.T) {
		dir := filepath.Dir(rdmaCmPath)
		if _, err := os.Stat(dir); err == nil {
			if err := syscall.Mount("tmpfs", dir, "tmpfs", 0, ""); err != nil {
				t.Fatalf("failed to hide the host's %s: %v", dir, err)
			}
		}
		if _, err := os.Stat(rdmaCmPath); err == nil {
			t.Fatalf("%s is still visible to the test", rdmaCmPath)
		}
		f(t)
	}
}

// fullCarryDeviceConfig populates every carried field for the checkpoint
// wire-format fixture (fullDeviceConfig).
func fullCarryDeviceConfig() CarryDeviceConfig {
	return CarryDeviceConfig{
		VfioPCIAddress: "0000:01:08.2",
		VfioState: &vfio.HostState{
			Mode:    vfio.ModeLegacy,
			VfPci:   "0000:01:08.2",
			PfPci:   "0000:01:00.0",
			PfName:  "ens1f0",
			VfIndex: 2,
			Vlan:    3001,
			OrigMAC: "02:00:00:00:00:03",
			// Known false: stored, not left out.
			OrigSpoofchk: ptr.To(false),
			OrigNodeGUID: "0a00000100000001",
			OrigPortGUID: "0a00000100000002",
		},
		VfioDevices: []LinuxDevice{{
			Path:     "/dev/vfio/12",
			Type:     "c",
			Major:    509,
			Minor:    1,
			FileMode: 0o660,
			UID:      107,
			GID:      107,
		}},
		CDIDeviceID: "vfio.petasus.io/vfio=uid_nic_pci-0000-01-08-2",
	}
}

func TestWatchHealthStatusHoldsTheStream(t *testing.T) {
	defer func(interval time.Duration) { carryHealthReportInterval = interval }(carryHealthReportInterval)
	carryHealthReportInterval = 20 * time.Millisecond

	np := &NetworkDriver{}
	ctx, cancel := context.WithCancel(context.Background())
	reports := make(chan kubeletplugin.DeviceHealthReport)
	done := make(chan error, 1)
	go func() { done <- np.WatchHealthStatus(ctx, reports) }()

	// The report is re-sent, so the helper never sees a stale stream.
	for i := 0; i < 2; i++ {
		select {
		case <-reports:
		case <-time.After(time.Second):
			t.Fatalf("health report %d not sent", i+1)
		}
	}
	select {
	case err := <-done:
		t.Fatalf("WatchHealthStatus returned %v before the stream was closed", err)
	default:
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("WatchHealthStatus returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("WatchHealthStatus did not return after the stream was closed")
	}
}

// A checkpointed vfio device the inventory has not scanned yet (driver
// restart) must fail the prepare, not reach the upstream stored-config
// shortcut that would answer without the CDI device.
func TestPrepareCarryDeviceBeforeInventoryScan(t *testing.T) {
	np := &NetworkDriver{podConfigStore: mustNewPodConfigStore(), netdb: newFakeInventoryDB()}
	podUID := types.UID("pod-a")
	cfg := testVfioDeviceConfig("vfio.petasus.io/vfio=uid_nic_dev")
	cfg.VfioPCIAddress = "0000:01:08.2"
	if err := np.podConfigStore.SetDeviceConfig(podUID, "pci-0000-01-08-2", cfg); err != nil {
		t.Fatalf("SetDeviceConfig: %v", err)
	}
	result := resourceapi.DeviceRequestAllocationResult{Device: "pci-0000-01-08-2", Request: "nic"}
	handled, err := np.prepareCarryDevice(context.Background(), &resourceapi.ResourceClaim{}, podUID, result, &carryClaim{})
	if !handled || err == nil {
		t.Errorf("prepareCarryDevice() = %v, %v; want handled with an error", handled, err)
	}
	handled, _ = np.prepareCarryDevice(context.Background(), &resourceapi.ResourceClaim{}, "pod-b", result, &carryClaim{})
	if handled {
		t.Error("a device no pod prepared went to the vfio path")
	}
}

// A claim whose VF was reallocated before its unprepare leaves the VF to the
// new claim; the last owner restores it, and a failed restore fails only the
// first unprepare.
func TestUnprepareRestoresOnlyTheLastOwner(t *testing.T) {
	np := &NetworkDriver{
		podConfigStore: mustNewPodConfigStore(),
		carryState: carryState{
			vfioConfigurer:     vfio.NewConfigurer(nil, nil, ""),
			vfioCDI:            &cdi.Writer{DriverName: "vfio.petasus.io", SpecDir: t.TempDir()},
			vfioRestoreRetried: set.New[types.UID](),
		},
	}
	// An unknown mode makes Restore fail without touching the host.
	failing := &vfio.HostState{Mode: "unknown", VfPci: "0000:01:08.2"}
	for pod, claim := range map[types.UID]string{"old-pod": "old-nic", "new-pod": "new-nic"} {
		if err := np.podConfigStore.SetDeviceConfig(pod, "pci-0000-01-08-2", DeviceConfig{
			Claim:             types.NamespacedName{Namespace: "ns", Name: claim},
			CarryDeviceConfig: CarryDeviceConfig{VfioPCIAddress: "0000:01:08.2", VfioState: failing},
		}); err != nil {
			t.Fatal(err)
		}
	}
	unprepare := func(name string) error {
		return np.unprepareResourceClaim(context.Background(), kubeletplugin.NamespacedObject{
			NamespacedName: types.NamespacedName{Namespace: "ns", Name: name}, UID: types.UID(name + "-uid"),
		})
	}

	if err := unprepare("old-nic"); err != nil {
		t.Fatalf("unprepare of the claim the VF moved away from restored it: %v", err)
	}
	if err := unprepare("new-nic"); err == nil {
		t.Fatal("first unprepare with a failed restore succeeded, want an error so kubelet retries")
	}
	if _, ok := np.podConfigStore.GetDeviceConfig("new-pod", "pci-0000-01-08-2"); !ok {
		t.Fatal("a failed unprepare dropped the entry it has to retry")
	}
	if err := unprepare("new-nic"); err != nil {
		t.Fatalf("second unprepare = %v, want the claim let go", err)
	}
	if _, ok := np.podConfigStore.GetDeviceConfig("new-pod", "pci-0000-01-08-2"); ok {
		t.Fatal("the claim's entry is still stored after it was let go")
	}
}

// Unprepare of an InfiniBand VF has the inventory republish its GUIDs, the
// restore failed or not.
func TestUnprepareRepublishesRestoredGUIDs(t *testing.T) {
	inventory := newFakeInventoryDB()
	np := &NetworkDriver{
		podConfigStore: mustNewPodConfigStore(),
		netdb:          inventory,
		carryState: carryState{
			vfioConfigurer:     vfio.NewConfigurer(nil, nil, ""),
			vfioCDI:            &cdi.Writer{DriverName: "vfio.petasus.io", SpecDir: t.TempDir()},
			vfioRestoreRetried: set.New[types.UID](),
		},
	}
	// Without a PF name the restore fails before it reaches the host.
	if err := np.podConfigStore.SetDeviceConfig("pod-a", "pci-0000-0c-00-2", DeviceConfig{
		Claim: types.NamespacedName{Namespace: "ns", Name: "vm-ib"},
		CarryDeviceConfig: CarryDeviceConfig{
			VfioPCIAddress: "0000:0c:00.2",
			VfioState:      &vfio.HostState{Mode: vfio.ModeInfiniband, VfPci: "0000:0c:00.2", OrigNodeGUID: "0a00000100000001", OrigPortGUID: "0a00000100000002"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	claim := kubeletplugin.NamespacedObject{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "vm-ib"}, UID: "ib-uid"}
	if err := np.unprepareResourceClaim(context.Background(), claim); err == nil {
		t.Fatal("first unprepare with a failed restore succeeded")
	}
	if got := inventory.rescanCalls.Load(); got != 1 {
		t.Fatalf("rescans = %d, want 1", got)
	}
}

// A claim whose checkpoint cannot be deleted fails its unprepare and keeps
// its entry: kubelet retries, and a restart never reloads an owner of the VF
// that kubelet considers gone.
func TestUnprepareFailsWhileTheCheckpointKeepsTheClaim(t *testing.T) {
	cp := &failingDeleteCheckpointer{Checkpointer: newTestBoltCheckpointer(t), err: fmt.Errorf("disk full")}
	store, err := newPodConfigStoreWithCheckpointer(cp)
	if err != nil {
		t.Fatal(err)
	}
	np := &NetworkDriver{
		podConfigStore: store,
		carryState: carryState{
			vfioConfigurer:     vfio.NewConfigurer(nil, nil, ""),
			vfioCDI:            &cdi.Writer{DriverName: "vfio.petasus.io", SpecDir: t.TempDir()},
			vfioRestoreRetried: set.New[types.UID](),
		},
	}
	if err := store.SetDeviceConfig("pod-a", "pci-0000-01-08-2", DeviceConfig{
		Claim: types.NamespacedName{Namespace: "ns", Name: "vm-nic"},
		CarryDeviceConfig: CarryDeviceConfig{
			VfioPCIAddress: "0000:01:08.2",
			VfioState:      &vfio.HostState{Mode: vfio.ModePassthrough, VfPci: "0000:01:08.2"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	claim := kubeletplugin.NamespacedObject{
		NamespacedName: types.NamespacedName{Namespace: "ns", Name: "vm-nic"},
		UID:            "claim-uid",
	}

	if err := np.unprepareResourceClaim(context.Background(), claim); err == nil {
		t.Fatal("unprepare succeeded although the checkpoint kept the claim")
	}
	if _, ok := store.GetDeviceConfig("pod-a", "pci-0000-01-08-2"); !ok {
		t.Fatal("the failed unprepare dropped the entry it has to retry")
	}
	cp.err = nil
	if err := np.unprepareResourceClaim(context.Background(), claim); err != nil {
		t.Fatalf("retried unprepare: %v", err)
	}
	if _, ok := store.GetDeviceConfig("pod-a", "pci-0000-01-08-2"); ok {
		t.Fatal("the claim's entry is still stored after the retry")
	}
}

// metadataPlugin prepares every claim with one device carrying metadata, as
// prepareVfioDevice does.
type metadataPlugin struct{}

func (metadataPlugin) PrepareResourceClaims(_ context.Context, claims []*resourceapi.ResourceClaim) (map[types.UID]kubeletplugin.PrepareResult, error) {
	pci := "0000:01:08.2"
	results := map[types.UID]kubeletplugin.PrepareResult{}
	for _, claim := range claims {
		results[claim.UID] = kubeletplugin.PrepareResult{Devices: []kubeletplugin.Device{{
			Requests:     []string{"nic"},
			PoolName:     "node1",
			DeviceName:   "pci-0000-01-08-2",
			CDIDeviceIDs: []string{"vfio.petasus.io/vfio=" + string(claim.UID) + "_nic_pci-0000-01-08-2"},
			Metadata: &kubeletplugin.DeviceMetadata{Attributes: map[string]resourceapi.DeviceAttribute{
				"resource.kubernetes.io/pciBusID": {StringValue: &pci},
			}},
		}}}
	}
	return results, nil
}

func (metadataPlugin) UnprepareResourceClaims(context.Context, []kubeletplugin.NamespacedObject) (map[types.UID]error, error) {
	return nil, nil
}

func (metadataPlugin) HandleError(context.Context, error, string) {}

func (metadataPlugin) WatchHealthStatus(ctx context.Context, _ chan<- kubeletplugin.DeviceHealthReport) error {
	<-ctx.Done()
	return nil
}

// The helper only logs a failed metadata write; with this driver's options the
// claim fails prepare instead of staying prepared without the PCI address
// virt-launcher reads.
func TestPrepareFailsWhenTheDeviceMetadataIsNotWritten(t *testing.T) {
	for name, writeErr := range map[string]error{"written": nil, "full": syscall.ENOSPC} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "vm-nic", UID: "claim-uid"},
				Status:     resourceapi.ResourceClaimStatus{Allocation: &resourceapi.AllocationResult{}},
			}
			np := &NetworkDriver{driverName: "vfio.petasus.io", carryState: carryState{cdiDir: filepath.Join(dir, "cdi")}}
			opts := append(np.carryKubeletOptions(),
				kubeletplugin.DriverName(np.driverName),
				kubeletplugin.NodeName("node1"),
				kubeletplugin.KubeClient(fake.NewClientset(claim)),
				kubeletplugin.RegistrationService(false),
				kubeletplugin.PluginDataDirectoryPath(dir),
				kubeletplugin.MetadataFileOps(kubeletplugin.MetadataFileOperations{
					WriteFile: func(name string, data []byte, perm os.FileMode) error {
						if writeErr != nil {
							return writeErr
						}
						return os.WriteFile(name, data, perm)
					},
				}),
			)
			helper, err := kubeletplugin.Start(t.Context(), metadataPlugin{}, opts...)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			defer helper.Stop()
			conn, err := grpc.NewClient("unix://"+filepath.Join(dir, "dra.sock"), grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()

			resp, err := drapbv1.NewDRAPluginClient(conn).NodePrepareResources(t.Context(), &drapbv1.NodePrepareResourcesRequest{
				Claims: []*drapbv1.Claim{{Namespace: "ns", Name: "vm-nic", Uid: "claim-uid"}},
			})
			if err != nil {
				t.Fatalf("NodePrepareResources: %v", err)
			}
			got := resp.GetClaims()["claim-uid"]
			if writeErr != nil {
				if !strings.Contains(got.GetError(), "metadata was not written") {
					t.Fatalf("claim result %v, want a metadata error", got)
				}
				return
			}
			if got.GetError() != "" || len(got.GetDevices()) != 1 {
				t.Fatalf("claim result %v, want the device prepared", got)
			}
			if ids := got.GetDevices()[0].GetCdiDeviceIds(); !slices.Contains(ids, "vfio.petasus.io/metadata=claim-uid_nic") {
				t.Fatalf("CDI devices %v lack the metadata device", ids)
			}
		})
	}
}

// A kubelet on the v1beta1 API gets the same per-claim failure; a claim
// already failed, or prepared without devices, is left alone.
func TestRequireDeviceMetadataV1beta1(t *testing.T) {
	device := func(ids ...string) []*drapbv1beta1.Device {
		return []*drapbv1beta1.Device{{RequestNames: []string{"nic"}, CdiDeviceIds: ids}}
	}
	resp := &drapbv1beta1.NodePrepareResourcesResponse{Claims: map[string]*drapbv1beta1.NodePrepareResourceResponse{
		"missing": {Devices: device("vfio.petasus.io/vfio=missing_nic_dev")},
		"written": {Devices: device("vfio.petasus.io/vfio=written_nic_dev", "vfio.petasus.io/metadata=written_nic")},
		"failed":  {Error: "prepare failed"},
		"empty":   {},
	}}
	handler := func(context.Context, any) (any, error) { return resp, nil }
	if _, err := requireDeviceMetadata("vfio.petasus.io")(context.Background(), nil, &grpc.UnaryServerInfo{}, handler); err != nil {
		t.Fatal(err)
	}
	for uid, want := range map[string]string{"missing": "metadata was not written", "written": "", "failed": "prepare failed", "empty": ""} {
		got := resp.Claims[uid].GetError()
		if want == "" && got != "" || want != "" && !strings.Contains(got, want) {
			t.Errorf("claim %s: error %q, want %q", uid, got, want)
		}
	}
}

// telemetryVF is the one published VF of the telemetry tests.
var telemetryVF = vfio.Spec{
	PCIAddress: "0000:01:08.2", PFPCIAddress: "0000:01:00.1", PFName: "enp1s0f1np1",
	VFIndex: 2, Kind: vfio.KindVF, LinkType: vfio.LinkTypeEthernet,
}

const telemetryDevice = "pci-0000-01-08-2"

// telemetryNetlink is a switchdev PF whose VF 2 counts received bytes.
type telemetryNetlink struct {
	vfio.NetlinkOps
	mu      sync.Mutex
	rxBytes uint64
}

func (n *telemetryNetlink) LinkGetVfStats(string) (*vfio.PfVfStats, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return &vfio.PfVfStats{
		OperState: netlink.OperUp,
		VFs:       map[int]vfio.VfStats{0: {}, 1: {}, 2: {RxBytes: n.rxBytes}},
	}, nil
}

func (n *telemetryNetlink) DevLinkGetEswitchMode(string) (string, error) { return "switchdev", nil }

func (n *telemetryNetlink) receive(bytes uint64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.rxBytes += bytes
}

type telemetrySysfs struct{ vfio.SysfsOps }

func (telemetrySysfs) GetDriver(string) (string, error) { return "mlx5_core", nil }

type noEthtool struct{}

func (noEthtool) GetLink(string) (vfio.EthtoolLink, error) {
	return vfio.EthtoolLink{}, errors.New("ethtool family not available")
}

// telemetryDriver is a driver over store whose telemetry reads fake host
// state for telemetryVF.
func telemetryDriver(t *testing.T, store *PodConfigStore) (*NetworkDriver, *telemetryNetlink) {
	host := &telemetryNetlink{}
	np := &NetworkDriver{
		podConfigStore: store,
		carryState: carryState{
			vfioConfigurer:     vfio.NewConfigurer(nil, nil, ""),
			vfioCDI:            &cdi.Writer{DriverName: "vfio.petasus.io", SpecDir: t.TempDir()},
			vfioRestoreRetried: set.New[types.UID](),
		},
	}
	np.vfioTelemetry = vfio.NewTelemetry(vfio.TelemetryConfig{
		Specs:   func() []vfio.Spec { return []vfio.Spec{telemetryVF} },
		Holders: np.vfioHolders,
		Sysfs:   telemetrySysfs{},
		Netlink: host,
		Ethtool: noEthtool{},
	})
	return np, host
}

func telemetryEntry(claim types.NamespacedName, claimUID string) DeviceConfig {
	return DeviceConfig{
		Claim: claim,
		CarryDeviceConfig: CarryDeviceConfig{
			VfioPCIAddress: telemetryVF.PCIAddress,
			VfioState:      &vfio.HostState{Mode: vfio.ModePassthrough, VfPci: telemetryVF.PCIAddress},
			CDIDeviceID:    "vfio.petasus.io/vfio=" + claimUID + "_nic_" + telemetryDevice,
		},
	}
}

// vfStatsLabels returns the labels of every dranet_vfio_vf_stats_info
// series of one scrape.
func vfStatsLabels(t *testing.T, c prometheus.Collector) []map[string]string {
	t.Helper()
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(c)
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	var out []map[string]string
	for _, mf := range mfs {
		if mf.GetName() != "dranet_vfio_vf_stats_info" {
			continue
		}
		for _, m := range mf.GetMetric() {
			labels := map[string]string{}
			for _, lp := range m.GetLabel() {
				labels[lp.GetName()] = lp.GetValue()
			}
			out = append(out, labels)
		}
	}
	return out
}

// The driver registers the telemetry with the registry the metrics endpoint
// serves, for a vfio inventory only.
func TestInitCarryRegistersTheVfioTelemetry(t *testing.T) {
	np := &NetworkDriver{driverName: "vfio.petasus.io", netdb: vfio.New("node-1")}
	np.initCarry()
	if np.vfioTelemetry == nil {
		t.Fatal("no telemetry for a vfio inventory")
	}
	if np.vfioConfigurer.GUIDRecord == nil {
		t.Error("the configurer does not read the inventory's GUID record")
	}
	if !prometheus.Unregister(np.vfioTelemetry) {
		t.Error("the telemetry is not registered with the default registry")
	}

	other := &NetworkDriver{driverName: "vfio.petasus.io", netdb: newFakeInventoryDB()}
	other.initCarry()
	if other.vfioTelemetry != nil {
		t.Error("telemetry for an inventory without vfio specs")
	}
}

// After a restart the checkpoint alone names a VF's holder, the claim UID
// taken from the entry's CDI device; two entries for one VF name none.
func TestVfioTelemetryClaimLabelsFromCheckpoint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	store, err := NewPodConfigStore(path)
	if err != nil {
		t.Fatal(err)
	}
	claim := types.NamespacedName{Namespace: "vm-ns", Name: "vm-nic"}
	if err := store.SetDeviceConfig("pod-a", telemetryDevice, telemetryEntry(claim, "6f1c0b9e-uid")); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := NewPodConfigStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	np, _ := telemetryDriver(t, restarted)

	if n := testutil.CollectAndCount(np.vfioTelemetry, "dranet_vfio_vf_stats_info"); n != 1 {
		t.Fatalf("stats_info series = %d, want 1", n)
	}
	got := vfStatsLabels(t, np.vfioTelemetry)
	if len(got) != 1 || got[0]["claim_uid"] != "6f1c0b9e-uid" || got[0]["claim_namespace"] != "vm-ns" || got[0]["claim_name"] != "vm-nic" {
		t.Fatalf("stats_info labels = %v, want the checkpointed claim", got)
	}

	stale := types.NamespacedName{Namespace: "vm-ns", Name: "old-nic"}
	if err := restarted.SetDeviceConfig("pod-old", telemetryDevice, telemetryEntry(stale, "0a9d-uid")); err != nil {
		t.Fatal(err)
	}
	got = vfStatsLabels(t, np.vfioTelemetry)
	if len(got) != 1 || got[0]["claim_uid"] != "" || got[0]["claim_namespace"] != "" || got[0]["claim_name"] != "" {
		t.Fatalf("stats_info labels = %v, want no claim for a VF two entries name", got)
	}
}

// Scrapes run alongside prepares and unprepares of the VF; once the last
// claim is unprepared the VF has no holder.
func TestVfioTelemetryScrapeDuringUnprepare(t *testing.T) {
	np, host := telemetryDriver(t, mustNewPodConfigStore())
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(np.vfioTelemetry)
	stop, scraped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(scraped)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := reg.Gather(); err != nil {
				t.Errorf("gather: %v", err)
				return
			}
		}
	}()
	churn := func() error {
		for i := range 50 {
			uid := fmt.Sprintf("claim-%d", i)
			claim := types.NamespacedName{Namespace: "vm-ns", Name: fmt.Sprintf("vm-nic-%d", i)}
			if err := np.podConfigStore.SetDeviceConfig(types.UID(fmt.Sprintf("pod-%d", i)), telemetryDevice, telemetryEntry(claim, uid)); err != nil {
				return err
			}
			np.vfioTelemetry.StartClaim(telemetryVF, uid)
			host.receive(1500)
			if err := np.unprepareResourceClaim(context.Background(), kubeletplugin.NamespacedObject{NamespacedName: claim, UID: types.UID(uid)}); err != nil {
				return err
			}
		}
		return nil
	}
	err := churn()
	close(stop)
	<-scraped
	if err != nil {
		t.Fatal(err)
	}
	got := vfStatsLabels(t, np.vfioTelemetry)
	if len(got) != 1 || got[0]["claim_uid"] != "" || got[0]["claim_name"] != "" {
		t.Fatalf("stats_info labels = %v, want an unheld VF", got)
	}
}
