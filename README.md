# dranet-vfio

DRA driver (fork of [kubernetes-sigs/dranet](https://github.com/kubernetes-sigs/dranet))
that gives KubeVirt VMs VFIO-PCI passthrough NICs — Ethernet and InfiniBand,
PF and VF alike — allocated through `resource.k8s.io/v1`. No CNI, no Multus,
no device plugin.

Driver name: `vfio.petasus.io`.

## How it works

- Hardware is discovered from sysfs: every PCI function bound to `vfio-pci`
  whose class is a network controller (`0x02xx`/`0x0c06xx`) is published —
  a vfio-pci binding already means passthrough intent. There is no driver
  configuration; selection policy lives entirely in DeviceClass CEL over the
  published attributes.

  Each device is published as a ResourceSlice device `pci-<bdf>` with the
  standard `resource.kubernetes.io/pciBusID` and
  `resource.kubernetes.io/numaNode` attributes (the NUMA node as a scalar,
  absent when the function has none) and
  `vfio.petasus.io/{nodeName,kind,linkType,vendor,deviceID,pfName,pfPciAddress,vfIndex,iommuGroup,pciClass,numaNode,deviceType,rdmaCapable}`
  (`nodeName` is the node the slice is published for, so a DeviceClass CEL
  can select a parent PF per node — CEL sees device attributes only)
  (plus, on InfiniBand functions, the fabric identity `nodeGUID`/`portGUID`
  as 16 hex digits — a VF's from the administrative GUIDs its PF netdev
  reports over rtnetlink, which are the claim's GUID while one is prepared,
  a whole PF's from sriov-daemon's record
  `/var/lib/petasus/ib-guids.json` (`--ib-guid-file`, mounted read-only),
  which also backs a VF whose PF reports zeros, and, on a whole PF, the
  record's `ibdev` as `rdmaDevice` — the RDMA device name the PF exposed
  before it was bound; unknown = attribute absent;
  plus, on VFs whose PF keeps a netdev, `pfLinkSpeedMbps`: the PF netdev's
  link speed in Mb/s as its sysfs `speed` reports it (`400000` for a 400G
  port; IPoIB on an InfiniBand PF), the line rate the VF shares with its
  siblings, not a rate of its own; absent while the link is down or the speed
  is unknown, present from the first rescan with the link up;
  plus, where the PF is a bond member (VF-LAG), `uplinkLinkSpeedMbps`: the
  bond's sysfs `speed`, the sum of its active members (a single flow still
  takes one member);
  plus, on Ethernet VFs whose PF keeps a netdev, `uplinkMtu`: the MTU of the
  link the VFs' frames leave through (the PF, or its bond), which caps
  theirs;
  plus the uplink VLAN snapshot on Ethernet VFs whose PF keeps a netdev:
  `uplink,bridge,vlanFiltering,uplinkVlans,untaggedVlan`, and
  `uplinkVlansExact` — a comma-padded full VID enumeration for CEL
  `contains(",<vid>,")` membership tests, with `uplinkVlansExactOverflow`
  as the permissive escape when the set exceeds the 64-char attribute cap).
  The host is rescanned periodically (`--rescan-interval`), so newly bound
  devices need no driver restart. Functions that share an IOMMU group with
  another vfio-bound function consume that group's single shared counter
  (counter set `iommu-group-<N>`), so the scheduler never splits a VFIO group
  across claims.

- On `NodePrepareResources` the driver validates the device (vfio-pci
  binding, network PCI class, IOMMU-group viability) and applies the claim's
  VF settings on the host — the behavior of the sriov-vfio CNI, absorbed:

  - **Ethernet VF, legacy eswitch:** MAC (with read-back verification) and
    VLAN via the PF; spoof checking on for a VF given a MAC, so it sends
    under that source MAC only (the VF's original otherwise, untouched where
    the PF does not report it); link state auto.
  - **Ethernet VF, switchdev eswitch:** the VF representor is attached to
    the bridge over the uplink (PF or its bond), with MTU inheritance,
    access-VLAN programming validated against the uplink's bridge-port
    membership (the representor keeps no other VLAN, or prepare fails), and
    per-bridge flock serialization.
  - **InfiniBand VF:** node and port GUID via the PF, both the claim's
    `guid` or else the VF's own (sriov-daemon's record, else the originals
    an earlier prepare stored, else what the PF reports), with read-back
    verification; the inventory republishes them at once. A VF whose own
    GUIDs or PF netdev are unknown is passed through untouched and fails a
    claim `guid`.
  - **Everything else** (Ethernet PF, InfiniBand PF): pure passthrough, no
    host configuration; a whole InfiniBand PF keeps its hardware GUID and
    ignores `guid`.

  An Ethernet VF option on any other function, or `guid` on an Ethernet
  function, fails prepare.

  Original VF settings are captured first and restored on
  `NodeUnprepareResources`, surviving driver restarts (bbolt, `--db-path`).

