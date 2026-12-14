package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// Memory fixtures for memory.numa_stat on the two-node fourCPUNodeSysfs tree.
const (
	statBothNodes = "anon N0=100 N1=20\nfile N0=5 N1=0\nkernel_stack N0=999 N1=999\n"
	statNode0Only = "anon N0=100 N1=0\nfile N0=5 N1=0\n"
)

// ctr returns a test container in namespace ns with a pod and container name derived from id.
func ctr(id, cpus, numaStat string, exclusive ...int64) testContainer {
	return testContainer{id: id, namespace: "ns", pod: "pod-" + id, name: "c", cpus: cpus, numaStat: numaStat, exclusiveCPUs: exclusive}
}

func (c testContainer) key() containerKey {
	return containerKey{namespace: c.namespace, pod: c.pod, container: c.name}
}

func TestContainerScannerSysfsFailureSkipsLists(t *testing.T) {
	c := ctr("a", "0-3", statNode0Only)
	rt, pr := fakesFor(c)
	s := newTestScanner(t, rt, pr, nil, cgroupTree(c))
	_, src, err := s.scan(context.Background())
	if src != "sysfs" || err == nil || !strings.Contains(err.Error(), s.sysfsRoot) {
		t.Errorf("scan = (%q, %v), want (sysfs, error containing %q)", src, err, s.sysfsRoot)
	}
	if rt.listCalls != 0 || pr.listCalls != 0 {
		t.Errorf("CRI/PodResources list calls = %d/%d after a sysfs failure, want 0/0", rt.listCalls, pr.listCalls)
	}
}

func TestContainerScannerPerContainerFailure(t *testing.T) {
	good := ctr("good", "0-3", statNode0Only)
	bad := ctr("bad", "4-7", statNode0Only)
	onlyGood := []containerKey{good.key()}
	tests := []struct {
		name string
		// breakIt makes bad fail given the fakes and the cgroup tree before it is written.
		breakIt      func(rt *fakeRuntime, pr *fakePodResources, cg map[string]string)
		wantSource   string
		wantReported []containerKey
	}{
		{"malformed cpuset", func(_ *fakeRuntime, _ *fakePodResources, cg map[string]string) {
			cg[filepath.Join(bad.cgroupDir(), "cpuset.cpus.effective")] = "x-y\n"
		}, "cgroup", onlyGood},
		{"malformed numa_stat", func(_ *fakeRuntime, _ *fakePodResources, cg map[string]string) {
			cg[filepath.Join(bad.cgroupDir(), "memory.numa_stat")] = "anon N0=1\n"
		}, "cgroup", onlyGood},
		{"unparseable cgroup path", func(rt *fakeRuntime, _ *fakePodResources, _ map[string]string) {
			rt.cgroupsPaths[bad.id] = "relative/path"
		}, "cri", onlyGood},
		{"duplicate identity", func(rt *fakeRuntime, _ *fakePodResources, _ map[string]string) {
			dup := ctr("dup", "0-3", statNode0Only)
			dup.pod = good.pod
			rt.containers = append(rt.containers, dup.criContainer())
			rt.cgroupsPaths[dup.id] = dup.cgroupsPath()
		}, "cri", []containerKey{good.key(), bad.key()}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rt, pr := fakesFor(good, bad)
			cg := cgroupTree(good, bad)
			tt.breakIt(rt, pr, cg)
			s := newTestScanner(t, rt, pr, fourCPUNodeSysfs, cg)

			res, src, err := s.scan(context.Background())
			if err != nil {
				t.Fatalf("scan = (%q, %v), want success", src, err)
			}
			var got []containerKey
			for _, smp := range res.containers {
				got = append(got, smp.key)
			}
			if !reflect.DeepEqual(got, tt.wantReported) {
				t.Errorf("reported %v, want %v", got, tt.wantReported)
			}
			if want := map[string]int{tt.wantSource: 1}; !reflect.DeepEqual(res.skipped, want) {
				t.Errorf("skipped = %v, want %v", res.skipped, want)
			}
		})
	}
}

// newScanAgent returns an agent on node n1 driven by s, with a clock that advances one second
// per successful scan so timestamp changes are observable. A non-nil log is used by both the
// agent and s.
func newScanAgent(t *testing.T, s *containerScanner, log *slog.Logger) *agent {
	t.Helper()
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	s.log = log
	now := fixedNow
	return newAgent("n1", time.Hour, s.scan, func() time.Time { now = now.Add(time.Second); return now }, log)
}

