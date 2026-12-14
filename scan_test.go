package main

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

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

// samplesByKey indexes res.containers by container identity.
func samplesByKey(res scanResult) map[containerKey]containerSample {
	out := map[containerKey]containerSample{}
	for _, s := range res.containers {
		out[s.key] = s
	}
	return out
}

func TestContainerScannerValues(t *testing.T) {
	cs := []testContainer{
		ctr("aligned", "0-3", statBothNodes, 0, 1, 2, 3),
		ctr("cross", "2-5", statBothNodes),
		ctr("unmapped", "0-3,8", statNode0Only),
	}
	rt, pr := fakesFor(cs...)
	s := newTestScanner(t, rt, pr, fourCPUNodeSysfs, cgroupTree(cs...))

	res, src, err := s.scan(context.Background())
	if err != nil {
		t.Fatalf("scan = (%q, %v), want success", src, err)
	}
	want := map[containerKey]containerSample{
		cs[0].key(): {key: cs[0].key(), exclusive: true, aligned: true, cpuNUMANodes: 1, localBytes: 105, remoteBytes: 20},
		cs[1].key(): {key: cs[1].key(), aligned: false, cpuNUMANodes: 2, localBytes: 125, remoteBytes: 0},
		cs[2].key(): {key: cs[2].key(), aligned: false, cpuNUMANodes: 1, localBytes: 105, remoteBytes: 0},
	}
	if got := samplesByKey(res); !reflect.DeepEqual(got, want) {
		t.Errorf("samples = %+v, want %+v", got, want)
	}
	if len(res.skipped) != 0 {
		t.Errorf("skipped = %v, want none", res.skipped)
	}
}

func TestContainerScannerNodeWideFailure(t *testing.T) {
	c := ctr("a", "0-3", statNode0Only)

	t.Run("sysfs", func(t *testing.T) {
		rt, pr := fakesFor(c)
		s := newTestScanner(t, rt, pr, nil, cgroupTree(c))
		_, src, err := s.scan(context.Background())
		if src != "sysfs" || err == nil || !strings.Contains(err.Error(), s.sysfsRoot) {
			t.Errorf("scan = (%q, %v), want (sysfs, error containing %q)", src, err, s.sysfsRoot)
		}
		if rt.listCalls != 0 || pr.listCalls != 0 {
			t.Errorf("CRI/PodResources list calls = %d/%d after a sysfs failure, want 0/0", rt.listCalls, pr.listCalls)
		}
	})
	t.Run("cri", func(t *testing.T) {
		rt, pr := fakesFor(c)
		rt.listErr = errors.New("runtime down")
		s := newTestScanner(t, rt, pr, fourCPUNodeSysfs, cgroupTree(c))
		_, src, err := s.scan(context.Background())
		if src != "cri" || err == nil || !strings.Contains(err.Error(), "fake-cri") {
			t.Errorf("scan = (%q, %v), want (cri, error containing the endpoint)", src, err)
		}
		if pr.listCalls != 0 {
			t.Errorf("PodResources list calls = %d after a CRI failure, want 0", pr.listCalls)
		}
	})
	t.Run("podresources", func(t *testing.T) {
		rt, pr := fakesFor(c)
		pr.err = errors.New("kubelet down")
		s := newTestScanner(t, rt, pr, fourCPUNodeSysfs, cgroupTree(c))
		_, src, err := s.scan(context.Background())
		if src != "podresources" || err == nil || !strings.Contains(err.Error(), "fake-podresources") {
			t.Errorf("scan = (%q, %v), want (podresources, error containing the endpoint)", src, err)
		}
	})
}

func TestContainerScannerPerContainerFailure(t *testing.T) {
	good := ctr("good", "0-3", statNode0Only)
	bad := ctr("bad", "4-7", statNode0Only)
	onlyGood := []containerKey{good.key()}
	tests := []struct {
		name string
		// breakIt makes bad fail given the fakes and the cgroup tree before it is written.
		breakIt    func(rt *fakeRuntime, pr *fakePodResources, cg map[string]string)
		wantSource   string
		wantReported []containerKey
	}{
		{"missing cgroup dir", func(_ *fakeRuntime, _ *fakePodResources, cg map[string]string) {
			delete(cg, filepath.Join(bad.cgroupDir(), "cpuset.cpus.effective"))
			delete(cg, filepath.Join(bad.cgroupDir(), "memory.numa_stat"))
		}, "cgroup", onlyGood},
		{"malformed cpuset", func(_ *fakeRuntime, _ *fakePodResources, cg map[string]string) {
			cg[filepath.Join(bad.cgroupDir(), "cpuset.cpus.effective")] = "x-y\n"
		}, "cgroup", onlyGood},
		{"malformed numa_stat", func(_ *fakeRuntime, _ *fakePodResources, cg map[string]string) {
			cg[filepath.Join(bad.cgroupDir(), "memory.numa_stat")] = "anon N0=1\n"
		}, "cgroup", onlyGood},
		{"unparseable cgroup path", func(rt *fakeRuntime, _ *fakePodResources, _ map[string]string) {
			rt.cgroupsPaths[bad.id] = "relative/path"
		}, "cgroup", onlyGood},
		{"status call fails", func(rt *fakeRuntime, _ *fakePodResources, _ map[string]string) {
			rt.statusErr = map[string]error{bad.id: errors.New("no such container")}
		}, "cri", onlyGood},
		{"absent from PodResources", func(_ *fakeRuntime, pr *fakePodResources, _ map[string]string) {
			pr.pods = pr.pods[:1]
		}, "podresources", onlyGood},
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

func TestContainerScannerSkipsUnlabeled(t *testing.T) {
	c := ctr("a", "0-3", statNode0Only)
	rt, pr := fakesFor(c)
	rt.containers = append(rt.containers, &runtimeapi.Container{
		Id:     "sandboxish",
		State:  runtimeapi.ContainerState_CONTAINER_RUNNING,
		Labels: map[string]string{criLabelNamespace: "ns", criLabelPod: ""},
	})
	s := newTestScanner(t, rt, pr, fourCPUNodeSysfs, cgroupTree(c))
	res, _, err := s.scan(context.Background())
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(res.containers) != 1 || len(res.skipped) != 0 {
		t.Errorf("scan = %d containers, skipped %v; want 1 container, none skipped", len(res.containers), res.skipped)
	}
}
