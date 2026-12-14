package main

import (
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
)

// containerSample is one container's computed NUMA placement.
type containerSample struct {
	key containerKey
	// exclusive reports whether the kubelet allocated the container exclusive CPUs.
	exclusive bool
	// aligned reports whether all of the container's CPUs sit on one NUMA node.
	aligned bool
	// cpuNUMANodes is the number of distinct NUMA nodes the container's CPUs span.
	cpuNUMANodes int
	// localBytes and remoteBytes split container memory by whether its NUMA node is one of the
	// container's CPU nodes.
	localBytes, remoteBytes int64
}

// containerCollector exports the container metrics of the last successful scan. Publishing
// swaps the whole snapshot at once, so a scrape never sees a partial scan.
type containerCollector struct {
	node          string
	snapshot      atomic.Pointer[[]containerSample]
	alignedDesc   *prometheus.Desc
	numaNodesDesc *prometheus.Desc
	memoryDesc    *prometheus.Desc
}

// newContainerCollector returns a collector labeling every series with node.
func newContainerCollector(node string) *containerCollector {
	return &containerCollector{
		node: node,
		alignedDesc: prometheus.NewDesc("numacheck_container_numa_aligned",
			"1 if every CPU of the container sits on a single NUMA node, else 0.",
			[]string{"node", "namespace", "pod", "container", "cpu_pinning"}, nil),
		numaNodesDesc: prometheus.NewDesc("numacheck_container_numa_nodes",
			"Number of distinct NUMA nodes the container's resources span.",
			[]string{"node", "namespace", "pod", "container", "resource"}, nil),
		memoryDesc: prometheus.NewDesc("numacheck_container_memory_bytes",
			"Container memory on the NUMA nodes of its CPUs (local) and on other nodes (remote).",
			[]string{"node", "namespace", "pod", "container", "locality"}, nil),
	}
}

// publish replaces the exported snapshot with samples.
func (c *containerCollector) publish(samples []containerSample) {
	c.snapshot.Store(&samples)
}

func (c *containerCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.alignedDesc
	ch <- c.numaNodesDesc
	ch <- c.memoryDesc
}

func (c *containerCollector) Collect(ch chan<- prometheus.Metric) {
	snap := c.snapshot.Load()
	if snap == nil {
		return
	}
	for _, s := range *snap {
		k := s.key
		pinning, aligned := "shared", 0.0
		if s.exclusive {
			pinning = "exclusive"
		}
		if s.aligned {
			aligned = 1
		}
		ch <- prometheus.MustNewConstMetric(c.alignedDesc, prometheus.GaugeValue, aligned, c.node, k.namespace, k.pod, k.container, pinning)
		ch <- prometheus.MustNewConstMetric(c.numaNodesDesc, prometheus.GaugeValue, float64(s.cpuNUMANodes), c.node, k.namespace, k.pod, k.container, "cpu")
		ch <- prometheus.MustNewConstMetric(c.memoryDesc, prometheus.GaugeValue, float64(s.localBytes), c.node, k.namespace, k.pod, k.container, "local")
		ch <- prometheus.MustNewConstMetric(c.memoryDesc, prometheus.GaugeValue, float64(s.remoteBytes), c.node, k.namespace, k.pod, k.container, "remote")
	}
}
