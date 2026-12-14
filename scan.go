package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
	podresourcesapi "k8s.io/kubelet/pkg/apis/podresources/v1"
)

// scanResult is the outcome of one successful container scan.
type scanResult struct {
	containers []containerSample
	// skipped counts containers left out of the scan, by the data source that failed for them.
	skipped map[string]int
}

// containerScanner computes the NUMA placement of every running Kubernetes container on the
// node from CRI, the kubelet PodResources API, cgroup v2, and sysfs.
type containerScanner struct {
	sysfs                FileSystem
	sysfsRoot            string
	cgroupFS             FileSystem
	cgroupRoot           string
	cri                  runtimeapi.RuntimeServiceClient
	criEndpoint          string
	podResources         podresourcesapi.PodResourcesListerClient
	podResourcesEndpoint string
	// callTimeout bounds each gRPC call.
	callTimeout time.Duration
	log         *slog.Logger
}

// scan runs one container scan. A node-wide source failure fails the scan and returns the
// source; a failure for one container skips it and is counted in the result.
func (s *containerScanner) scan(ctx context.Context) (scanResult, string, error) {
	numaMap, err := buildNUMAMap(s.sysfs)
	if err != nil {
		return scanResult{}, "sysfs", fmt.Errorf("reading NUMA topology under %s: %w", s.sysfsRoot, err)
	}
	running, err := listRunningContainers(ctx, s.cri, s.callTimeout)
	if err != nil {
		return scanResult{}, "cri", fmt.Errorf("CRI endpoint %s: %w", s.criEndpoint, err)
	}
	exclusive, err := listExclusiveCPUs(ctx, s.podResources, s.callTimeout)
	if err != nil {
		return scanResult{}, "podresources", fmt.Errorf("PodResources endpoint %s: %w", s.podResourcesEndpoint, err)
	}

	// The kubelet never lists some containers of a listed pod, such as ephemeral debug containers.
	type podKey struct{ namespace, pod string }
	listedPods := map[podKey]bool{}
	for k := range exclusive {
		listedPods[podKey{k.namespace, k.pod}] = true
	}

	res := scanResult{skipped: map[string]int{}}
	seen := map[containerKey]string{}
	for _, c := range running {
		id := c.GetId()
		labels := c.GetLabels()
		key := containerKey{namespace: labels[criLabelNamespace], pod: labels[criLabelPod], container: labels[criLabelContainer]}
		if key.namespace == "" || key.pod == "" || key.container == "" {
			s.log.Debug("skipping container without Kubernetes identity labels", "id", id)
			continue
		}
		// Two series with the same labels would make every scrape fail, so keep only the first.
		if prev, ok := seen[key]; ok {
			res.skipped["cri"]++
			s.log.Warn("skipping container with a duplicate Kubernetes identity", "id", id, "duplicate_of", prev,
				"namespace", key.namespace, "pod", key.pod, "container", key.container)
			continue
		}
		seen[key] = id
		isExclusive, ok := exclusive[key]
		if !ok && listedPods[podKey{key.namespace, key.pod}] {
			s.log.Debug("skipping container not listed in its pod's PodResources entry", "id", id,
				"namespace", key.namespace, "pod", key.pod, "container", key.container)
			continue
		}
		if !ok {
			res.skipped["podresources"]++
			s.log.Warn("skipping container missing from PodResources", "id", id,
				"namespace", key.namespace, "pod", key.pod, "container", key.container)
			continue
		}
		sample, src, err := s.sampleContainer(ctx, id, numaMap)
		if err != nil {
			res.skipped[src]++
			s.log.Warn("skipping container", "id", id, "source", src, "error", err)
			continue
		}
		sample.key = key
		sample.exclusive = isExclusive
		s.log.Debug("scanned container", "id", id, "namespace", key.namespace, "pod", key.pod, "container", key.container,
			"aligned", sample.aligned, "cpu_numa_nodes", sample.cpuNUMANodes)
		res.containers = append(res.containers, sample)
	}
	return res, "", nil
}

// sampleContainer computes container id's CPU and memory placement from its cgroup. On failure
// it returns the source that failed.
func (s *containerScanner) sampleContainer(ctx context.Context, id string, numaMap map[int]int) (containerSample, string, error) {
	cgroupsPath, err := containerCgroupsPath(ctx, s.cri, id, s.callTimeout)
	if err != nil {
		return containerSample{}, "cri", err
	}
	// An unparseable cgroupsPath is bad CRI data, not a cgroup read failure.
	dir, err := resolveCgroupDir(s.cgroupRoot, cgroupsPath)
	if err != nil {
		return containerSample{}, "cri", err
	}
	cpus, err := readCgroupCPUs(s.cgroupFS, dir)
	if err != nil {
		return containerSample{}, "cgroup", err
	}
	memory, err := readCgroupNUMAMemory(s.cgroupFS, dir)
	if err != nil {
		return containerSample{}, "cgroup", err
	}

	aligned, _ := numaAlignment(cpus, numaMap, nil, nil)
	// CPUs missing from the NUMA map already make the container unaligned; they add no node.
	localNodes := map[int]bool{}
	for _, cpu := range cpus {
		if node, ok := numaMap[cpu]; ok {
			localNodes[node] = true
		}
	}
	sample := containerSample{aligned: aligned, cpuNUMANodes: len(localNodes)}
	for node, bytes := range memory {
		if localNodes[node] {
			sample.localBytes += bytes
		} else {
			sample.remoteBytes += bytes
		}
	}
	return sample, "", nil
}
