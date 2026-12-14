# Resource alignment beyond CPU and GPU: recommendations

Draft proposal, December 2026. Upstream facts are checked against Kubernetes v1.37 (the latest
release when this was written; v1.38 is at release candidate) and the current Linux docs.

This doc decides what, if anything, `numacheck serve` should report beyond its v1 metric set. It
covers CPU, memory, GPU, network, and devices allocated through Dynamic Resource Allocation (DRA).
Every proposal is a draft delta for a future version 2 of the agent's metric interface. Nothing here
changes v1 or the deployment model.

Two terms recur. **v1** is the agent's planned v1 metric set and flags, summarized in the baseline
table below. Only the two self-health metrics ship today; the container metrics are specified but
not yet implemented. **v2** is a future revision of that interface, which maintainers accept as a
whole. The
**deployment model** is how the agent runs today: no RBAC, `automountServiceAccountToken: false`,
and read-only hostPaths.

## Baseline: what v1 answers

The agent serves two audiences, and every proposal below is judged against their questions:

- **App owner:** is my container aligned, and if not, why?
- **Fleet operator:** what fraction of workloads and nodes are misaligned, and where?

As specified, v1 answers both for CPUs and NVIDIA device-plugin GPUs. Every container metric
carries the common labels `node`, `namespace`, `pod`, `container`, and stays additive under
`sum by`.

| Metric | Type | Extra labels | Meaning |
|---|---|---|---|
| `numacheck_container_numa_aligned` | gauge 0/1 | `cpu_pinning` = `exclusive`\|`shared` | 1 iff the container's cpuset and every allocated GPU sit on one NUMA node. |
| `numacheck_container_numa_nodes` | gauge | `resource` = `cpu`\|`gpu` | NUMA nodes spanned by the container's CPUs or GPUs. Explains *why* a container is misaligned. |
| `numacheck_container_memory_bytes` | gauge | `locality` = `local`\|`remote` | Container memory from cgroup v2 `memory.numa_stat`, on vs. off the CPUs' NUMA nodes. |
| `numacheck_scan_errors_total` | counter | `source` = `cri`\|`cgroup`\|`podresources`\|`sysfs` | Scan failures by source. |
| `numacheck_last_successful_scan_timestamp_seconds` | gauge | `node` only | Time of the last successful scan. |

The data sources are CRI, cgroup v2, sysfs, and the kubelet PodResources API. The agent does not
call the Kubernetes API server, does not read `/proc/<pid>`, and does not `exec`. A GPU is a
PodResources device whose resource name is `nvidia.com/gpu`.

A new metric or label has to clear four bars:

1. It answers one of the two questions above.
2. Neither v1 nor PromQL over v1 already answers it.
3. The agent can read it with v1 privilege. If it can't, the proposal names the privilege it adds.
4. Its labels are bounded: a finite enum or one of the common labels.

## How each class is assessed

Each section below states (a) the question v1 can't answer, (b) the data source, (c) whether that
source fits the v1 privilege model, (d) the cardinality impact, and (e) a verdict. **Recommend**
means "open the work once a v2 interface is cut". **Later** means the idea is sound but waits on an
upstream feature or a privilege decision. **Reject** means it doesn't clear the bar.

## CPU

**(a) Question.** v1 already answers both questions for CPUs: `numa_nodes{resource="cpu"}` and
`aligned` cover alignment, and `cpu_pinning` splits pinned from shared containers. Two gaps remain.
Both are about `cpu_pinning` being wrong, not about missing data.

- **Pod-level resource managers** (`PodLevelResourceManagers`, beta in v1.37 but off by default)
  let a Guaranteed pod carve exclusive CPUs into a pod-level shared pool that its containers share
  [8][9]. Since v1.37, PodResources reports these CPUs in a pod-level `cpu_ids` field [1]. A
  container that runs in the pod pool can have empty container-level `cpu_ids`, so v1 labels it
  `shared` even though its CPUs are isolated from the node.
