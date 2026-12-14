package main

import (
	"reflect"
	"sort"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

const (
	alignedName   = "numacheck_container_numa_aligned"
	numaNodesName = "numacheck_container_numa_nodes"
	memoryName    = "numacheck_container_memory_bytes"
)

// series is one gathered sample: its full label set and value.
type series struct {
	labels map[string]string
	value  float64
}

// familySeries returns mf's samples sorted by label set, asserting the family is a gauge.
func familySeries(t *testing.T, mf *dto.MetricFamily) []series {
	t.Helper()
	if mf == nil {
		return nil
	}
	if mf.GetType() != dto.MetricType_GAUGE {
		t.Fatalf("%s type = %v, want GAUGE", mf.GetName(), mf.GetType())
	}
	var out []series
	for _, m := range mf.GetMetric() {
		labels := map[string]string{}
		for _, lp := range m.GetLabel() {
			labels[lp.GetName()] = lp.GetValue()
		}
		out = append(out, series{labels: labels, value: m.GetGauge().GetValue()})
	}
	sort.Slice(out, func(i, j int) bool { return labelKey(out[i].labels) < labelKey(out[j].labels) })
	return out
}

// labelKey renders labels in a stable order for sorting.
func labelKey(labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var s string
	for _, k := range keys {
		s += k + "=" + labels[k] + ","
	}
	return s
}

// containerLabels returns the common container labels on node n1 plus extra.
func containerLabels(ns, pod, ctr string, extra ...string) map[string]string {
	l := map[string]string{"node": "n1", "namespace": ns, "pod": pod, "container": ctr}
	for i := 0; i+1 < len(extra); i += 2 {
		l[extra[i]] = extra[i+1]
	}
	return l
}

func gatherCollector(t *testing.T, c *containerCollector) map[string]*dto.MetricFamily {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatalf("gathering: %v", err)
	}
	out := map[string]*dto.MetricFamily{}
	for _, mf := range mfs {
		out[mf.GetName()] = mf
	}
	return out
}

func TestContainerCollector(t *testing.T) {
	c := newContainerCollector("n1")
	if fams := gatherCollector(t, c); len(fams) != 0 {
		t.Fatalf("families before publish = %v, want none", fams)
	}

	c.publish([]containerSample{{
		key:          containerKey{namespace: "ns", pod: "p", container: "c"},
		exclusive:    true,
		aligned:      true,
		cpuNUMANodes: 1,
		localBytes:   105,
		remoteBytes:  0,
	}})
	fams := gatherCollector(t, c)
	want := map[string][]series{
		alignedName:   {{containerLabels("ns", "p", "c", "cpu_pinning", "exclusive"), 1}},
		numaNodesName: {{containerLabels("ns", "p", "c", "resource", "cpu"), 1}},
		memoryName: {
			{containerLabels("ns", "p", "c", "locality", "local"), 105},
			{containerLabels("ns", "p", "c", "locality", "remote"), 0},
		},
	}
	got := map[string][]series{}
	for name, mf := range fams {
		got[name] = familySeries(t, mf)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("series after publish = %v, want %v", got, want)
	}

	c.publish(nil)
	if fams := gatherCollector(t, c); len(fams) != 0 {
		t.Errorf("families after publishing no containers = %v, want none", fams)
	}
}
