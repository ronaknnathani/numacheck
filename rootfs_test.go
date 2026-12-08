package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// writeTree creates each file in files (path relative to root -> content) under root.
func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("creating dir for %s: %v", p, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("writing %s: %v", p, err)
		}
	}
}

// twoNodeSysfs is a simulated sysfs tree with two NUMA nodes (cpus 0-1 and 2-3).
var twoNodeSysfs = map[string]string{
	"devices/system/node/node0/cpulist": "0-1\n",
	"devices/system/node/node1/cpulist": "2-3\n",
}

func TestSysRootFSReadFile(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, twoNodeSysfs)

	got, err := sysRootFS{fs: osFS{}, root: root}.ReadFile("/sys/devices/system/node/node0/cpulist")
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(got) != "0-1\n" {
		t.Errorf("ReadFile = %q, want %q", got, "0-1\n")
	}
}

func TestSysRootFSGlob(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, twoNodeSysfs)

	got, err := sysRootFS{fs: osFS{}, root: root}.Glob("/sys/devices/system/node/node[0-9]*")
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	want := []string{"/sys/devices/system/node/node0", "/sys/devices/system/node/node1"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Glob = %v, want %v", got, want)
	}
}

func TestSysRootFSBuildNUMAMap(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, twoNodeSysfs)

	got, err := buildNUMAMap(sysRootFS{fs: osFS{}, root: root})
	if err != nil {
		t.Fatalf("buildNUMAMap: %v", err)
	}
	want := map[int]int{0: 0, 1: 0, 2: 1, 3: 1}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("buildNUMAMap = %v, want %v", got, want)
	}
}

func TestSysRootFSRejectsPathOutsideSys(t *testing.T) {
	fs := sysRootFS{fs: osFS{}, root: t.TempDir()}
	const path = "/proc/self/stat"

	if _, err := fs.ReadFile(path); err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("ReadFile(%q) error = %v, want error containing %q", path, err, path)
	}
	if _, err := fs.Glob(path); err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("Glob(%q) error = %v, want error containing %q", path, err, path)
	}
}