- **DRA CPU drivers** such as `dra-driver-cpu` pin containers by writing `cpuset.cpus` through NRI
  [10]. v1 still sees the right cpuset from cgroup, so `aligned` and `numa_nodes{cpu}` stay correct.
  But those CPUs show up in PodResources as a `DynamicResource`, not in `cpu_ids` [1], so v1 labels
  the container `shared`.

**(b) Source.** PodResources `PodResources.cpu_ids` (pod level) and `ContainerResources.cpu_ids`
[1]. For DRA CPUs, `DynamicResource.claim_resources[].driver_name` [1]. Whether a DRA CPU
allocation is exclusive is driver-specific, and the per-container PodResources entry doesn't say.

**(c) Privilege.** Pod-level `cpu_ids` fits v1. Telling exclusive from shared DRA CPU allocations
isn't possible from node-local data today.

**(d) Cardinality.** No new series and no new `cpu_pinning` value: the change reuses `exclusive`,
and each container still has exactly one value.

**(e) Verdict: later.** Counting a container as `exclusive` when its pod has pod-level `cpu_ids`
is a one-line semantics change. Pod-level `cpu_ids` intentionally overlaps the CPUs of containers
that hold their own exclusive CPUs, so the rule treats every container in such a pod as
`exclusive`. It isn't worth a v2 revision while the feature is default-off beta. DRA CPU pinning
waits until upstream settles how a DRA CPU allocation declares itself exclusive. KEP-5517, which
covers node-allocatable resources via DRA, is beta only in v1.38 [11].

## Memory

**(a) Question.** v1's `memory_bytes{locality}` already answers "why" for regular memory: remote
bytes mean the kernel placed pages off the CPUs' nodes. The real gap is **hugepages**. Hugepage
users (DPDK, some databases and inference servers) are often the most NUMA-sensitive workloads. By
default, hugetlb pages are not counted in the memory controller's statistics. They are counted only
when cgroup v2 is mounted with `memory_hugetlb_accounting`, a mount option added in Linux 6.7
[12][13]. So on most nodes, v1 reports a hugepage-backed container's memory as small and local
even when its hugepages are remote.

**(b) Source.** cgroup v2 `hugetlb.<size>.numa_stat`, which gives per-node bytes of in-use hugetlb
pages per page size. It exists since Linux 5.17 [12][14]. PodResources `ContainerMemory` (`memory_type`,
`size`, `topology`) reports what the Memory Manager *reserved* for Guaranteed pods under the `Static`
policy [1][15]. That is intent, not placement. `numa_stat` already measures placement.

**(c) Privilege.** Fits v1: the agent already mounts the cgroup v2 root read-only.

**(d) Cardinality.** If hugetlb bytes fold into the existing `locality` split, nothing changes. A
`type` label (`regular`\|`hugetlb`) would double the series from 2 to 4 per container.

**(e) Verdict: later.** Folding `hugetlb.*.numa_stat` into `memory_bytes` is the right shape, and
it adds no metric. But the agent must not double-count hosts that mount with
`memory_hugetlb_accounting`. In mainline `mm/memcontrol.c`, `memory_numa_stat_show()` prints every
per-node entry of `memory_stats[]`, which includes `{"hugetlb", NR_HUGETLB}`, with no
`memcg_accounts_hugetlb()` check [36]. Only `memory.stat` hides the line when accounting is off. So
on 6.7+ `memory.numa_stat` has a per-node `hugetlb` line, and it is non-zero only under
`memory_hugetlb_accounting`, because hugetlb folios are charged to the memcg only then. The agent
must use either that line or `hugetlb.<size>.numa_stat`, not both. This wants a confirming test on
a 6.7+ host.

## GPU (device plugin)

**(a) Question.** "Is my GPU container aligned?" gets a wrong answer on any node whose GPUs aren't
advertised as exactly `nvidia.com/gpu`. Those containers look GPU-less, so `aligned` is decided on
CPUs alone. Common cases:

- NVIDIA's device plugin with the `mixed` MIG strategy advertises `nvidia.com/mig-<g>g.<mem>gb` [16].
- AMD's ROCm plugin advertises `amd.com/gpu`, partition names `amd.com/<compute>_<memory>` with
  compute mode `spx`, `dpx`, `qpx`, or `cpx` (e.g. `amd.com/cpx_nps4`) under its `mixed`
  strategy, and product-specific names under its `product` strategy [17].
- Intel's plugin advertises `gpu.intel.com/i915` and `gpu.intel.com/xe` [18].

All three plugins set `TopologyInfo` on their devices [17][19][20]. So PodResources
`ContainerDevices.topology` is populated, and the existing join works unchanged.

**(b) Source.** PodResources `ContainerDevices{resource_name, device_ids, topology}` [1][2].

**(c) Privilege.** Fits v1.

**(d) Cardinality.** None. This changes which devices count as `gpu`, not the metric shape.

**(e) Verdict: recommend.** Replace the hard-coded match with a classification rule: a serve flag
that maps resource-name patterns to a device class (see the v2 delta). Its default covers the
names above. This makes v1's GPU answer correct on non-NVIDIA and MIG nodes, and it's the
groundwork for NICs.

## Network: NIC, SR-IOV, RDMA

**(a) Question.** "Why is my RDMA or DPDK container slow even though `aligned=1`?" v1 never looks
at NICs, so a container with CPUs and GPU on node 0 and its SR-IOV VF on node 1 reports aligned.
For GPUDirect RDMA and DPDK, the NIC is often the device that matters most. Fleet operators can't
see this at all today.

**(b) Source.** PodResources `ContainerDevices` for NIC resources. The SR-IOV network device plugin
reports each device's NUMA node in `TopologyInfo` unless `excludeTopology` is set [21][22]. Its
resource names are operator-chosen (`<resourcePrefix>/<resourceName>`, default prefix
`intel.com`) [21]. The RDMA shared device plugin advertises synthetic integer device IDs with no
topology [23][24]. For those devices, PodResources carries no locality, and the agent can't join to
sysfs either.

**(c) Privilege.** Fits v1 for SR-IOV. Multus `NetworkAttachmentDefinition` data would need the API
server, and it isn't needed.

**(d) Cardinality.** One more series per container that has NICs (`numa_nodes{resource="nic"}`).
Containers without NICs gain nothing.

**(e) Verdict: recommend.** Add `nic` to `numa_nodes{resource}` and include NICs in `aligned`.
Classify NICs with the same pattern flag as GPUs, because resource names are site-specific. A NIC
device with empty topology (RDMA shared, or SR-IOV with `excludeTopology`) is left out of both
metrics by design, not as an error: its NUMA node is unknown from node-local data. This is a named
limitation: a container whose only NICs lack topology can report `aligned=1` from CPUs alone, the
same false positive the GPU section describes.

## DRA

**Status.** As of v1.37:

- **DRA itself.** Structured parameters, `resource.k8s.io/v1`, is GA since v1.34. The
  `DynamicResourceAllocation` gate is on by default and locked since v1.35 [3][4]. Classic DRA
  (KEP-3063) is withdrawn [5].
- **PodResources DRA extension** (KEP-3695). `KubeletPodResourcesDynamicResources` and
  `KubeletPodResourcesGet` were alpha in v1.27, on-by-default beta in v1.34, and GA in v1.36 [6][7].
  Both `List` and `Get` include DRA allocations [2].

**(a) Question.** "Is my DRA-allocated GPU (or NIC, or CPU set) on the same NUMA node as my CPUs?"
The question matters more under DRA than under device plugins. The Topology Manager coordinates
hint providers (CPU, memory, and device-plugin devices) [25][26]. DRA devices are not among them.
KEP-6072 describes standard NUMA attributes as restoring "the NUMA coordination capability that was
lost when devices moved from device plugins to DRA" [27]. Under DRA, alignment depends on the
user writing a `matchAttribute` constraint. Nothing on the node enforces it.