// containerFamilies returns the series of the three container metric families in fams.
func containerFamilies(t *testing.T, fams map[string]*dto.MetricFamily) map[string][]series {
	t.Helper()
	out := map[string][]series{}
	for _, name := range []string{alignedName, numaNodesName, memoryName} {
		if mf := fams[name]; mf != nil {
			out[name] = familySeries(t, mf)
		}
	}
	return out
}

// lastSuccessValue returns the last successful scan timestamp, or 0 if it is not exported.
func lastSuccessValue(t *testing.T, fams map[string]*dto.MetricFamily) float64 {
	t.Helper()
	s := familySeries(t, fams[lastSuccessName])
	if len(s) == 0 {
		return 0
	}
	return s[0].value
}

// alignedPods returns the pod label of every numa_aligned series in fams.
func alignedPods(t *testing.T, fams map[string]*dto.MetricFamily) []string {
	t.Helper()
	var pods []string
	for _, s := range familySeries(t, fams[alignedName]) {
		pods = append(pods, s.labels["pod"])
	}
	return pods
}

func TestScanReportsOnlyRunningContainers(t *testing.T) {
	running := ctr("run", "0-3", statNode0Only)
	rt, pr := fakesFor(running)
	for _, state := range []runtimeapi.ContainerState{
		runtimeapi.ContainerState_CONTAINER_CREATED,
		runtimeapi.ContainerState_CONTAINER_EXITED,
		runtimeapi.ContainerState_CONTAINER_UNKNOWN,
	} {
		c := ctr(strings.ToLower(strings.TrimPrefix(state.String(), "CONTAINER_")), "0-3", statNode0Only).criContainer()
		c.State = state
		rt.containers = append(rt.containers, c)
	}
	a := newScanAgent(t, newTestScanner(t, rt, pr, fourCPUNodeSysfs, cgroupTree(running)), nil)

	a.scanOnce(context.Background())
	if got, want := alignedPods(t, gatherFamilies(t, a)), []string{running.pod}; !slices.Equal(got, want) {
		t.Errorf("reported pods = %v, want %v", got, want)
	}
}

func TestScanIdentityLabels(t *testing.T) {
	c := testContainer{id: "abc", namespace: "team-a", pod: "web-0", name: "app", cpus: "4-5", numaStat: statBothNodes, exclusiveCPUs: []int64{4, 5}}
	rt, pr := fakesFor(c)
	a := newScanAgent(t, newTestScanner(t, rt, pr, fourCPUNodeSysfs, cgroupTree(c)), nil)

	a.scanOnce(context.Background())
	want := map[string][]series{
		alignedName:   {{containerLabels("team-a", "web-0", "app", "cpu_pinning", "exclusive"), 1}},
		numaNodesName: {{containerLabels("team-a", "web-0", "app", "resource", "cpu"), 1}},
		memoryName: {
			{containerLabels("team-a", "web-0", "app", "locality", "local"), 20},
			{containerLabels("team-a", "web-0", "app", "locality", "remote"), 105},
		},
	}
	if got := containerFamilies(t, gatherFamilies(t, a)); !reflect.DeepEqual(got, want) {
		t.Errorf("container series = %v, want %v", got, want)
	}
}

func TestScanSkipsUnlabeledContainer(t *testing.T) {
	c := ctr("a", "0-3", statNode0Only)
	rt, pr := fakesFor(c)
	rt.containers = append(rt.containers, &runtimeapi.Container{
		Id:     "unlabeled123",
		State:  runtimeapi.ContainerState_CONTAINER_RUNNING,
		Labels: map[string]string{criLabelNamespace: "ns", criLabelPod: "p", criLabelContainer: ""},
	})
	var logBuf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	a := newScanAgent(t, newTestScanner(t, rt, pr, fourCPUNodeSysfs, cgroupTree(c)), log)

	a.scanOnce(context.Background())
	fams := gatherFamilies(t, a)
	if got, want := alignedPods(t, fams), []string{c.pod}; !slices.Equal(got, want) {
		t.Errorf("reported pods = %v, want %v", got, want)
	}
	want := map[string]float64{"cri": 0, "cgroup": 0, "podresources": 0, "sysfs": 0}
	if got := scanErrorValues(t, fams[scanErrorsName]); !reflect.DeepEqual(got, want) {
		t.Errorf("scan errors = %v, want %v", got, want)
	}
	if want := `level=DEBUG msg="skipping container without Kubernetes identity labels" id=unlabeled123`; !strings.Contains(logBuf.String(), want) {
		t.Errorf("log = %q, want it to contain %q", logBuf.String(), want)
	}
}

