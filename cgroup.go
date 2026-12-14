package main

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// checkCgroupV2 returns an error unless root is a cgroup v2 unified hierarchy, detected by the
// cgroup.controllers file that only v2 has at its root.
func checkCgroupV2(fs FileSystem, root string) error {
	path := filepath.Join(root, "cgroup.controllers")
	if _, err := fs.ReadFile(path); err != nil {
		return fmt.Errorf("-cgroup-root %q is not a cgroup v2 unified hierarchy (reading %s: %v); numacheck serve requires cgroup v2", root, path, err)
	}
	return nil
}

// resolveCgroupDir returns the cgroup directory under root for the cgroupsPath that CRI reports.
// It accepts both kubelet cgroup drivers:
//   - systemd: "<slice>:<prefix>:<name>", e.g. "kubepods-burstable-pod<uid>.slice:cri-containerd:<id>",
//     which lives at kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod<uid>.slice/cri-containerd-<id>.scope
//   - cgroupfs: an absolute path such as "/kubepods/burstable/pod<uid>/<id>"
func resolveCgroupDir(root, cgroupsPath string) (string, error) {
	if strings.HasPrefix(cgroupsPath, "/") {
		return filepath.Join(root, cgroupsPath), nil
	}
	if !strings.Contains(cgroupsPath, ":") {
		return "", fmt.Errorf("cgroup path %q is neither systemd (slice:prefix:name) nor cgroupfs (absolute) form", cgroupsPath)
	}
	parts := strings.Split(cgroupsPath, ":")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", fmt.Errorf("systemd cgroup path %q: want exactly 3 non-empty parts slice:prefix:name", cgroupsPath)
	}
	slice, ok := strings.CutSuffix(parts[0], ".slice")
	if !ok {
		return "", fmt.Errorf("systemd cgroup path %q: slice %q does not end in .slice", cgroupsPath, parts[0])
	}
	// systemd nests a slice "a-b-c.slice" under "a.slice/a-b.slice/".
	dir := root
	var prefix string
	for _, unit := range strings.Split(slice, "-") {
		if unit == "" {
			return "", fmt.Errorf("systemd cgroup path %q: slice %q has an empty component", cgroupsPath, parts[0])
		}
		if prefix != "" {
			prefix += "-"
		}
		prefix += unit
		dir = filepath.Join(dir, prefix+".slice")
	}
	return filepath.Join(dir, parts[1]+"-"+parts[2]+".scope"), nil
}

// readCgroupCPUs returns the CPUs in dir's cpuset.cpus.effective.
func readCgroupCPUs(fs FileSystem, dir string) ([]int, error) {
	path := filepath.Join(dir, "cpuset.cpus.effective")
	data, err := fs.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	cpus, err := expandCPUList(strings.TrimSpace(string(data)))
	if err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	return cpus, nil
}

// readCgroupNUMAMemory returns the container memory per NUMA node from dir's memory.numa_stat,
// as the sum of its anon and file lines. file already includes shmem, and kernel memory lines
// are left out.
func readCgroupNUMAMemory(fs FileSystem, dir string) (map[int]int64, error) {
	path := filepath.Join(dir, "memory.numa_stat")
	data, err := fs.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	perNode := map[int]int64{}
	seen := map[string]bool{}
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(line)
		if len(fields) == 0 || (fields[0] != "anon" && fields[0] != "file") {
			continue
		}
		seen[fields[0]] = true
		for _, tok := range fields[1:] {
			node, bytes, err := parseNUMAStatToken(tok)
			if err != nil {
				return nil, fmt.Errorf("parsing %s line %q: %w", path, fields[0], err)
			}
			perNode[node] += bytes
		}
	}
	for _, key := range []string{"anon", "file"} {
		if !seen[key] {
			return nil, fmt.Errorf("parsing %s: no %q line", path, key)
		}
	}
	return perNode, nil
}

// parseNUMAStatToken parses one "N<node>=<bytes>" token of memory.numa_stat.
func parseNUMAStatToken(tok string) (int, int64, error) {
	k, v, ok := strings.Cut(tok, "=")
	nodeStr, isNode := strings.CutPrefix(k, "N")
	if !ok || !isNode {
		return 0, 0, fmt.Errorf("token %q is not N<node>=<bytes>", tok)
	}
	node, err := strconv.Atoi(nodeStr)
	if err != nil || node < 0 {
		return 0, 0, fmt.Errorf("token %q has an invalid node", tok)
	}
	bytes, err := strconv.ParseInt(v, 10, 64)
	if err != nil || bytes < 0 {
		return 0, 0, fmt.Errorf("token %q has an invalid byte count", tok)
	}
	return node, bytes, nil
}
