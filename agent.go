package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// scanFunc runs one node scan. On failure it returns the data source that failed (one of
// scanSources) and the error.
type scanFunc func(ctx context.Context) (res scanResult, failedSource string, err error)

// scanSources are the source label values of numacheck_scan_errors_total.
var scanSources = []string{"cri", "cgroup", "podresources", "sysfs"}

// agent runs periodic scans and exposes their outcome as Prometheus metrics.
type agent struct {
	scan        scanFunc
	interval    time.Duration
	now         func() time.Time
	log         *slog.Logger
	registry    *prometheus.Registry
	node        string
	scanErrors  *prometheus.CounterVec
	lastSuccess *prometheus.GaugeVec
	containers  *containerCollector
	// ready is set after the first successful scan and never cleared.
	ready atomic.Bool
}

// newAgent returns an agent for nodeName that runs scan every interval and timestamps
// successful scans with now.
func newAgent(nodeName string, interval time.Duration, scan scanFunc, now func() time.Time, log *slog.Logger) *agent {
	a := &agent{
		scan:     scan,
		interval: interval,
		now:      now,
		log:      log,
		registry: prometheus.NewRegistry(),
		node:     nodeName,
		scanErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "numacheck_scan_errors_total",
			Help: "Scan failures, by the data source that failed.",
		}, []string{"node", "source"}),
		lastSuccess: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "numacheck_last_successful_scan_timestamp_seconds",
			Help: "Unix time of the last fully successful scan.",
		}, []string{"node"}),
		containers: newContainerCollector(nodeName),
	}
	// Pre-create every source series so all four are exported at 0 from startup.
	for _, s := range scanSources {
		a.scanErrors.WithLabelValues(nodeName, s)
	}
	a.registry.MustRegister(
		a.scanErrors,
		a.lastSuccess,
		a.containers,
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	return a
}

// scanOnce runs one scan and records its outcome. A successful scan publishes its containers and
// counts its skipped containers; a failed one leaves the published containers untouched. A scan
// interrupted by ctx cancellation (shutdown) is not counted as a source failure.
func (a *agent) scanOnce(ctx context.Context) {
	a.log.Debug("scan started")
	start := time.Now()
	res, src, err := a.scan(ctx)
	if ctx.Err() != nil {
		a.log.Debug("scan cancelled")
		return
	}
	if err != nil {
		a.scanErrors.WithLabelValues(a.node, src).Inc()
		a.log.Error("scan failed", "source", src, "error", err)
		return
	}
	for src, n := range res.skipped {
		a.scanErrors.WithLabelValues(a.node, src).Add(float64(n))
	}
	a.containers.publish(res.containers)
	a.lastSuccess.WithLabelValues(a.node).Set(float64(a.now().UnixNano()) / 1e9)
	a.ready.Store(true)
	a.log.Debug("scan finished", "duration", time.Since(start), "containers", len(res.containers), "skipped", res.skipped)
}

// run scans immediately and then every interval until ctx is done. No scan starts after ctx is
// cancelled, even if a tick races with the cancellation.
func (a *agent) run(ctx context.Context) {
	ticker := time.NewTicker(a.interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		a.scanOnce(ctx)
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

// handler serves /metrics, /healthz, and /readyz from the agent's current state. Requests never
// trigger a scan.
func (a *agent) handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(a.registry, promhttp.HandlerOpts{}))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !a.ready.Load() {
			http.Error(w, "no successful scan yet", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintln(w, "ok")
	})
	return mux
}

// sysfsScan returns the w2 scan: reading NUMA topology through fs, whose /sys is relocated
// to root.
func sysfsScan(fs FileSystem, root string) scanFunc {
	return func(ctx context.Context) (scanResult, string, error) {
		if _, err := buildNUMAMap(fs); err != nil {
			return scanResult{}, "sysfs", fmt.Errorf("reading NUMA topology under %s: %w", root, err)
		}
		return scanResult{}, "", nil
	}
}