func TestScanSkipsContainerAbsentFromListedPod(t *testing.T) {
	c := ctr("a", "0-3", statNode0Only)
	// An ephemeral (kubectl debug) container runs in c's pod, but the kubelet never lists it.
	debug := testContainer{id: "debug123", namespace: c.namespace, pod: c.pod, name: "debugger", cpus: "0-3", numaStat: statNode0Only}
	rt, pr := fakesFor(c)
	rt.containers = append(rt.containers, debug.criContainer())
	rt.cgroupsPaths[debug.id] = debug.cgroupsPath()
	var logBuf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	a := newScanAgent(t, newTestScanner(t, rt, pr, fourCPUNodeSysfs, cgroupTree(c, debug)), log)

	a.scanOnce(context.Background())
	fams := gatherFamilies(t, a)
	if got, want := alignedPods(t, fams), []string{c.pod}; !slices.Equal(got, want) {
		t.Errorf("reported pods = %v, want %v", got, want)
	}
	want := map[string]float64{"cri": 0, "cgroup": 0, "podresources": 0, "sysfs": 0}
	if got := scanErrorValues(t, fams[scanErrorsName]); !reflect.DeepEqual(got, want) {
		t.Errorf("scan errors = %v, want %v", got, want)
	}
	if want := `level=DEBUG msg="skipping container not listed in its pod's PodResources entry" id=debug123`; !strings.Contains(logBuf.String(), want) {
		t.Errorf("log = %q, want it to contain %q", logBuf.String(), want)
	}
}

func TestScanRemovesGoneContainers(t *testing.T) {
	stay, gone := ctr("stay", "0-3", statNode0Only), ctr("gone", "4-7", statNode0Only)
	rt, pr := fakesFor(stay, gone)
	a := newScanAgent(t, newTestScanner(t, rt, pr, fourCPUNodeSysfs, cgroupTree(stay, gone)), nil)

	a.scanOnce(context.Background())
	if got, want := alignedPods(t, gatherFamilies(t, a)), []string{gone.pod, stay.pod}; !slices.Equal(got, want) {
		t.Fatalf("first scan pods = %v, want %v", got, want)
	}
	rt.setContainers(rt.containers[:1])
	a.scanOnce(context.Background())
	fams := gatherFamilies(t, a)
	want := map[string][]series{
		alignedName:   {{containerLabels("ns", stay.pod, "c", "cpu_pinning", "shared"), 1}},
		numaNodesName: {{containerLabels("ns", stay.pod, "c", "resource", "cpu"), 1}},
		memoryName: {
			{containerLabels("ns", stay.pod, "c", "locality", "local"), 105},
			{containerLabels("ns", stay.pod, "c", "locality", "remote"), 0},
		},
	}
	if got := containerFamilies(t, fams); !reflect.DeepEqual(got, want) {
		t.Errorf("second scan series = %v, want %v", got, want)
	}
}

// scanOneContainer scans a single container c and returns the gathered container series.
func scanOneContainer(t *testing.T, c testContainer) map[string][]series {
	t.Helper()
	rt, pr := fakesFor(c)
	a := newScanAgent(t, newTestScanner(t, rt, pr, fourCPUNodeSysfs, cgroupTree(c)), nil)
	a.scanOnce(context.Background())
	return containerFamilies(t, gatherFamilies(t, a))
}

func TestScanAlignment(t *testing.T) {
	tests := []struct {
		name, cpus string
		want       float64
	}{
		{"single node", "0-3", 1},
		{"cross node", "2-5", 0},
		{"cpu missing from NUMA map", "0-3,8", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := scanOneContainer(t, ctr("a", tt.cpus, statNode0Only))[alignedName]
			want := []series{{containerLabels("ns", "pod-a", "c", "cpu_pinning", "shared"), tt.want}}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("aligned series = %v, want %v", got, want)
			}
		})
	}
}

