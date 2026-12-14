package main

import (
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestResolveCgroupDir(t *testing.T) {
	root := t.TempDir()
	tests := []struct {
		name        string
		cgroupsPath string
		wantRel     string
	}{
		{
			name:        "systemd burstable",
			cgroupsPath: "kubepods-burstable-pod1234_ab.slice:cri-containerd:abc",
			wantRel:     "kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod1234_ab.slice/cri-containerd-abc.scope",
		},
		{
			name:        "systemd besteffort",
			cgroupsPath: "kubepods-besteffort-pod77.slice:cri-containerd:def",
			wantRel:     "kubepods.slice/kubepods-besteffort.slice/kubepods-besteffort-pod77.slice/cri-containerd-def.scope",
		},
		{
			name:        "systemd guaranteed",
			cgroupsPath: "kubepods-pod9.slice:cri-containerd:x",
			wantRel:     "kubepods.slice/kubepods-pod9.slice/cri-containerd-x.scope",
		},
		{
			name:        "cgroupfs burstable",
			cgroupsPath: "/kubepods/burstable/pod1234/abc",
			wantRel:     "kubepods/burstable/pod1234/abc",
		},
		{
			name:        "cgroupfs guaranteed",
			cgroupsPath: "/kubepods/pod9/x",
			wantRel:     "kubepods/pod9/x",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			writeTree(t, root, map[string]string{filepath.Join(tt.wantRel, "cpuset.cpus.effective"): "0-1\n"})
			dir, err := resolveCgroupDir(root, tt.cgroupsPath)
			if err != nil {
				t.Fatalf("resolveCgroupDir(%q) error: %v", tt.cgroupsPath, err)
			}
			if want := filepath.Join(root, tt.wantRel); dir != want {
				t.Fatalf("resolveCgroupDir(%q) = %q, want %q", tt.cgroupsPath, dir, want)
			}
			cpus, err := readCgroupCPUs(osFS{}, dir)
			if err != nil {
				t.Fatalf("reading cpus from resolved dir: %v", err)
			}
			if want := []int{0, 1}; !slices.Equal(cpus, want) {
				t.Errorf("cpus = %v, want %v", cpus, want)
			}
		})
	}
}

func TestResolveCgroupDirInvalid(t *testing.T) {
	for _, p := range []string{"a:b", "::x", "rel/path", "a:b:c:d", ""} {
		if _, err := resolveCgroupDir("/root", p); err == nil || !strings.Contains(err.Error(), `"`+p+`"`) {
			t.Errorf("resolveCgroupDir(%q) error = %v, want error naming the value", p, err)
		}
	}
}

func TestReadCgroupCPUs(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"ok/cpuset.cpus.effective":    "2-5\n",
		"empty/cpuset.cpus.effective": "\n",
	})
	got, err := readCgroupCPUs(osFS{}, filepath.Join(root, "ok"))
	if err != nil {
		t.Fatalf("readCgroupCPUs(ok): %v", err)
	}
	if want := []int{2, 3, 4, 5}; !slices.Equal(got, want) {
		t.Errorf("readCgroupCPUs(ok) = %v, want %v", got, want)
	}
	for _, dir := range []string{"empty", "missing"} {
		path := filepath.Join(root, dir, "cpuset.cpus.effective")
		if _, err := readCgroupCPUs(osFS{}, filepath.Join(root, dir)); err == nil || !strings.Contains(err.Error(), path) {
			t.Errorf("readCgroupCPUs(%s) error = %v, want error containing %q", dir, err, path)
		}
	}
}

func TestReadCgroupNUMAMemory(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"ok/memory.numa_stat":        "anon N0=100 N1=20\nfile N0=5 N1=0\nkernel_stack N0=999 N1=999\n",
		"nofile/memory.numa_stat":    "anon N0=100 N1=20\n",
		"noanon/memory.numa_stat":    "file N0=100 N1=20\n",
		"badvalue/memory.numa_stat":  "anon N0=x\nfile N0=1\n",
		"badnode/memory.numa_stat":   "anon M0=1\nfile N0=1\n",
		"negative/memory.numa_stat":  "anon N0=-1\nfile N0=1\n",
		"emptyfile/memory.numa_stat": "",
	})
	got, err := readCgroupNUMAMemory(osFS{}, filepath.Join(root, "ok"))
	if err != nil {
		t.Fatalf("readCgroupNUMAMemory(ok): %v", err)
	}
	if want := map[int]int64{0: 105, 1: 20}; !reflect.DeepEqual(got, want) {
		t.Errorf("readCgroupNUMAMemory(ok) = %v, want %v", got, want)
	}
	for _, dir := range []string{"nofile", "noanon", "badvalue", "badnode", "negative", "emptyfile", "missing"} {
		path := filepath.Join(root, dir, "memory.numa_stat")
		if _, err := readCgroupNUMAMemory(osFS{}, filepath.Join(root, dir)); err == nil || !strings.Contains(err.Error(), path) {
			t.Errorf("readCgroupNUMAMemory(%s) error = %v, want error containing %q", dir, err, path)
		}
	}
}

func TestCheckCgroupV2(t *testing.T) {
	v2 := t.TempDir()
	writeTree(t, v2, map[string]string{"cgroup.controllers": "cpuset cpu memory\n"})
	if err := checkCgroupV2(osFS{}, v2); err != nil {
		t.Errorf("checkCgroupV2(v2 root) = %v, want nil", err)
	}

	empty := t.TempDir()
	err := checkCgroupV2(osFS{}, empty)
	if err == nil {
		t.Fatal("checkCgroupV2(empty root) = nil, want error")
	}
	for _, want := range []string{"-cgroup-root", empty, "cgroup v2"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("checkCgroupV2(empty root) error = %q, want it to contain %q", err, want)
		}
	}
}
