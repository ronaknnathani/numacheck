package main

import (
	"context"
	"fmt"
	"time"

	podresourcesapi "k8s.io/kubelet/pkg/apis/podresources/v1"
)

// containerKey is a container's Kubernetes identity.
type containerKey struct {
	namespace, pod, container string
}

// listExclusiveCPUs returns every container the kubelet knows, mapped to whether it was
// allocated exclusive CPUs (non-empty cpu_ids).
func listExclusiveCPUs(ctx context.Context, c podresourcesapi.PodResourcesListerClient, timeout time.Duration) (map[containerKey]bool, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := c.List(ctx, &podresourcesapi.ListPodResourcesRequest{})
	if err != nil {
		return nil, fmt.Errorf("listing pod resources: %w", err)
	}
	out := map[containerKey]bool{}
	for _, pod := range resp.GetPodResources() {
		for _, ctr := range pod.GetContainers() {
			out[containerKey{namespace: pod.GetNamespace(), pod: pod.GetName(), container: ctr.GetName()}] = len(ctr.GetCpuIds()) > 0
		}
	}
	return out, nil
}
