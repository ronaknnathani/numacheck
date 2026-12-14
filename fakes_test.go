package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/test/bufconn"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
	podresourcesapi "k8s.io/kubelet/pkg/apis/podresources/v1"
)

// testCallTimeout bounds each fake gRPC call in tests.
const testCallTimeout = 200 * time.Millisecond

// fakeRuntime is an in-process CRI runtime service. Its fields may be swapped between scans
// under mu.
type fakeRuntime struct {
	runtimeapi.UnimplementedRuntimeServiceServer

	mu         sync.Mutex
	containers []*runtimeapi.Container
	// cgroupsPaths maps a container ID to the cgroupsPath rendered into its verbose status info.
	cgroupsPaths map[string]string
	// infos overrides the verbose status info for a container ID.
	infos     map[string]map[string]string
	listErr   error
	statusErr map[string]error
	// block, when non-nil, makes ListContainers wait until it is closed or the call is cancelled.
	// The response is read after it unblocks.
	block chan struct{}
	// listCalls counts ListContainers calls.
	listCalls int
}

func (f *fakeRuntime) setContainers(cs []*runtimeapi.Container) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.containers = cs
}

func (f *fakeRuntime) setBlock(ch chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.block = ch
}

func (f *fakeRuntime) setListErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listErr = err
}

func (f *fakeRuntime) ListContainers(ctx context.Context, _ *runtimeapi.ListContainersRequest) (*runtimeapi.ListContainersResponse, error) {
	f.mu.Lock()
	f.listCalls++
	block := f.block
	f.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	// Read the response after unblocking so a test can change it while the call waits.
	f.mu.Lock()
	err, cs := f.listErr, f.containers
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return &runtimeapi.ListContainersResponse{Containers: cs}, nil
}

func (f *fakeRuntime) ContainerStatus(_ context.Context, req *runtimeapi.ContainerStatusRequest) (*runtimeapi.ContainerStatusResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := req.GetContainerId()
	if err := f.statusErr[id]; err != nil {
		return nil, err
	}
	resp := &runtimeapi.ContainerStatusResponse{Status: &runtimeapi.ContainerStatus{Id: id}}
	if info, ok := f.infos[id]; ok {
		resp.Info = info
		return resp, nil
	}
	if p, ok := f.cgroupsPaths[id]; ok && req.GetVerbose() {
		// The shape containerd renders into the verbose "info" key.
		b, err := json.Marshal(map[string]any{
			"pid":         1,
			"runtimeSpec": map[string]any{"linux": map[string]any{"cgroupsPath": p}},
		})
		if err != nil {
			return nil, fmt.Errorf("rendering info for %s: %w", id, err)
		}
		resp.Info = map[string]string{"info": string(b)}
	}
	return resp, nil
}

// fakePodResources is an in-process kubelet PodResources lister.
type fakePodResources struct {
	podresourcesapi.UnimplementedPodResourcesListerServer

	mu    sync.Mutex
	pods  []*podresourcesapi.PodResources
	err   error
	block chan struct{}
	// listCalls counts List calls.
	listCalls int
}

func (f *fakePodResources) setPods(pods []*podresourcesapi.PodResources) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pods = pods
}

func (f *fakePodResources) setErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *fakePodResources) List(ctx context.Context, _ *podresourcesapi.ListPodResourcesRequest) (*podresourcesapi.ListPodResourcesResponse, error) {
	f.mu.Lock()
	f.listCalls++
	block, err, pods := f.block, f.err, f.pods
	f.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, err
	}
	return &podresourcesapi.ListPodResourcesResponse{PodResources: pods}, nil
}

// testBackoff makes clients reconnect quickly after a fake server becomes reachable.
var testBackoff = grpc.WithConnectParams(grpc.ConnectParams{
	Backoff:           backoff.Config{BaseDelay: 10 * time.Millisecond, Multiplier: 1, MaxDelay: 10 * time.Millisecond},
	MinConnectTimeout: 100 * time.Millisecond,
})