**(b) Source.** Per container, PodResources gives `DynamicResource{claim_name, claim_namespace,
claim_resources[]}`. Each `ClaimResource` carries `driver_name`, `pool_name`, `device_name`,
`cdi_devices[]`, and an optional `share_id` [1]. **There is no topology or PCI field on DRA
entries** [1], unlike `ContainerDevices.topology`. Locality lives in the device's ResourceSlice
attributes. Kubernetes standardizes `resource.kubernetes.io/pcieRoot` (v1.34),
`resource.kubernetes.io/pciBusID` (v1.36), and `resource.kubernetes.io/numaNode` (v1.37, KEP-6072)
[27][28][29]. Drivers may publish them but don't have to [27]. NVIDIA's DRA GPU driver publishes
`pcieRoot`, `pciBusID`, and `numaNode` for full GPUs on its main branch [30]. It names devices
`gpu-<minor>` [30], so the device name alone doesn't identify a PCI device. Whether a tagged release
ships these attributes is **unverified**. DRA device metadata (KEP-5304, beta in v1.37) puts
attributes in JSON files. But those files are mounted only into the consuming container, and only
for drivers that opt in [31][32]. That makes them no source for a node agent.

**(c) Privilege.** Joining `(driver, pool, device)` to a locality attribute needs the
ResourceSlice from the API server, so it **changes the deployment model** and v1's data-source rule,
which forbids calling the API server. The exact delta:

- Turn on the ServiceAccount token (`automountServiceAccountToken: true`).
- Add a ClusterRole with `get`, `list`, `watch` on `resourceslices.resource.k8s.io`.
- Add a ClusterRoleBinding from that role to the agent's ServiceAccount.
- Allow the Kubernetes API server as a data source, for ResourceSlices only.

The agent would list with `fieldSelector=spec.nodeName=<node>`, which the API server indexes [33].
RBAC can't scope access to one node, though, so the role can read every node's slices. It doesn't
need ResourceClaims, because PodResources already resolves claim to device. When a slice publishes
`pciBusID` but not `numaNode`, the agent reads `/sys/bus/pci/devices/<bdf>/numa_node` through the
existing sysfs reader.

**(d) Cardinality.** None beyond the classes above. DRA devices feed `numa_nodes{resource}` and
`aligned` under the same `gpu`/`nic`/`cpu` values. Claim, driver, pool, and device names never
become labels.

**(e) Verdict: later, and the gate is a privilege decision, not an upstream gap.** The upstream
pieces now exist: DRA GA, PodResources DRA GA, and standard `numaNode`/`pciBusID`. Extending `gpu`
to DRA-allocated GPUs (classified by `driver_name`, e.g. `gpu.nvidia.com`) is the right v2 item
once maintainers accept read-only ResourceSlice RBAC. Until then, v1 counts a DRA-only GPU
container as CPU-only. The same join covers DRA NICs (dranet, SR-IOV DRA) and DRA CPUs, which
publish NUMA attributes too [27].

## Draft v2 delta

| Metric | Type | Extra labels (allowed values) | Meaning | Status |
|---|---|---|---|---|
| `numacheck_container_numa_aligned` | gauge 0/1 | `cpu_pinning` = `exclusive`\|`shared` | 1 iff every CPU in the effective cpuset and every allocated GPU **and NIC** with known NUMA locality sit on one NUMA node. GPUs and NICs are classified by the device-class rule below. "With known NUMA locality" also changes GPU semantics from v1: a GPU without topology is now skipped. Limitation: a container whose only devices lack topology reports 1 from CPUs alone. | changed |
| `numacheck_container_numa_nodes` | gauge | `resource` = `cpu`\|`gpu`\|`nic` | Distinct NUMA nodes spanned by the container's CPUs, GPUs, or NICs. The `gpu`/`nic` series exist only for containers with such devices that report topology. | changed |
| `numacheck_container_memory_bytes` | gauge | `locality` = `local`\|`remote` | As v1. | unchanged |
| `numacheck_scan_errors_total` | counter | `source` = `cri`\|`cgroup`\|`podresources`\|`sysfs` | As v1. | unchanged |
| `numacheck_last_successful_scan_timestamp_seconds` | gauge | `node` only | As v1. | unchanged |