- Prepare returns one CDI device per vfio device (spec
  `/var/run/cdi/vfio.petasus.io_<claim UID>.json`, `--cdi-dir`) carrying
  `/dev/vfio/vfio` and `/dev/vfio/<iommu group>` owned by uid/gid 107 (qemu
  in virt-launcher), plus the device's attributes as KEP-5304 device
  metadata: the kubeletplugin helper writes the metadata file (a
  `v1beta1` + `v1alpha1` stream) and a CDI spec that bind-mounts it at
  `/var/run/kubernetes.io/dra-device-attributes/resourceclaims/<claim>/<request>/vfio.petasus.io-metadata.json`,
  where KubeVirt's DRA path reads `resource.kubernetes.io/pciBusID` to build
  the libvirt `<hostdev>`; a claim whose metadata the helper could not write
  fails prepare, so kubelet retries it. Kubelet injects the CDI devices into
  the containers that reference the claim, also for a pod that reuses a claim
  already prepared on the node (a replacement launcher while the old sandbox
  still exists).

- VF settings arrive per claim via the opaque device config, for an
  Ethernet VF:

  ```yaml
  config:
    - requests: ["nic"]
      opaque:
        driver: vfio.petasus.io
        parameters:
          mac: "02:00:00:aa:bb:cc"
          vlan: 1234                 # network segment ID; 0/omitted = untagged
          maxTxRate: 1000            # transmit cap, Mbit/s, as the PF rounds it; 0/omitted = uncapped
  ```

  and for an InfiniBand VF:

  ```yaml
  config:
    - requests: ["ib"]
      opaque:
        driver: vfio.petasus.io
        parameters:
          guid: "02aa00000000beef"   # node and port GUID, 16 lowercase hex digits
  ```

  Any other key fails prepare, and so does a `guid` that applies to more
  than one device of the claim.

- The metrics endpoint (`--bind-address`, `:9178`) also serves the host's
  view of the published VFs and their PF netdevs, read at scrape time:
  `dranet_vfio_pf_*` (rtnetlink read status, ethtool link state, speed,
  supported/advertised maximum, and `dranet_vfio_pf_link_info{duplex,autoneg,eswitch_mode,driver}`)
  and, per VF, its PF's VF counters (`dranet_vfio_vf_{rx,tx}_{bytes,packets}_total`,
  `dranet_vfio_vf_rx_{multicast,broadcast}_total`, drops in eswitch legacy
  mode only), `dranet_vfio_vf_max_tx_rate_mbps` and
  `dranet_vfio_vf_stats_info{counters,drops}`. VF series carry the claim
  prepared on the VF (`claim_uid`, `claim_namespace`, `claim_name`) and
  `since`, the unix second its counters count from: a successful prepare,
  the driver's first reading, or a counter reset starts a new one. Counters
  are exported for `mlx5_core`, `i40e` and `ice` PFs only (rtnetlink reports
  zeros for a driver that fills none).

KubeVirt consumes the device with `interfaces[].sriov: {}` and
`spec.networks[].resourceClaim` (`NetworkDevicesWithDRA` feature gate); the
PCI address flows through the metadata file, not a network-status
annotation.

## Deploy

Production installs the edgespray chart `deployments/dranet-vfio`.
`deployments/helm/dranet` is upstream's chart for upstream dranet (`dra.net`).
`deployments/examples/` shows DeviceClasses for SR-IOV and InfiniBand pools.

## Fork layout

The fork follows upstream `main`; the commits on top of it are the whole
difference, kept small so a sync is a plain rebase:

- `pkg/vfio/**`: inventory, VF configuration, CDI specs.
- `pkg/driver/carry.go`, `pkg/driver/vfiodevice.go`: the driver additions.
  Upstream files call them through one-line hooks and embed `carryState` /
  `CarryDeviceConfig`; apart from the per-claim `DeleteClaim` fix in
  `pod_device_config*.go`, nothing else in `pkg/driver` differs from upstream.
