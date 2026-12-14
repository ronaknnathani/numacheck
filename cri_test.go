package main

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
	podresourcesapi "k8s.io/kubelet/pkg/apis/podresources/v1"
)

func TestListRunningContainers(t *testing.T) {
	rt := &fakeRuntime{containers: []*runtimeapi.Container{
		{Id: "running", State: runtimeapi.ContainerState_CONTAINER_RUNNING},
		{Id: "created", State: runtimeapi.ContainerState_CONTAINER_CREATED},
		{Id: "exited", State: runtimeapi.ContainerState_CONTAINER_EXITED},
		{Id: "unknown", State: runtimeapi.ContainerState_CONTAINER_UNKNOWN},
	}}
	cri, _ := startFakeServers(t, rt, &fakePodResources{})

	got, err := listRunningContainers(context.Background(), cri, testCallTimeout)
	if err != nil {
		t.Fatalf("listRunningContainers: %v", err)
	}
	var ids []string
	for _, c := range got {
		ids = append(ids, c.GetId())
	}
	if want := []string{"running"}; !reflect.DeepEqual(ids, want) {
		t.Errorf("running container IDs = %v, want %v", ids, want)
	}
}

func TestContainerCgroupsPath(t *testing.T) {
	rt := &fakeRuntime{
		cgroupsPaths: map[string]string{"ok": "kubepods-pod1.slice:cri-containerd:ok"},
		infos: map[string]map[string]string{
			"nokey":     {"other": "{}"},
			"badjson":   {"info": "{not json"},
			"emptypath": {"info": `{"runtimeSpec":{"linux":{"cgroupsPath":""}}}`},
		},
	}
	cri, _ := startFakeServers(t, rt, &fakePodResources{})

	got, err := containerCgroupsPath(context.Background(), cri, "ok", testCallTimeout)
	if err != nil {
		t.Fatalf("containerCgroupsPath(ok): %v", err)
	}
	if want := "kubepods-pod1.slice:cri-containerd:ok"; got != want {
		t.Errorf("containerCgroupsPath(ok) = %q, want %q", got, want)
	}
	for _, id := range []string{"nokey", "badjson", "emptypath"} {
		if _, err := containerCgroupsPath(context.Background(), cri, id, testCallTimeout); err == nil || !strings.Contains(err.Error(), id) {
			t.Errorf("containerCgroupsPath(%s) error = %v, want error containing the ID", id, err)
		}
	}
}

func TestListExclusiveCPUs(t *testing.T) {
	pr := &fakePodResources{pods: []*podresourcesapi.PodResources{{
		Namespace: "ns",
		Name:      "p",
		Containers: []*podresourcesapi.ContainerResources{
			{Name: "pinned", CpuIds: []int64{2, 3}},
			{Name: "shared"},
		},
	}}}
	_, client := startFakeServers(t, &fakeRuntime{}, pr)

	got, err := listExclusiveCPUs(context.Background(), client, testCallTimeout)
	if err != nil {
		t.Fatalf("listExclusiveCPUs: %v", err)
	}
	want := map[containerKey]bool{
		{namespace: "ns", pod: "p", container: "pinned"}: true,
		{namespace: "ns", pod: "p", container: "shared"}: false,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("listExclusiveCPUs = %v, want %v", got, want)
	}
}

func TestCallTimeout(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	rt := &fakeRuntime{block: block}
	pr := &fakePodResources{block: block}
	cri, prClient := startFakeServers(t, rt, pr)

	start := time.Now()
	_, err := listRunningContainers(context.Background(), cri, 50*time.Millisecond)
	if status.Code(err) != codes.DeadlineExceeded {
		t.Errorf("listRunningContainers on a blocked runtime = %v, want DeadlineExceeded", err)
	}
	_, err = listExclusiveCPUs(context.Background(), prClient, 50*time.Millisecond)
	if status.Code(err) != codes.DeadlineExceeded {
		t.Errorf("listExclusiveCPUs on a blocked kubelet = %v, want DeadlineExceeded", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("blocked calls took %v, want < 1s", d)
	}
}