func TestScanCPUPinning(t *testing.T) {
	excl, shared := ctr("excl", "0-1", statNode0Only, 0, 1), ctr("shared", "0-3", statNode0Only)
	rt, pr := fakesFor(excl, shared)
	a := newScanAgent(t, newTestScanner(t, rt, pr, fourCPUNodeSysfs, cgroupTree(excl, shared)), nil)

	a.scanOnce(context.Background())
	want := []series{
		{containerLabels("ns", excl.pod, "c", "cpu_pinning", "exclusive"), 1},
		{containerLabels("ns", shared.pod, "c", "cpu_pinning", "shared"), 1},
	}
	if got := familySeries(t, gatherFamilies(t, a)[alignedName]); !reflect.DeepEqual(got, want) {
		t.Errorf("aligned series = %v, want %v", got, want)
	}
}

func TestScanNUMANodes(t *testing.T) {
	tests := []struct {
		name, cpus string
		want       float64
	}{
		{"one node", "0-3", 1},
		{"two nodes", "2-5", 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := scanOneContainer(t, ctr("a", tt.cpus, statNode0Only))[numaNodesName]
			// Only the cpu series exists: w3 never emits resource="gpu".
			want := []series{{containerLabels("ns", "pod-a", "c", "resource", "cpu"), tt.want}}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("numa_nodes series = %v, want %v", got, want)
			}
		})
	}
}

func TestScanMemoryLocality(t *testing.T) {
	tests := []struct {
		name, cpus, stat   string
		wantLocal, wantRem float64
	}{
		{"split across nodes", "0-3", statBothNodes, 105, 20},
		{"all local", "0-3", statNode0Only, 105, 0},
		{"cross-node cpus make both nodes local", "2-5", statBothNodes, 125, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := scanOneContainer(t, ctr("a", tt.cpus, tt.stat))[memoryName]
			want := []series{
				{containerLabels("ns", "pod-a", "c", "locality", "local"), tt.wantLocal},
				{containerLabels("ns", "pod-a", "c", "locality", "remote"), tt.wantRem},
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("memory series = %v, want %v", got, want)
			}
		})
	}
}

func TestScanAggregatesWithoutPod(t *testing.T) {
	aligned, crossed := ctr("p0", "0-3", statNode0Only), ctr("p1", "2-5", statNode0Only)
	rt, pr := fakesFor(aligned, crossed)
	a := newScanAgent(t, newTestScanner(t, rt, pr, fourCPUNodeSysfs, cgroupTree(aligned, crossed)), nil)

	a.scanOnce(context.Background())
	// sum by (namespace, container) (aligned) / count by (namespace, container) (aligned)
	type group struct{ namespace, container string }
	sum, count := map[group]float64{}, map[group]float64{}
	for _, s := range familySeries(t, gatherFamilies(t, a)[alignedName]) {
		g := group{s.labels["namespace"], s.labels["container"]}
		sum[g] += s.value
		count[g]++
	}
	g := group{"ns", "c"}
	if len(count) != 1 || count[g] != 2 || sum[g]/count[g] != 0.5 {
		t.Errorf("aligned fraction by (namespace, container): sum=%v count=%v, want {ns,c} = 1/2", sum, count)
	}
}

