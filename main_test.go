package main

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestMain lets tests run the real main() in a subprocess: when NUMACHECK_TEST_MAIN=1 the test
// binary behaves as numacheck, with os.Args[1:] as its arguments.
func TestMain(m *testing.M) {
	if os.Getenv("NUMACHECK_TEST_MAIN") == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// mainCommand returns a command that runs main() in a subprocess with args.
func mainCommand(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), "NUMACHECK_TEST_MAIN=1", "NODE_NAME=")
	return cmd
}

// runMain runs main() in a subprocess with args and returns its exit code and stderr.
func runMain(t *testing.T, args ...string) (int, string) {
	t.Helper()
	cmd := mainCommand(t, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		t.Fatalf("running numacheck %v: %v", args, err)
	}
	return cmd.ProcessState.ExitCode(), stderr.String()
}

func TestMainSubprocessCLIRejectsServeFlags(t *testing.T) {
	for _, arg := range []string{
		"-listen-address=:1", "-scan-interval=1s", "-node-name=n", "-cri-endpoint=x",
		"-pod-resources-endpoint=x", "-cgroup-root=x", "-sysfs-root=x", "-log-format=json",
	} {
		t.Run(arg, func(t *testing.T) {
			code, stderr := runMain(t, arg)
			if code == 0 {
				t.Errorf("exit code = 0, want non-zero")
			}
			name, _, _ := strings.Cut(arg, "=")
			if want := "flag provided but not defined: " + name; !strings.Contains(stderr, want) {
				t.Errorf("stderr = %q, want it to contain %q", stderr, want)
			}
		})
	}
}

func TestMainSubprocessServeAfterCLIFlag(t *testing.T) {
	code, stderr := runMain(t, "-debug", "serve")
	if code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	if want := "unexpected arguments: serve"; !strings.Contains(stderr, want) {
		t.Errorf("stderr = %q, want it to contain %q", stderr, want)
	}
}

func TestMainSubprocessServe(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, twoNodeSysfs)
	criEndpoint, podResourcesEndpoint := serveFakesOnUnixSockets(t, &fakeRuntime{}, &fakePodResources{})
	cmd := mainCommand(t, "serve", "-listen-address=127.0.0.1:0", "-node-name=n", "-sysfs-root="+root,
		"-cgroup-root="+cgroupV2Root(t), "-cri-endpoint="+criEndpoint, "-pod-resources-endpoint="+podResourcesEndpoint)
	// exec copies the child's stderr into pw; Wait returns once that copy is done.
	pr, pw := io.Pipe()
	cmd.Stderr = pw
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting numacheck serve: %v", err)
	}
	t.Cleanup(func() {
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Logf("killing numacheck serve: %v", err)
		}
	})
	waitErr := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		pw.Close() // unblocks stderr readers, including on an early exit
		waitErr <- err
	}()

	addr := readServingAddress(t, pr)
	waitReady(t, "http://"+addr+"/readyz")

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("sending SIGTERM: %v", err)
	}
	select {
	case err := <-waitErr:
		if err != nil {
			t.Errorf("numacheck serve exited with %v, want exit 0", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("numacheck serve did not exit within 10s of SIGTERM")
	}
}

// readServingAddress reads log lines from r until the "serving" line and returns its address.
// It then keeps draining r in the background so the writer never blocks.
func readServingAddress(t *testing.T, r io.Reader) string {
	t.Helper()
	re := regexp.MustCompile(`msg=serving address=(\S+)`)
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		if m := re.FindStringSubmatch(sc.Text()); m != nil {
			go func() {
				for sc.Scan() {
				}
			}()
			return m[1]
		}
	}
	t.Fatalf("stderr ended before the serving line (scan error: %v)", sc.Err())
	return ""
}

// waitReady polls url for up to 2s until it returns 200.
func waitReady(t *testing.T, url string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		resp, err := http.Get(url)
		if err == nil {
			if cerr := resp.Body.Close(); cerr != nil {
				t.Fatalf("closing %s body: %v", url, cerr)
			}
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s not ready within 2s (last error: %v)", url, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
