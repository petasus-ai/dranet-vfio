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

// dranet-vfio runs the upstream driver as vfio.petasus.io with the vfio-pci
// inventory in place of the netdev one; cmd/dranet stays upstream's.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"sigs.k8s.io/dranet/pkg/driver"
	"sigs.k8s.io/dranet/pkg/vfio"
	"sigs.k8s.io/dranet/pkg/vfio/cdi"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	nodeutil "k8s.io/component-helpers/node/util"
	"k8s.io/klog/v2"
)

const (
	driverName = "vfio.petasus.io"
)

var (
	hostnameOverride string
	kubeconfig       string
	bindAddress      string
	dbPath           string
	rescanInterval   time.Duration
	ibGuidFile       string
	vfLockDir        string
	cdiDir           string

	kubeletRootDir string

	// revision is the source commit, set at build time with -ldflags -X.
	revision = "unknown"
)

func init() {
	flag.StringVar(&kubeconfig, "kubeconfig", "", "absolute path to the kubeconfig file")
	// Host network: dranet-macvtap serves :9177 on the same nodes.
	flag.StringVar(&bindAddress, "bind-address", ":9178", "The IP address and port for the metrics and healthz server to serve on")
	flag.StringVar(&hostnameOverride, "hostname-override", "", "If non-empty, will be used as the name of the Node the driver runs on. If unset, the node name is assumed to be the same as the node's hostname.")
	flag.StringVar(&dbPath, "db-path", filepath.Join("/var/run/dranet-vfio", "state.db"), "Path to the persistent bbolt database file. Set to an empty string to disable persistence and use in-memory state.")
	flag.DurationVar(&rescanInterval, "rescan-interval", 30*time.Second, "How often the host's vfio-pci bindings are rescanned and republished.")
	flag.StringVar(&ibGuidFile, "ib-guid-file", vfio.DefaultIbGuidFile, "sriov-daemon's InfiniBand GUID record; the source of nodeGUID/portGUID for vfio-bound InfiniBand functions whose PF reports none. Empty disables it.")
	flag.StringVar(&vfLockDir, "vf-lock-dir", "/var/run/dranet-vfio", "Directory holding the per-bridge flock files serializing the driver's bridge-VLAN edits; a host directory, so the locks outlive driver restarts.")
	flag.StringVar(&cdiDir, "cdi-dir", cdi.DefaultSpecDir, "Directory the container runtime reads generated CDI specs from; it must be the same directory on the host.")
	flag.StringVar(&kubeletRootDir, "kubelet-root-dir", "/var/lib/kubelet", "The kubelet data directory (its --root-dir). The driver's registration socket lives under <dir>/plugins_registry and its dra.sock under <dir>/plugins/<driver-name>. Set this to match the kubelet --root-dir on clusters that relocate it.")

	flag.Usage = func() {
		fmt.Fprint(os.Stderr, "Usage: dranet-vfio [options]\n\n")
		flag.PrintDefaults()
	}
}

func main() {
	klog.InitFlags(nil)
	flag.Parse()

	klog.Infof("%s revision %s go %s", driverName, revision, runtime.Version())
	flag.VisitAll(func(f *flag.Flag) {
		klog.Infof("FLAG: --%s=%q", f.Name, f.Value)
	})

	var config *rest.Config
	var err error
	if kubeconfig != "" {
		config, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
	} else {
		config, err = rest.InClusterConfig()
	}
	if err != nil {
		klog.Fatalf("can not create client-go configuration: %v", err)
	}

	// use protobuf for better performance at scale
	// https://kubernetes.io/docs/reference/using-api/api-concepts/#alternate-representations-of-resources
	config.AcceptContentTypes = "application/vnd.kubernetes.protobuf,application/json"
	config.ContentType = "application/vnd.kubernetes.protobuf"

	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		klog.Fatalf("can not create client-go client: %v", err)
	}

	nodeName, err := nodeutil.GetHostname(hostnameOverride)
	if err != nil {
		klog.Fatalf("can not obtain the node name, use the hostname-override flag if you want to set it to a specific value: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	// Trap signals for graceful shutdown.
	signalCh := make(chan os.Signal, 1)
	signal.Notify(signalCh, syscall.SIGINT, syscall.SIGTERM)

	// If dbPath is empty the store is in-memory only; otherwise it is backed
	// by a bbolt checkpoint at that path.
	store, err := driver.NewPodConfigStore(dbPath)
	if err != nil {
		klog.Fatalf("failed to initialize pod config store: %v", err)
	}
	defer store.Close()

	db := vfio.New(nodeName, vfio.WithRescanInterval(rescanInterval), vfio.WithIbGuidFile(ibGuidFile))
	vfioDriver := driver.New(driverName, clientset, nodeName, store,
		driver.WithKubeletRootDir(kubeletRootDir), driver.WithVFLockDir(vfLockDir),
		driver.WithCDIDir(cdiDir), driver.WithInventory(db))

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthz(map[string]func() error{"dra": vfioDriver.CheckDRA, "nri": vfioDriver.CheckNRI}))
	mux.Handle("/metrics", promhttp.Handler())
	// Bind before the driver starts, so a port still held by the previous pod
	// stops this process before it accepts any claim; kubelet restarts it.
	if _, err := startMetricsServer(bindAddress, mux, func(err error) {
		klog.Fatalf("metrics/healthz server on %s stopped: %v", bindAddress, err)
	}); err != nil {
		klog.Fatalf("Failed to start the metrics/healthz server: %v", err)
	}

	if err := vfioDriver.Start(ctx); err != nil {
		klog.Fatalf("driver failed to start: %v", err)
	}
	defer vfioDriver.Stop(cancel)

	klog.Info("driver started")

	select {
	case sig := <-signalCh:
		klog.Infof("Received shutdown signal: %q. Initiating graceful shutdown...", sig)
	case <-ctx.Done():
		klog.Info("Context cancelled. Initiating graceful shutdown...")
	}
}

// healthz fails with the reasons of the checks that do. As upstream's,
// ?exclude=<name> leaves a check out: a liveness probe that excludes them all
// asks only whether the process answers.
func healthz(checks map[string]func() error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		excluded := r.URL.Query()["exclude"]
		var errs []error
		for name, check := range checks {
			if !slices.Contains(excluded, name) {
				errs = append(errs, check())
			}
		}
		if err := errors.Join(errs...); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
		}
	}
}

// startMetricsServer binds addr and serves handler on it in the background.
// A bind failure is returned to the caller. Any error that stops the server,
// other than http.ErrServerClosed from a Shutdown, is passed to onServeError.
func startMetricsServer(addr string, handler http.Handler, onServeError func(error)) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", addr, err)
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			onServeError(err)
		}
	}()
	return ln, nil
}