**Cardinality.** At most 5 series per container in v1 (1 aligned, 2 numa_nodes, 2 memory). At most
6 in v2, with the sixth only for containers that hold NICs. No per-device, per-CPU, per-claim, or
per-NUMA-node label is added. Every container metric stays additive under `sum by`.

**Flag.** One new repeatable `serve` flag, `-device-class=<class>=<resource-name-pattern>`, with
`<class>` in `gpu`\|`nic`. The default covers `nvidia.com/gpu`, `nvidia.com/mig-*`, `amd.com/gpu`,
AMD's `mixed` partition names (`amd.com/spx_*`, `amd.com/dpx_*`, `amd.com/qpx_*`,
`amd.com/cpx_*`), `gpu.intel.com/i915`, and `gpu.intel.com/xe` as `gpu`, and no `nic` patterns.
It deliberately avoids `amd.com/*`, which would catch AMD Network Operator NICs (`amd.com/nic`,
`amd.com/vnic`). AMD's `product` strategy names vary by product, so operators on that strategy add
them. Any `-device-class` flag replaces the default set, so operators who add SR-IOV resource names
restate the GPU patterns they need. A resource name that matches two classes is a startup error.

**Deployment.** No change to the deployment model for the recommended items. The DRA item, when
opened, needs the ResourceSlice RBAC delta described in the DRA section.

## Considered and rejected

- **Per-CPU series:** unbounded per node, and `numa_nodes{cpu}` already says what an operator needs.
- **Current CPU and migration counts:** need `/proc/<pid>/stat`, which v1 forbids, and they churn
  every scan.
- **Raw `numa_stat` breakdown per NUMA node:** adds a per-node label, and `locality` already
  answers "is memory remote?"
- **Topology Manager or CPU Manager policy as a per-container label:** it's node config, so it's
  constant across containers on a node. The Topology Manager policy is readable only via kubelet
  `configz` through the API server proxy, or from the kubelet config file (which flags can
  override) [25][34].
- **CPU Manager policy options as labels:** same reason. `distribute-cpus-across-numa` spans
  nodes on purpose [35], and operators can read that from node config.
- **Per-device or per-claim labels (device ID, claim name, driver, pool):** unbounded and they
  churn with pods. Device-level GPU telemetry belongs to exporters like dcgm-exporter, which
  already join PodResources DRA data [6].
- **Memory Manager reservation as `numa_nodes{resource="memory"}`:** it reports intent, and
  `memory_bytes{locality}` reports the outcome.
- **NUMA distance matrix metrics:** static machine topology, not container alignment. The CLI
  (`-topo`) covers it.
- **Exclusive-CPU capacity per node from `cpu_manager_state`:** fleet capacity, not alignment.
  PromQL over `aligned{cpu_pinning="exclusive"}` covers adoption.
- **Multus network-attachment info:** needs the API server, and PodResources already carries the
  allocated NIC devices.
- **Host NIC locality for ordinary pod networking (veth):** the container doesn't own a device,
  and IRQ/RPS placement is node tuning, not container placement.

**Recommended new metrics: 0.** Two existing metrics change. Each change answers a question v1 and
PromQL can't:

- **NIC added to `numa_nodes` and `aligned`.** It answers "is my container's NIC on my CPUs' NUMA
  node?" (app owner) and "how many RDMA/DPDK workloads have cross-node NICs?" (fleet operator).
  v1 never sees NICs.
- **Device-class rule for GPUs.** It answers "is my AMD, Intel, or MIG GPU container aligned?" v1
  misreports those containers as aligned on CPUs alone, and PromQL can't recover devices the agent
  never classified.

## Roadmap

1. **Device-class rule for GPUs.** Add `-device-class` and classify `gpu` by pattern, with
   defaults for NVIDIA (including MIG), AMD, and Intel. Depends on: v2 (flag and semantics). Size: S.
