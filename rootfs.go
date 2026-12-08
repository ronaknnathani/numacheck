package main

import (
	"fmt"
	"path/filepath"
	"strings"
)

// sysRootFS is a FileSystem that serves /sys/... paths from root, so the existing sysfs readers
// work against a relocated host mount or a simulated tree. Glob results are mapped back to
// /sys/... so callers can keep joining paths onto them.
type sysRootFS struct {
	fs   FileSystem
	root string
}

// mapPath rewrites a /sys/... path onto root.
func (s sysRootFS) mapPath(path string) (string, error) {
	rel, ok := strings.CutPrefix(path, "/sys/")
	if !ok {
		return "", fmt.Errorf("sysRootFS: path %q is not under /sys", path)
	}
	return filepath.Join(s.root, rel), nil
}

func (s sysRootFS) ReadFile(path string) ([]byte, error) {
	p, err := s.mapPath(path)
	if err != nil {
		return nil, err
	}
	return s.fs.ReadFile(p)
}

func (s sysRootFS) Glob(pattern string) ([]string, error) {
	p, err := s.mapPath(pattern)
	if err != nil {
		return nil, err
	}
	matches, err := s.fs.Glob(p)
	if err != nil {
		return nil, fmt.Errorf("sysRootFS: globbing %q: %w", p, err)
	}
	out := make([]string, len(matches))
	for i, m := range matches {
		rel, err := filepath.Rel(s.root, m)
		if err != nil {
			return nil, fmt.Errorf("sysRootFS: mapping %q back under /sys: %w", m, err)
		}
		out[i] = "/sys/" + rel
	}
	return out, nil
}