- `cmd/dranet-vfio`: the entry point (`cmd/dranet` stays upstream's).
- `Dockerfile.petasus`, `.github/workflows/build-push.yaml`: the image
  `quay.io/edgestack/dranet-vfio` (`main` → `dev`, `v*` tags, `latest` for the newest
  final release tag, and a `sync/*` branch → its slug). Upstream's own workflows are
  disabled in this repository.

Releases reuse upstream's newest release tag name: `vX.Y.Z` here is upstream's latest
release name on this fork's `main` (upstream `main` plus the commits above), and a
re-release moves it. The fork keeps no upstream branch or tag, so fetch upstream without
tags (`git config remote.upstream.tagOpt --no-tags`).

To sync: `git fetch --no-tags upstream main`, then
`git rebase --onto upstream/main <previous upstream base> main`; conflicts
can only come from the hook lines.

The upstream dranet documentation below describes the inherited machinery.

---

# DRANET: DRA Kubernetes Network Driver

DRANET is a Kubernetes Network Driver that uses Dynamic Resource Allocation
(DRA) to deliver high-performance networking for demanding applications in
Kubernetes.

## Key Features

- **DRA Integration:** Leverages the power of Kubernetes' Dynamic Resource
  Allocation.
- **High-Performance Networking:** Designed for demanding workloads like AI/ML
  applications.
- **Simplified Management:** Easy to deploy and manage.
- **Enhanced Efficiency:** Optimizes resource utilization for improved overall
  performance.
- **Cluster-Wide Scalability:**  Effectively manages network resources across a
  large number of nodes for seamless operation in Kubernetes deployments.

Our research paper, **"[The Kubernetes Network Driver Model: A Composable Architecture for High-Performance Networking](/site/static/docs/kubernetes_network_driver_model_dranet_paper.pdf)"**, provides a deep dive into the DRANET model and its impact.

<p align="center">
<img src="site/static/images/nccl_all_gather_results.png" width="400" height="300">   <img src="site/static/images/nccl_all_reduce_results.png" width="400" height="300">
</p>

The key findings include:

- **Up to 60% Bandwidth Increase:** By enabling topology-aware scheduling of GPUs and NICs, DRANET boosts bus bandwidth by up to 59.6% for `all_gather` and 58.1% for `all_reduce` operations in distributed AI/ML workloads.
- **Operational Simplicity:** The paper demonstrates how the KND model used by DRANET drastically simplifies the management of high-performance hardware, replacing fragile, multi-component chains with a clean, composable architecture.

## How It Works

The DRANET driver communicates with the Kubelet through the [DRA
API](https://github.com/kubernetes/kubernetes/blob/3bec2450efd29787df0f27415de4e8049979654f/staging/src/k8s.io/kubelet/pkg/apis/dra/v1beta1/api.proto)
and with the Container Runtime via [NRI](https://github.com/containerd/nri).
This architectural approach ensures robust supportability and minimizes
complexity, making it fully compatible with existing CNI plugins in your
cluster.

Upon the creation of a Pod's network namespaces, the Container Runtime initiates
a GRPC call to DRANET via NRI to execute the necessary network configurations.

A more detailed diagram illustrating this process can be found in our
documentation: [How It
Works](https://dranet.sigs.k8s.io/docs/concepts/howitworks/).

## Quick Start

To get started with DRANET, your Kubernetes cluster needs to have [Dynamic
Resource Allocation (DRA)
enabled](https://kubernetes.io/docs/concepts/scheduling-eviction/dynamic-resource-allocation/).
DRA is stable since Kubernetes v1.35 and enabled by default. 

![](site/static/images/dranet.gif)

### Kubernetes Cluster with DRA

#### KIND

If you are using
[KIND](https://github.com/kubernetes-sigs/kind?tab=readme-ov-file#installation-and-usage),
you can create a cluster with the following configuration:

```yaml
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
- role: control-plane
  image: kindest/node:v1.37.0
- role: worker
  image: kindest/node:v1.37.0
- role: worker
  image: kindest/node:v1.37.0
```

Then to create the cluster:

```sh
kind create cluster --config kind.yaml
```

#### Google Cloud (GKE)

For instructions on setting up DRA on GKE, refer to the official documentation:
[Set up Dynamic Resource
Allocation](https://cloud.google.com/kubernetes-engine/docs/how-to/set-up-dra)

### Installation

Install the latest stable version of DRANET using the provided manifest:

```sh
kubectl apply -f https://raw.githubusercontent.com/kubernetes-sigs/dranet/refs/heads/main/install.yaml
```

or using the Helm chart:

```sh
helm install -n kube-system dranet oci://registry.k8s.io/networking/charts/dranet --version v1.4.0
```

For available configuration options, see the [chart README](deployments/helm/dranet/README.md).

DRANET persists prepared pod device configuration in a local bbolt database so
NRI hooks can continue initialization after a driver restart. The default DB
path is `/var/run/dranet/dranet.db`, so deployment manifests must mount
`/var/run/dranet` as writable storage (hostPath with `DirectoryOrCreate` in the
provided manifests).

You can override the DB path with `--db-path`; set it to an empty
string to disable persistence and use in-memory state.

### How to Use It

Once DRANET is running, you can inspect the network interfaces and their
attributes published by the drivers. Users can then create `DeviceClasses`,
`ResourceClaims`, and/or `ResourceClaimTemplates` to schedule pods and allocate
network devices.

For examples of how to use DRANET with `DeviceClass` and `ResourceClaim` to
attach network interfaces to pods, please refer to the [Quick Start
guide](https://dranet.sigs.k8s.io/docs/quick-start).


## Contributing

We welcome your contributions! Please check out our [CONTRIBUTING.md](CONTRIBUTING.md) for more information.

## Further Reading

Explore more concepts and advanced topics:

* **Design:** Understand the architectural choices behind DRANET:
  [Design](https://dranet.sigs.k8s.io/docs/concepts/howitworks)
* **RDMA:** Learn about RDMA components in Linux and their interplay:
  [RDMA](https://dranet.sigs.k8s.io/docs/concepts/rdma)
* **References:** A list of relevant Kubernetes Enhancement Proposals (KEPs) and
  presentations:
  [References](https://dranet.sigs.k8s.io/docs/concepts/references)
