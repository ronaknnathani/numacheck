package main

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials/insecure"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// CRI container labels that carry a container's Kubernetes identity.
const (
	criLabelNamespace = "io.kubernetes.pod.namespace"
	criLabelPod       = "io.kubernetes.pod.name"
	criLabelContainer = "io.kubernetes.container.name"
)

// rpcTimeout bounds each CRI and PodResources call, so a hung runtime or kubelet cannot stall
// the scan loop.
const rpcTimeout = 10 * time.Second

// dialEndpoint returns a client connection to a gRPC endpoint such as unix:///run/x.sock. It does
// not connect until the first call, so an unreachable endpoint at startup is left to scan-time
// failure handling. Reconnect backoff is capped at rpcTimeout so readiness recovers soon after
// the endpoint comes back.
func dialEndpoint(endpoint string, extra ...grpc.DialOption) (*grpc.ClientConn, error) {
	bo := backoff.DefaultConfig
	bo.MaxDelay = rpcTimeout
	opts := append([]grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithConnectParams(grpc.ConnectParams{Backoff: bo}),
	}, extra...)
	conn, err := grpc.NewClient(endpoint, opts...)
	if err != nil {
		return nil, fmt.Errorf("creating gRPC client for %s: %w", endpoint, err)
	}
	return conn, nil
}

// listRunningContainers returns the containers c reports in state CONTAINER_RUNNING.
func listRunningContainers(ctx context.Context, c runtimeapi.RuntimeServiceClient, timeout time.Duration) ([]*runtimeapi.Container, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := c.ListContainers(ctx, &runtimeapi.ListContainersRequest{})
	if err != nil {
		return nil, fmt.Errorf("listing containers from CRI: %w", err)
	}
	var running []*runtimeapi.Container
	for _, ctr := range resp.GetContainers() {
		if ctr.GetState() == runtimeapi.ContainerState_CONTAINER_RUNNING {
			running = append(running, ctr)
		}
	}
	return running, nil
}

// containerCgroupsPath returns container id's cgroup path from the runtime's verbose status
// info (containerd: info.runtimeSpec.linux.cgroupsPath), since CRI has no typed field for it.
func containerCgroupsPath(ctx context.Context, c runtimeapi.RuntimeServiceClient, id string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := c.ContainerStatus(ctx, &runtimeapi.ContainerStatusRequest{ContainerId: id, Verbose: true})
	if err != nil {
		return "", fmt.Errorf("getting CRI status of container %s: %w", id, err)
	}
	raw, ok := resp.GetInfo()["info"]
	if !ok {
		return "", fmt.Errorf("CRI status of container %s has no verbose \"info\"", id)
	}
	var info struct {
		RuntimeSpec struct {
			Linux struct {
				CgroupsPath string `json:"cgroupsPath"`
			} `json:"linux"`
		} `json:"runtimeSpec"`
	}
	if err := json.Unmarshal([]byte(raw), &info); err != nil {
		return "", fmt.Errorf("parsing CRI status info of container %s: %w", id, err)
	}
	if info.RuntimeSpec.Linux.CgroupsPath == "" {
		return "", fmt.Errorf("CRI status info of container %s has an empty runtimeSpec.linux.cgroupsPath", id)
	}
	return info.RuntimeSpec.Linux.CgroupsPath, nil
}
