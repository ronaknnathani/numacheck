package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

// shutdownTimeout bounds how long in-flight HTTP requests may take to drain on shutdown.
const shutdownTimeout = 10 * time.Second

// serveConfig is the validated configuration of numacheck serve.
type serveConfig struct {
	listenAddress string
	nodeName      string
	// criEndpoint, podResourcesEndpoint, and cgroupRoot are consumed by the container scan (w3/w4).
	criEndpoint          string
	podResourcesEndpoint string
	cgroupRoot           string
	sysfsRoot            string
	logFormat            string
	scanInterval         time.Duration
	logLevel             slog.Level
}

// parseServeConfig parses and validates the serve flags in args. getenv supplies $NODE_NAME, and
// usage and parse errors are written to output. All validation failures are returned together.
func parseServeConfig(args []string, getenv func(string) string, output io.Writer) (serveConfig, error) {
	var cfg serveConfig
	var debug bool
	var logLevel logLevelFlag

	fs := flag.NewFlagSet("numacheck serve", flag.ContinueOnError)
	fs.SetOutput(output)
	fs.StringVar(&cfg.listenAddress, "listen-address", ":9877", "host:port to serve HTTP on")
	fs.DurationVar(&cfg.scanInterval, "scan-interval", 30*time.Second, "time between scans")
	fs.StringVar(&cfg.nodeName, "node-name", "", "node name for metric labels (default $NODE_NAME)")
	fs.StringVar(&cfg.criEndpoint, "cri-endpoint", "unix:///run/containerd/containerd.sock", "CRI runtime endpoint")
	fs.StringVar(&cfg.podResourcesEndpoint, "pod-resources-endpoint", "unix:///var/lib/kubelet/pod-resources/kubelet.sock", "kubelet PodResources API endpoint")
	fs.StringVar(&cfg.cgroupRoot, "cgroup-root", "/sys/fs/cgroup", "cgroup v2 filesystem root")
	fs.StringVar(&cfg.sysfsRoot, "sysfs-root", "/sys", "sysfs root")
	fs.Var(&logLevel, "log-level", "log level: debug, info, warn, error (default info)")
	fs.BoolVar(&debug, "debug", false, "alias for -log-level=debug")
	fs.StringVar(&cfg.logFormat, "log-format", "text", "log format: text or json")
	if err := fs.Parse(args); err != nil {
		return serveConfig{}, err
	}

	var errs []error
	if fs.NArg() > 0 {
		errs = append(errs, fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " ")))
	}
	if cfg.nodeName == "" {
		cfg.nodeName = getenv("NODE_NAME")
	}
	if cfg.nodeName == "" {
		errs = append(errs, errors.New("-node-name is empty and $NODE_NAME is unset or empty; set one"))
	}
	if cfg.scanInterval <= 0 {
		errs = append(errs, fmt.Errorf("-scan-interval must be > 0, got %v", cfg.scanInterval))
	}
	if cfg.logFormat != "text" && cfg.logFormat != "json" {
		errs = append(errs, fmt.Errorf("invalid -log-format %q: must be text or json", cfg.logFormat))
	}
	// Unlike the CLI, serve logs at info unless told otherwise.
	cfg.logLevel = slog.LevelInfo
	if debug || logLevel.level != nil {
		level, err := resolveLogLevel(debug, logLevel.level)
		if err != nil {
			errs = append(errs, err)
		}
		cfg.logLevel = level
	}
	if err := errors.Join(errs...); err != nil {
		return serveConfig{}, err
	}
	return cfg, nil
}

// newLogger returns a slog logger writing to w at level, as JSON when format is "json" and as
// text otherwise.
func newLogger(w io.Writer, format string, level slog.Level) *slog.Logger {
	opts := &slog.HandlerOptions{Level: level}
	if format == "json" {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}

// runServe serves a's HTTP endpoints on ln and runs its scan loop until ctx is done, then stops
// scanning and drains the HTTP server. It also returns if the HTTP server fails.
func runServe(ctx context.Context, ln net.Listener, a *agent, log *slog.Logger) error {
	addr := ln.Addr().String()
	srv := &http.Server{Handler: a.handler(), ReadHeaderTimeout: 10 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	loopCtx, cancelLoop := context.WithCancel(ctx)
	defer cancelLoop()
	loopDone := make(chan struct{})
	go func() {
		a.run(loopCtx)
		close(loopDone)
	}()
	log.Info("serving", "address", addr)

	select {
	case <-ctx.Done():
		// loopCtx derives from ctx, so the scan loop is already stopping.
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		err := srv.Shutdown(shutdownCtx)
		<-loopDone
		if err != nil {
			return fmt.Errorf("shutting down HTTP server on %s: %w", addr, err)
		}
		return nil
	case err := <-serveErr:
		cancelLoop()
		<-loopDone
		return fmt.Errorf("serving HTTP on %s: %w", addr, err)
	}
}

// serveMain runs numacheck serve with args (the arguments after "serve") and returns the process
// exit code. Config errors and bind failures are reported on stderr before any scan runs.
func serveMain(args []string, getenv func(string) string, stderr io.Writer) int {
	cfg, err := parseServeConfig(args, getenv, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "numacheck serve: %v\n", err)
		return 1
	}

	log := newLogger(stderr, cfg.logFormat, cfg.logLevel)
	// The reused sysfs readers log through the default logger.
	slog.SetDefault(log)

	ln, err := net.Listen("tcp", cfg.listenAddress)
	if err != nil {
		fmt.Fprintf(stderr, "numacheck serve: listening on %q: %v\n", cfg.listenAddress, err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	fs := sysRootFS{fs: osFS{}, root: cfg.sysfsRoot}
	a := newAgent(cfg.nodeName, cfg.scanInterval, sysfsScan(fs, cfg.sysfsRoot), time.Now, log)
	if err := runServe(ctx, ln, a, log); err != nil {
		log.Error("numacheck serve failed", "error", err)
		return 1
	}
	return 0
}