// dialBufconn connects to lis through the production dialEndpoint.
func dialBufconn(t *testing.T, lis *bufconn.Listener) *grpc.ClientConn {
	t.Helper()
	conn, err := dialEndpoint("passthrough:///bufnet", grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		return lis.DialContext(ctx)
	}), testBackoff)
	if err != nil {
		t.Fatalf("dialing bufconn: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// startFakeServers serves rt and pr over in-process bufconn listeners and returns clients for
// them. Servers and connections are stopped when the test ends.
func startFakeServers(t *testing.T, rt *fakeRuntime, pr *fakePodResources) (runtimeapi.RuntimeServiceClient, podresourcesapi.PodResourcesListerClient) {
	t.Helper()
	rtLis := bufconn.Listen(1 << 20)
	rtSrv := grpc.NewServer()
	runtimeapi.RegisterRuntimeServiceServer(rtSrv, rt)
	go rtSrv.Serve(rtLis)
	t.Cleanup(rtSrv.Stop)

	prLis := bufconn.Listen(1 << 20)
	prSrv := grpc.NewServer()
	podresourcesapi.RegisterPodResourcesListerServer(prSrv, pr)
	go prSrv.Serve(prLis)
	t.Cleanup(prSrv.Stop)

	return runtimeapi.NewRuntimeServiceClient(dialBufconn(t, rtLis)), podresourcesapi.NewPodResourcesListerClient(dialBufconn(t, prLis))
}

// serveFakesOnUnixSockets serves rt and pr on unix sockets and returns their unix:// endpoints,
// for tests that run the real binary. The sockets live in a short temp dir because macOS limits
// socket paths to 104 bytes.
func serveFakesOnUnixSockets(t *testing.T, rt *fakeRuntime, pr *fakePodResources) (criEndpoint, podResourcesEndpoint string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "nc")
	if err != nil {
		t.Fatalf("creating socket dir: %v", err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Errorf("removing socket dir %s: %v", dir, err)
		}
	})
	serve := func(name string, register func(*grpc.Server)) string {
		path := filepath.Join(dir, name)
		lis, err := net.Listen("unix", path)
		if err != nil {
			t.Fatalf("listening on %s: %v", path, err)
		}
		srv := grpc.NewServer()
		register(srv)
		go srv.Serve(lis)
		t.Cleanup(srv.Stop)
		return "unix://" + path
	}
	criEndpoint = serve("cri.sock", func(s *grpc.Server) { runtimeapi.RegisterRuntimeServiceServer(s, rt) })
	podResourcesEndpoint = serve("pr.sock", func(s *grpc.Server) { podresourcesapi.RegisterPodResourcesListerServer(s, pr) })
	return criEndpoint, podResourcesEndpoint
}

// fourCPUNodeSysfs is a simulated sysfs tree with two NUMA nodes (cpus 0-3 and 4-7).
var fourCPUNodeSysfs = map[string]string{
	"devices/system/node/node0/cpulist": "0-3\n",
	"devices/system/node/node1/cpulist": "4-7\n",
}

// testContainer describes one running container: its CRI identity, cgroup contents, and
// PodResources exclusive CPUs.
type testContainer struct {
	id, namespace, pod, name string
	cpus                     string // cpuset.cpus.effective
	numaStat                 string // memory.numa_stat
	exclusiveCPUs            []int64
}

// cgroupsPath returns the systemd-driver cgroup path CRI reports for c. The pod UID is derived
// from c.id, which must not contain "-" (systemd escapes it to "_").
func (c testContainer) cgroupsPath() string {
	return "kubepods-burstable-pod" + c.id + ".slice:cri-containerd:" + c.id
}

// cgroupDir returns c's cgroup directory relative to the cgroup root.
func (c testContainer) cgroupDir() string {
	return filepath.Join("kubepods.slice", "kubepods-burstable.slice", "kubepods-burstable-pod"+c.id+".slice", "cri-containerd-"+c.id+".scope")
}

func (c testContainer) criContainer() *runtimeapi.Container {
	return &runtimeapi.Container{
		Id:    c.id,
		State: runtimeapi.ContainerState_CONTAINER_RUNNING,
		Labels: map[string]string{
			criLabelNamespace: c.namespace,
			criLabelPod:       c.pod,
			criLabelContainer: c.name,
		},
	}
}

// cgroupTree returns the cgroup v2 files for cs, relative to the cgroup root.
func cgroupTree(cs ...testContainer) map[string]string {
	files := map[string]string{"cgroup.controllers": "cpuset cpu memory\n"}
	for _, c := range cs {
		files[filepath.Join(c.cgroupDir(), "cpuset.cpus.effective")] = c.cpus + "\n"
		files[filepath.Join(c.cgroupDir(), "memory.numa_stat")] = c.numaStat
	}
	return files
}

// fakesFor returns a fake runtime and PodResources lister that report cs as running.
func fakesFor(cs ...testContainer) (*fakeRuntime, *fakePodResources) {
	rt := &fakeRuntime{cgroupsPaths: map[string]string{}}
	pr := &fakePodResources{}
	for _, c := range cs {
		rt.containers = append(rt.containers, c.criContainer())
		rt.cgroupsPaths[c.id] = c.cgroupsPath()
		pr.pods = append(pr.pods, &podresourcesapi.PodResources{
			Namespace:  c.namespace,
			Name:       c.pod,
			Containers: []*podresourcesapi.ContainerResources{{Name: c.name, CpuIds: c.exclusiveCPUs}},
		})
	}
	return rt, pr
}

// newTestScanner returns a containerScanner over rt and pr, with sysfs and cgroup trees written
// from sysfsFiles and cgroupFiles under temp dirs.
func newTestScanner(t *testing.T, rt *fakeRuntime, pr *fakePodResources, sysfsFiles, cgroupFiles map[string]string) *containerScanner {
	t.Helper()
	sysRoot, cgRoot := t.TempDir(), t.TempDir()
	writeTree(t, sysRoot, sysfsFiles)
	writeTree(t, cgRoot, cgroupFiles)
	criClient, prClient := startFakeServers(t, rt, pr)
	return &containerScanner{
		sysfs:                sysRootFS{fs: osFS{}, root: sysRoot},
		sysfsRoot:            sysRoot,
		cgroupFS:             osFS{},
		cgroupRoot:           cgRoot,
		cri:                  criClient,
		criEndpoint:          "fake-cri",
		podResources:         prClient,
		podResourcesEndpoint: "fake-podresources",
		callTimeout:          testCallTimeout,
		log:                  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}
