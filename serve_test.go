package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// envWith returns a getenv that serves vars.
func envWith(vars map[string]string) func(string) string {
	return func(k string) string { return vars[k] }
}

// defaultServeConfig is the config parseServeConfig produces with no flags and NODE_NAME=env-node.
var defaultServeConfig = serveConfig{
	listenAddress:        ":9877",
	nodeName:             "env-node",
	criEndpoint:          "unix:///run/containerd/containerd.sock",
	podResourcesEndpoint: "unix:///var/lib/kubelet/pod-resources/kubelet.sock",
	cgroupRoot:           "/sys/fs/cgroup",
	sysfsRoot:            "/sys",
	logFormat:            "text",
	scanInterval:         30 * time.Second,
	logLevel:             slog.LevelInfo,
}

func TestParseServeConfigValid(t *testing.T) {
	withNode := defaultServeConfig
	withNode.nodeName = "flag-node"
	debug := defaultServeConfig
	debug.logLevel = slog.LevelDebug
	custom := serveConfig{
		listenAddress:        "127.0.0.1:1",
		nodeName:             "env-node",
		criEndpoint:          "unix:///cri.sock",
		podResourcesEndpoint: "unix:///pr.sock",
		cgroupRoot:           "/cg",
		sysfsRoot:            "/s",
		logFormat:            "json",
		scanInterval:         5 * time.Second,
		logLevel:             slog.LevelWarn,
	}

	tests := []struct {
		name string
		args []string
		want serveConfig
	}{
		{name: "defaults with $NODE_NAME", want: defaultServeConfig},
		{name: "-node-name overrides $NODE_NAME", args: []string{"-node-name=flag-node"}, want: withNode},
		{name: "-debug alone", args: []string{"-debug"}, want: debug},
		{name: "-debug agrees with -log-level", args: []string{"-debug", "-log-level=debug"}, want: debug},
		{name: "every flag", args: []string{
			"-listen-address=127.0.0.1:1", "-scan-interval=5s", "-cri-endpoint=unix:///cri.sock",
			"-pod-resources-endpoint=unix:///pr.sock", "-cgroup-root=/cg", "-sysfs-root=/s",
			"-log-format=json", "-log-level=warn",
		}, want: custom},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseServeConfig(tt.args, envWith(map[string]string{"NODE_NAME": "env-node"}), &bytes.Buffer{})
			if err != nil {
				t.Fatalf("parseServeConfig: %v", err)
			}
			if got != tt.want {
				t.Errorf("config = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestParseServeConfigErrors(t *testing.T) {
	const nodeErr = "-node-name is empty and $NODE_NAME is unset or empty; set one"
	noNode := map[string]string{}
	tests := []struct {
		name    string
		args    []string
		env     map[string]string // nil means NODE_NAME=n
		wantErr string
	}{
		{name: "-pid", args: []string{"-pid=1"}, wantErr: "flag provided but not defined: -pid"},
		{name: "-pod", args: []string{"-pod=p"}, wantErr: "flag provided but not defined: -pod"},
		{name: "-container", args: []string{"-container=c"}, wantErr: "flag provided but not defined: -container"},
		{name: "-topo", args: []string{"-topo"}, wantErr: "flag provided but not defined: -topo"},
		{name: "-json", args: []string{"-json"}, wantErr: "flag provided but not defined: -json"},
		{name: "-cpumanager", args: []string{"-cpumanager=x"}, wantErr: "flag provided but not defined: -cpumanager"},
		{name: "no node name", env: noNode, wantErr: nodeErr},
		{name: "empty -node-name and $NODE_NAME", args: []string{"-node-name="}, env: map[string]string{"NODE_NAME": ""}, wantErr: nodeErr},
		{name: "zero interval", args: []string{"-scan-interval=0"}, wantErr: "-scan-interval must be > 0, got 0s"},
		{name: "negative interval", args: []string{"-scan-interval=-1s"}, wantErr: "-scan-interval must be > 0, got -1s"},
		{name: "bad log format", args: []string{"-log-format=xml"}, wantErr: `invalid -log-format "xml": must be text or json`},
		{name: "bad log level", args: []string{"-log-level=trace"},
			wantErr: `invalid value "trace" for flag -log-level: invalid log level "trace": must be one of debug, info, warn, error`},
		{name: "-debug conflicts with -log-level", args: []string{"-debug", "-log-level=info"},
			wantErr: "-debug conflicts with -log-level=info; use one or the other"},
		{name: "positional argument", args: []string{"extra"}, wantErr: "unexpected arguments: extra"},
		{name: "errors are aggregated", args: []string{"-scan-interval=0"}, env: noNode,
			wantErr: nodeErr + "\n-scan-interval must be > 0, got 0s"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := tt.env
			if env == nil {
				env = map[string]string{"NODE_NAME": "n"}
			}
			_, err := parseServeConfig(tt.args, envWith(env), &bytes.Buffer{})
			if err == nil || err.Error() != tt.wantErr {
				t.Errorf("error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestParseServeConfigHelp(t *testing.T) {
	var out bytes.Buffer
	_, err := parseServeConfig([]string{"-h"}, envWith(nil), &out)
	if !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("error = %v, want flag.ErrHelp", err)
	}
	for _, want := range []string{
		"-listen-address", "-scan-interval", "-node-name", "-cri-endpoint", "-pod-resources-endpoint",
		"-cgroup-root", "-sysfs-root", "-log-level", "-debug", "-log-format",
		":9877", "30s", "unix:///run/containerd/containerd.sock",
		"unix:///var/lib/kubelet/pod-resources/kubelet.sock", "/sys/fs/cgroup", `"/sys"`, `"text"`,
		"default info", "$NODE_NAME",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("-h output missing %q:\n%s", want, out.String())
		}
	}
}

func TestNewLogger(t *testing.T) {
	var buf bytes.Buffer
	log := newLogger(&buf, "json", slog.LevelInfo)
	log.Debug("hidden")
	log.Info("shown", "k", "v")
	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("json output %q is not one JSON object: %v", buf.String(), err)
	}
	if rec["msg"] != "shown" || rec["level"] != "INFO" || rec["k"] != "v" {
		t.Errorf("json record = %v, want msg=shown level=INFO k=v", rec)
	}

	buf.Reset()
	newLogger(&buf, "json", slog.LevelDebug).Debug("visible")
	if !strings.Contains(buf.String(), `"msg":"visible"`) {
		t.Errorf("debug-level output = %q, want the debug line", buf.String())
	}

	buf.Reset()
	newLogger(&buf, "text", slog.LevelInfo).Info("hello")
	if !strings.Contains(buf.String(), "level=INFO msg=hello") {
		t.Errorf("text output = %q, want level=INFO msg=hello", buf.String())
	}
}

// listenLocal returns a listener on an ephemeral loopback port.
func listenLocal(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening on 127.0.0.1:0: %v", err)
	}
	return ln
}

func TestRunServeGracefulShutdown(t *testing.T) {
	var calls atomic.Int32
	scan := func(context.Context) (scanResult, string, error) { calls.Add(1); return scanResult{}, "", nil }
	a := newAgent("n1", 10*time.Millisecond, scan, time.Now, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ln := listenLocal(t)
	addr := ln.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- runServe(ctx, ln, a, a.log) }()

	resp, err := http.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("closing /healthz body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("/healthz status = %d, want 200", resp.StatusCode)
	}

	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("runServe = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runServe did not return within 2s of cancellation")
	}
	scansAtReturn := calls.Load()
	time.Sleep(30 * time.Millisecond) // three scan intervals
	if got := calls.Load(); got != scansAtReturn {
		t.Errorf("scans after runServe returned: %d, want %d", got, scansAtReturn)
	}
	if conn, err := net.Dial("tcp", addr); err == nil {
		conn.Close()
		t.Errorf("dialing %s after shutdown succeeded, want connection refused", addr)
	}
}

func TestRunServeListenerError(t *testing.T) {
	a := newTestAgent(t, (&scriptedScan{results: []error{nil}}).scan, nil)
	ln := listenLocal(t)
	if err := ln.Close(); err != nil {
		t.Fatalf("closing listener: %v", err)
	}

	err := runServe(context.Background(), ln, a, a.log)
	if err == nil || !strings.Contains(err.Error(), "serving HTTP on") {
		t.Errorf("runServe = %v, want error containing %q", err, "serving HTTP on")
	}
}

// runServeMain calls serveMain in process with NODE_NAME unset and returns its exit code and
// stderr. It restores the default slog logger that serveMain replaces.
func runServeMain(t *testing.T, args ...string) (int, string) {
	t.Helper()
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	var stderr bytes.Buffer
	code := serveMain(args, envWith(nil), &stderr)
	return code, stderr.String()
}

func TestServeMainBindFailure(t *testing.T) {
	held := listenLocal(t)
	defer held.Close()
	addr := held.Addr().String()

	code, stderr := runServeMain(t, "-listen-address="+addr, "-node-name=n")
	if code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	if want := `numacheck serve: listening on "` + addr + `"`; !strings.Contains(stderr, want) {
		t.Errorf("stderr = %q, want it to contain %q", stderr, want)
	}
}

func TestServeMainHelp(t *testing.T) {
	if code, _ := runServeMain(t, "-h"); code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
}

func TestServeMainInvalidFlag(t *testing.T) {
	code, stderr := runServeMain(t, "-pid=1")
	if code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	if want := "numacheck serve: flag provided but not defined: -pid"; !strings.Contains(stderr, want) {
		t.Errorf("stderr = %q, want it to contain %q", stderr, want)
	}
}