2. **NIC alignment via PodResources.** Add `nic` to `numa_nodes{resource}` and to `aligned`, and
   skip NICs without topology. Depends on: v2, item 1. Size: M.
3. **DRA device locality.** Classify `DynamicResource` devices by `driver_name`, then join to
   ResourceSlice `numaNode` (or `pciBusID` plus sysfs) for `gpu`, `nic`, and `cpu`. Depends on: v2
   and a deployment model change that grants read-only ResourceSlice RBAC. Size: L.
4. **Hugepage locality.** Fold `hugetlb.<size>.numa_stat` into `memory_bytes{locality}` without
   double-counting under `memory_hugetlb_accounting`. Depends on: v2 (semantics), plus a
   confirming test on a 6.7+ host. Size: M.
5. **Pod-level and DRA CPU pinning.** Count pod-level `cpu_ids` as `exclusive`, and later DRA CPU
   allocations once exclusivity is observable. Depends on: v2; upstream
   `PodLevelResourceManagers` and KEP-5517 maturity. Size: S.

Items 1 and 2 can ship as one v2 revision. Item 3 is the largest long-term win as fleets
move devices to DRA, but it's the only one that widens privilege.

## References

1. kubelet PodResources v1 proto (v1.37 and master): https://github.com/kubernetes/kubernetes/blob/v1.37.0/staging/src/k8s.io/kubelet/pkg/apis/podresources/v1/api.proto
2. Device plugins, monitoring device plugin resources (`List`, `Get`, `GetAllocatableResources`, Topology Manager integration): https://kubernetes.io/docs/concepts/extend-kubernetes/compute-storage-net/device-plugins/
3. KEP-4381 DRA structured parameters (alpha v1.30, beta v1.32, stable v1.34): https://github.com/kubernetes/enhancements/tree/master/keps/sig-node/4381-dra-structured-parameters
4. `DynamicResourceAllocation` feature gate: https://kubernetes.io/docs/reference/command-line-tools-reference/feature-gates/
5. KEP-3063 classic DRA (withdrawn): https://github.com/kubernetes/enhancements/tree/master/keps/sig-node/3063-dynamic-resource-allocation
6. `KubeletPodResourcesDynamicResources` feature gate (beta v1.34, stable v1.36; dcgm-exporter example): https://github.com/kubernetes/website/blob/main/content/en/docs/reference/command-line-tools-reference/feature-gates/KubeletPodResourcesDynamicResources.md
7. KEP-3695 PodResources for DRA (alpha v1.27, beta v1.34, stable v1.36): https://github.com/kubernetes/enhancements/tree/master/keps/sig-node/3695-pod-resources-for-dra
8. Resource managers, pod-level resource managers: https://kubernetes.io/docs/concepts/resource-management/resource-managers/
9. `PodLevelResourceManagers` feature gate (alpha v1.36, beta default-off v1.37): https://github.com/kubernetes/website/blob/main/content/en/docs/reference/command-line-tools-reference/feature-gates/PodLevelResourceManagers.md
10. KEP-5517 DRA node allocatable resources (CPU DRA driver pins via `cpuset.cpus`/NRI): https://github.com/kubernetes/enhancements/tree/master/keps/sig-scheduling/5517-dra-node-allocatable-resources
11. KEP-5517 metadata (alpha v1.36, beta v1.38): https://github.com/kubernetes/enhancements/blob/master/keps/sig-scheduling/5517-dra-node-allocatable-resources/kep.yaml
12. Linux cgroup v2 admin guide (`memory.numa_stat`, `hugetlb.<size>.numa_stat`, `memory_hugetlb_accounting`): https://docs.kernel.org/admin-guide/cgroup-v2.html
13. `memory_hugetlb_accounting` first documented in v6.7: https://github.com/torvalds/linux/blob/v6.7/Documentation/admin-guide/cgroup-v2.rst
14. "hugetlb: add hugetlb.*.numa_stat file", first in v5.17: https://github.com/torvalds/linux/commit/f47761999052b1cc987dd3e3d3adf47997358fc0
15. Memory Manager (GA v1.32; `None`/`Static`, Guaranteed pods): https://kubernetes.io/docs/tasks/administer-cluster/memory-manager/
16. NVIDIA k8s-device-plugin, MIG strategies: https://github.com/NVIDIA/k8s-device-plugin#readme
17. AMD ROCm k8s-device-plugin (`amd.com/` naming strategies; `TopologyInfo` set per device): https://github.com/ROCm/k8s-device-plugin/blob/master/internal/pkg/plugin/plugin.go
18. Intel GPU device plugin resource names: https://github.com/intel/intel-device-plugins-for-kubernetes/blob/main/cmd/gpu_plugin/README.md
19. NVIDIA k8s-device-plugin topology reporting: https://github.com/NVIDIA/k8s-device-plugin/blob/main/internal/rm/devices.go
20. Intel GPU plugin topology reporting: https://github.com/intel/intel-device-plugins-for-kubernetes/blob/main/cmd/gpu_plugin/gpu_plugin.go
21. SR-IOV network device plugin README (`resourcePrefix`, `excludeTopology`): https://github.com/k8snetworkplumbingwg/sriov-network-device-plugin#readme
22. SR-IOV device plugin sets per-device NUMA `TopologyInfo`: https://github.com/k8snetworkplumbingwg/sriov-network-device-plugin/blob/master/pkg/devices/api.go
23. RDMA shared device plugin README (`rdma/` prefix, `rdmaHcaMax`): https://github.com/Mellanox/k8s-rdma-shared-dev-plugin#readme
24. RDMA shared device plugin device construction (integer IDs, no topology): https://github.com/Mellanox/k8s-rdma-shared-dev-plugin/blob/master/pkg/resources/server.go
25. Topology Manager (GA v1.27; hint providers, policies, scopes, options): https://kubernetes.io/docs/tasks/administer-cluster/topology-manager/
26. Topology Manager policy options (`prefer-closest-numa-nodes` GA v1.32, `max-allowable-numa-nodes` GA v1.35): https://kubernetes.io/docs/tasks/administer-cluster/topology-manager/#topology-manager-policy-options
27. KEP-6072 DRA standard `numaNode` attribute (stable v1.37): https://github.com/kubernetes/enhancements/tree/master/keps/sig-node/6072-dra-standard-numanode
28. Standard device attributes for DRA: https://kubernetes.io/docs/reference/node/dra-standard-device-attributes/
29. `deviceattribute` package (`pcieRoot` in v1.34, `pciBusID` in v1.36, `numaNode` in v1.37): https://github.com/kubernetes/kubernetes/blob/v1.37.0/staging/src/k8s.io/dynamic-resource-allocation/deviceattribute/attribute.go
30. NVIDIA DRA GPU driver device attributes and names: https://github.com/NVIDIA/k8s-dra-driver-gpu/blob/main/cmd/gpu-kubelet-plugin/deviceinfo.go
31. DRA observability, device metadata (beta v1.37): https://kubernetes.io/docs/concepts/resource-management/dynamic-resource-allocation/dra-observability/
32. KEP-5304 DRA device attributes downward API: https://github.com/kubernetes/enhancements/tree/master/keps/sig-node/5304-dra-attributes-downward-api
33. ResourceSlice `spec.nodeName` field selector and index: https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/registry/resource/resourceslice/strategy.go
34. Kubelet config file, reading `configz` through the node proxy: https://kubernetes.io/docs/tasks/administer-cluster/kubelet-config-file/
35. CPU Manager static policy options (`distribute-cpus-across-numa`, `full-pcpus-only`, ...): https://kubernetes.io/docs/concepts/resource-management/resource-managers/
36. Linux `mm/memcontrol.c` (`memory_stats[]`, `memory_numa_stat_show()`, `mem_cgroup_charge_hugetlb()`): https://github.com/torvalds/linux/blob/master/mm/memcontrol.c