func TestScanNodeWideFailure(t *testing.T) {
	c := ctr("a", "0-3", statNode0Only)
	tests := []struct {
		source string
		// setFailing makes the source fail (true) or recover (false).
		setFailing func(s *containerScanner, rt *fakeRuntime, pr *fakePodResources, sysRoot string, fail bool)
		// failingPath returns the endpoint or path the failure log must name.
		failingPath func(s *containerScanner) string
	}{
		{"sysfs", func(s *containerScanner, _ *fakeRuntime, _ *fakePodResources, sysRoot string, fail bool) {
			root := sysRoot
			if fail {
				root = t.TempDir()
			}
			s.sysfs, s.sysfsRoot = sysRootFS{fs: osFS{}, root: root}, root
		}, func(s *containerScanner) string { return s.sysfsRoot }},
		{"cri", func(_ *containerScanner, rt *fakeRuntime, _ *fakePodResources, _ string, fail bool) {
			var err error
			if fail {
				err = errors.New("runtime down")
			}
			rt.setListErr(err)
		}, func(s *containerScanner) string { return s.criEndpoint }},
		{"podresources", func(_ *containerScanner, _ *fakeRuntime, pr *fakePodResources, _ string, fail bool) {
			var err error
			if fail {
				err = errors.New("kubelet down")
			}
			pr.setErr(err)
		}, func(s *containerScanner) string { return s.podResourcesEndpoint }},
	}
	for _, tt := range tests {
		t.Run(tt.source, func(t *testing.T) {
			rt, pr := fakesFor(c)
			s := newTestScanner(t, rt, pr, fourCPUNodeSysfs, cgroupTree(c))
			sysRoot := s.sysfsRoot
			var logBuf bytes.Buffer
			a := newScanAgent(t, s, slog.New(slog.NewTextHandler(&logBuf, nil)))
			h := a.handler()
			wantErrors := map[string]float64{"cri": 0, "cgroup": 0, "podresources": 0, "sysfs": 0}

			// No prior success: the failure is counted and /readyz stays 503.
			tt.setFailing(s, rt, pr, sysRoot, true)
			a.scanOnce(context.Background())
			wantErrors[tt.source] = 1
			fams := gatherFamilies(t, a)
			if got := scanErrorValues(t, fams[scanErrorsName]); !reflect.DeepEqual(got, wantErrors) {
				t.Errorf("scan errors after first failure = %v, want %v", got, wantErrors)
			}
			if rec := get(t, h, "/readyz"); rec.Code != http.StatusServiceUnavailable {
				t.Errorf("/readyz with no successful scan = %d, want 503", rec.Code)
			}
			for _, want := range []string{"level=ERROR", tt.failingPath(s)} {
				if !strings.Contains(logBuf.String(), want) {
					t.Errorf("log = %q, want it to contain %q", logBuf.String(), want)
				}
			}
			pr.mu.Lock()
			prCalls := pr.listCalls
			pr.mu.Unlock()
			if tt.source == "cri" && prCalls != 0 {
				t.Errorf("PodResources list calls with CRI down = %d, want 0", prCalls)
			}

			// After a success, a failure keeps the previous series and timestamp.
			tt.setFailing(s, rt, pr, sysRoot, false)
			a.scanOnce(context.Background())
			before := gatherFamilies(t, a)
			tt.setFailing(s, rt, pr, sysRoot, true)
			a.scanOnce(context.Background())
			after := gatherFamilies(t, a)
			wantErrors[tt.source] = 2
			if got := scanErrorValues(t, after[scanErrorsName]); !reflect.DeepEqual(got, wantErrors) {
				t.Errorf("scan errors after second failure = %v, want %v", got, wantErrors)
			}
			if got, want := containerFamilies(t, after), containerFamilies(t, before); !reflect.DeepEqual(got, want) || len(got) != 3 {
				t.Errorf("container series after failure = %v, want unchanged %v", got, want)
			}
			if got, want := lastSuccessValue(t, after), lastSuccessValue(t, before); got != want || got == 0 {
				t.Errorf("timestamp after failure = %v, want unchanged %v", got, want)
			}
		})
	}
}

func TestScanPerContainerFailure(t *testing.T) {
	cs := []testContainer{ctr("a", "0-3", statNode0Only), ctr("b", "4-7", statNode0Only), ctr("c", "0-1", statNode0Only)}
	tests := []struct {
		name    string
		breakIt func(rt *fakeRuntime, pr *fakePodResources, cg map[string]string)
		source  string
	}{
		{"deleted cgroup dir", func(_ *fakeRuntime, _ *fakePodResources, cg map[string]string) {
			delete(cg, filepath.Join(cs[1].cgroupDir(), "cpuset.cpus.effective"))
			delete(cg, filepath.Join(cs[1].cgroupDir(), "memory.numa_stat"))
		}, "cgroup"},
		{"CRI status failure", func(rt *fakeRuntime, _ *fakePodResources, _ map[string]string) {
			rt.statusErr = map[string]error{cs[1].id: errors.New("not found")}
		}, "cri"},
		{"missing from PodResources", func(_ *fakeRuntime, pr *fakePodResources, _ map[string]string) {
			pr.pods = slices.Delete(pr.pods, 1, 2)
		}, "podresources"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rt, pr := fakesFor(cs...)
			cg := cgroupTree(cs...)
			tt.breakIt(rt, pr, cg)
			var logBuf bytes.Buffer
			a := newScanAgent(t, newTestScanner(t, rt, pr, fourCPUNodeSysfs, cg), slog.New(slog.NewTextHandler(&logBuf, nil)))

			a.scanOnce(context.Background())
			fams := gatherFamilies(t, a)
			if got, want := alignedPods(t, fams), []string{cs[0].pod, cs[2].pod}; !slices.Equal(got, want) {
				t.Errorf("reported pods = %v, want %v", got, want)
			}
			want := map[string]float64{"cri": 0, "cgroup": 0, "podresources": 0, "sysfs": 0}
			want[tt.source] = 1
			if got := scanErrorValues(t, fams[scanErrorsName]); !reflect.DeepEqual(got, want) {
				t.Errorf("scan errors = %v, want %v", got, want)
			}
			if got := lastSuccessValue(t, fams); got == 0 {
				t.Errorf("timestamp not set after a scan with only per-container failures")
			}
			if rec := get(t, a.handler(), "/readyz"); rec.Code != http.StatusOK {
				t.Errorf("/readyz = %d, want 200", rec.Code)
			}
			if !strings.Contains(logBuf.String(), "id="+cs[1].id) {
				t.Errorf("log = %q, want the skipped container ID %s", logBuf.String(), cs[1].id)
			}
		})
	}
}

func TestScanSnapshotIsAtomic(t *testing.T) {
	c := ctr("a", "0-3", statNode0Only)
	rt, pr := fakesFor(c)
	a := newScanAgent(t, newTestScanner(t, rt, pr, fourCPUNodeSysfs, cgroupTree(c)), nil)
	h := a.handler()
	a.scanOnce(context.Background())
	first := containerFamilies(t, scrapeFamilies(t, h))
	if len(first) != 3 {
		t.Fatalf("first snapshot = %v, want three container families", first)
	}

	// The second scan blocks inside ListContainers, then fails.
	block := make(chan struct{})
	rt.setBlock(block)
	rt.setContainers(nil)
	done := make(chan struct{})
	go func() { a.scanOnce(context.Background()); close(done) }()
	waitFor(t, func() bool { rt.mu.Lock(); defer rt.mu.Unlock(); return rt.listCalls == 2 })

	if got := containerFamilies(t, scrapeFamilies(t, h)); !reflect.DeepEqual(got, first) {
		t.Errorf("snapshot during scan = %v, want %v", got, first)
	}
	rt.setListErr(errors.New("runtime down"))
	close(block)
	<-done
	if got := containerFamilies(t, scrapeFamilies(t, h)); !reflect.DeepEqual(got, first) {
		t.Errorf("snapshot after failed scan = %v, want %v", got, first)
	}
}

func TestScanCallTimeout(t *testing.T) {
	c := ctr("a", "0-3", statNode0Only)
	tests := []struct {
		source string
		// hang makes the source's list call block until block is closed or the call is cancelled.
		hang func(rt *fakeRuntime, pr *fakePodResources, block chan struct{})
	}{
		{"cri", func(rt *fakeRuntime, _ *fakePodResources, block chan struct{}) { rt.setBlock(block) }},
		{"podresources", func(_ *fakeRuntime, pr *fakePodResources, block chan struct{}) {
			pr.mu.Lock()
			defer pr.mu.Unlock()
			pr.block = block
		}},
	}
	for _, tt := range tests {
		t.Run(tt.source, func(t *testing.T) {
			rt, pr := fakesFor(c)
			s := newTestScanner(t, rt, pr, fourCPUNodeSysfs, cgroupTree(c))
			s.callTimeout = 50 * time.Millisecond
			a := newScanAgent(t, s, nil)
			block := make(chan struct{})
			tt.hang(rt, pr, block)
			defer close(block)

			// No outer deadline: only the per-call timeout can end the hung call.
			done := make(chan struct{})
			go func() { a.scanOnce(context.Background()); close(done) }()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("scan still running after 2s, want it to end at the 50ms call timeout")
			}
			want := map[string]float64{"cri": 0, "cgroup": 0, "podresources": 0, "sysfs": 0}
			want[tt.source] = 1
			if got := scanErrorValues(t, gatherFamilies(t, a)[scanErrorsName]); !reflect.DeepEqual(got, want) {
				t.Errorf("scan errors = %v, want %v", got, want)
			}
		})
	}
}

// waitFor polls cond every 5ms for up to 2s.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within 2s")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestMetricFamilies(t *testing.T) {
	c := ctr("a", "0-3", statNode0Only)
	rt, pr := fakesFor(c)
	a := newScanAgent(t, newTestScanner(t, rt, pr, fourCPUNodeSysfs, cgroupTree(c)), nil)

	a.scanOnce(context.Background())
	want := []string{memoryName, alignedName, numaNodesName, lastSuccessName, scanErrorsName}
	if got := sortedFamilyNames(gatherFamilies(t, a)); !slices.Equal(got, want) {
		t.Errorf("numacheck_* families = %v, want %v", got, want)
	}
}
