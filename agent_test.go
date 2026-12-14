package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

// fixedNow is the injected clock for agent tests.
var fixedNow = time.Unix(1_700_000_000, 0)

const (
	scanErrorsName  = "numacheck_scan_errors_total"
	lastSuccessName = "numacheck_last_successful_scan_timestamp_seconds"
)

// scriptedScan returns a scanFunc that returns results[i] on call i and counts calls.
type scriptedScan struct {
	results []error
	calls   int
}

func (s *scriptedScan) scan(ctx context.Context) (scanResult, string, error) {
	err := s.results[s.calls]
	s.calls++
	if err != nil {
		return scanResult{}, "sysfs", err
	}
	return scanResult{}, "", nil
}

func newTestAgent(t *testing.T, scan scanFunc, log *slog.Logger) *agent {
	t.Helper()
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return newAgent("n1", time.Hour, scan, func() time.Time { return fixedNow }, log)
}

// gatherFamilies returns the agent's numacheck_* metric families keyed by name.
func gatherFamilies(t *testing.T, a *agent) map[string]*dto.MetricFamily {
	t.Helper()
	mfs, err := a.registry.Gather()
	if err != nil {
		t.Fatalf("gathering metrics: %v", err)
	}
	out := map[string]*dto.MetricFamily{}
	for _, mf := range mfs {
		if strings.HasPrefix(mf.GetName(), "numacheck_") {
			out[mf.GetName()] = mf
		}
	}
	return out
}

// scanErrorValues returns numacheck_scan_errors_total values keyed by source, asserting every
// series carries exactly the labels {node="n1", source}.
func scanErrorValues(t *testing.T, mf *dto.MetricFamily) map[string]float64 {
	t.Helper()
	if mf.GetType() != dto.MetricType_COUNTER {
		t.Fatalf("%s type = %v, want COUNTER", scanErrorsName, mf.GetType())
	}
	out := map[string]float64{}
	for _, m := range mf.GetMetric() {
		labels := map[string]string{}
		for _, lp := range m.GetLabel() {
			labels[lp.GetName()] = lp.GetValue()
		}
		if len(labels) != 2 || labels["node"] != "n1" {
			t.Fatalf("%s labels = %v, want exactly {node=n1, source}", scanErrorsName, labels)
		}
		out[labels["source"]] = m.GetCounter().GetValue()
	}
	return out
}

func TestAgentScanInitialMetrics(t *testing.T) {
	a := newTestAgent(t, (&scriptedScan{}).scan, nil)

	fams := gatherFamilies(t, a)
	if _, ok := fams[lastSuccessName]; ok {
		t.Errorf("%s present before any successful scan", lastSuccessName)
	}
	want := map[string]float64{"cri": 0, "cgroup": 0, "podresources": 0, "sysfs": 0}
	if got := scanErrorValues(t, fams[scanErrorsName]); !reflect.DeepEqual(got, want) {
		t.Errorf("scan errors = %v, want %v", got, want)
	}
}

func TestAgentScanFailure(t *testing.T) {
	var logBuf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logBuf, nil))
	a := newTestAgent(t, (&scriptedScan{results: []error{errors.New("boom")}}).scan, log)

	a.scanOnce(context.Background())

	fams := gatherFamilies(t, a)
	if _, ok := fams[lastSuccessName]; ok {
		t.Errorf("%s present after a failed scan", lastSuccessName)
	}
	want := map[string]float64{"cri": 0, "cgroup": 0, "podresources": 0, "sysfs": 1}
	if got := scanErrorValues(t, fams[scanErrorsName]); !reflect.DeepEqual(got, want) {
		t.Errorf("scan errors = %v, want %v", got, want)
	}

	type logRecord struct {
		Level  string `json:"level"`
		Msg    string `json:"msg"`
		Source string `json:"source"`
		Error  string `json:"error"`
	}
	var rec logRecord
	if err := json.Unmarshal(logBuf.Bytes(), &rec); err != nil {
		t.Fatalf("parsing log %q: %v", logBuf.String(), err)
	}
	wantRec := logRecord{Level: "ERROR", Msg: "scan failed", Source: "sysfs", Error: "boom"}
	if rec != wantRec {
		t.Errorf("log record = %+v, want %+v", rec, wantRec)
	}
}

func TestAgentScanSuccessSetsTimestamp(t *testing.T) {
	a := newTestAgent(t, (&scriptedScan{results: []error{nil, errors.New("boom")}}).scan, nil)

	for range 2 { // success, then failure: the timestamp must keep the first value.
		a.scanOnce(context.Background())
		mf := gatherFamilies(t, a)[lastSuccessName]
		if mf == nil {
			t.Fatalf("%s missing after a successful scan", lastSuccessName)
		}
		if mf.GetType() != dto.MetricType_GAUGE || len(mf.GetMetric()) != 1 {
			t.Fatalf("%s = %v, want one GAUGE series", lastSuccessName, mf)
		}
		m := mf.GetMetric()[0]
		if len(m.GetLabel()) != 1 || m.GetLabel()[0].GetName() != "node" || m.GetLabel()[0].GetValue() != "n1" {
			t.Errorf("%s labels = %v, want exactly {node=n1}", lastSuccessName, m.GetLabel())
		}
		if got := m.GetGauge().GetValue(); got != 1.7e9 {
			t.Errorf("%s = %v, want 1.7e9", lastSuccessName, got)
		}
	}
}

func TestAgentScanCancelledIncrementsNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	a := newTestAgent(t, func(context.Context) (scanResult, string, error) {
		cancel()
		return scanResult{}, "sysfs", context.Canceled
	}, nil)

	a.scanOnce(ctx)

	want := map[string]float64{"cri": 0, "cgroup": 0, "podresources": 0, "sysfs": 0}
	if got := scanErrorValues(t, gatherFamilies(t, a)[scanErrorsName]); !reflect.DeepEqual(got, want) {
		t.Errorf("scan errors = %v, want %v", got, want)
	}
}

// signalingScan returns a successful scanFunc that sends on calls each time it runs.
func signalingScan(calls chan<- struct{}) scanFunc {
	return func(context.Context) (scanResult, string, error) {
		calls <- struct{}{}
		return scanResult{}, "", nil
	}
}

// waitScans waits up to 1s for n sends on calls.
func waitScans(t *testing.T, calls <-chan struct{}, n int) {
	t.Helper()
	for i := range n {
		select {
		case <-calls:
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for scan %d of %d", i+1, n)
		}
	}
}

func TestAgentRunFirstScanImmediate(t *testing.T) {
	calls := make(chan struct{}, 10)
	a := newTestAgent(t, signalingScan(calls), nil) // interval 1h
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.run(ctx); close(done) }()

	waitScans(t, calls, 1)
	cancel()
	<-done
	if len(calls) != 0 {
		t.Errorf("got %d extra scans, want 0", len(calls))
	}
}

func TestAgentRunRepeats(t *testing.T) {
	calls := make(chan struct{}, 100)
	a := newTestAgent(t, signalingScan(calls), nil)
	a.interval = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.run(ctx)

	waitScans(t, calls, 2)
}

func TestAgentRunStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	a := newTestAgent(t, func(context.Context) (scanResult, string, error) {
		calls++
		cancel()
		return scanResult{}, "", nil
	}, nil)
	a.interval = time.Millisecond
	done := make(chan struct{})
	go func() { a.run(ctx); close(done) }()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("run did not return within 1s of cancellation")
	}
	if calls != 1 {
		t.Errorf("scan calls = %d, want 1", calls)
	}
}

// get serves a GET of path from h and returns the response.
func get(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

// scrapeFamilies GETs /metrics, parses it as Prometheus text, and returns the numacheck_*
// families.
func scrapeFamilies(t *testing.T, h http.Handler) map[string]*dto.MetricFamily {
	t.Helper()
	rec := get(t, h, "/metrics")
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("/metrics Content-Type = %q, want text/plain prefix", ct)
	}
	parser := expfmt.NewTextParser(model.UTF8Validation)
	mfs, err := parser.TextToMetricFamilies(rec.Body)
	if err != nil {
		t.Fatalf("parsing /metrics: %v", err)
	}
	out := map[string]*dto.MetricFamily{}
	for name, mf := range mfs {
		if strings.HasPrefix(name, "numacheck_") {
			out[name] = mf
		}
	}
	return out
}

func sortedFamilyNames(fams map[string]*dto.MetricFamily) []string {
	return slices.Sorted(maps.Keys(fams))
}

func TestAgentHandlerHealthz(t *testing.T) {
	a := newTestAgent(t, (&scriptedScan{}).scan, nil)
	if rec := get(t, a.handler(), "/healthz"); rec.Code != http.StatusOK {
		t.Errorf("/healthz status = %d, want 200", rec.Code)
	}
}

func TestAgentHandlerReadyz(t *testing.T) {
	a := newTestAgent(t, (&scriptedScan{results: []error{errors.New("boom"), nil, errors.New("boom")}}).scan, nil)
	h := a.handler()

	if rec := get(t, h, "/readyz"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("/readyz before any scan = %d, want 503", rec.Code)
	}
	want := []int{http.StatusServiceUnavailable, http.StatusOK, http.StatusOK} // fail, succeed, fail
	var got []int
	for range want {
		a.scanOnce(context.Background())
		got = append(got, get(t, h, "/readyz").Code)
	}
	if !slices.Equal(got, want) {
		t.Errorf("/readyz after each scan = %v, want %v", got, want)
	}
}

func TestAgentHandlerMetrics(t *testing.T) {
	scan := &scriptedScan{results: []error{nil}}
	a := newTestAgent(t, scan.scan, nil)
	h := a.handler()

	if got, want := sortedFamilyNames(scrapeFamilies(t, h)), []string{scanErrorsName}; !slices.Equal(got, want) {
		t.Errorf("families before success = %v, want %v", got, want)
	}

	a.scanOnce(context.Background())
	fams := scrapeFamilies(t, h)
	if got, want := sortedFamilyNames(fams), []string{lastSuccessName, scanErrorsName}; !slices.Equal(got, want) {
		t.Errorf("families after success = %v, want %v", got, want)
	}
	ts := fams[lastSuccessName]
	if ts.GetType() != dto.MetricType_GAUGE || len(ts.GetMetric()) != 1 {
		t.Fatalf("%s = %v, want one GAUGE series", lastSuccessName, ts)
	}
	if l := ts.GetMetric()[0].GetLabel(); len(l) != 1 || l[0].GetName() != "node" {
		t.Errorf("%s labels = %v, want exactly {node}", lastSuccessName, l)
	}
	want := map[string]float64{"cri": 0, "cgroup": 0, "podresources": 0, "sysfs": 0}
	if got := scanErrorValues(t, fams[scanErrorsName]); !reflect.DeepEqual(got, want) {
		t.Errorf("scan errors = %v, want %v", got, want)
	}
}

func TestAgentHandlerScrapesDoNotScan(t *testing.T) {
	scan := &scriptedScan{results: []error{nil}}
	a := newTestAgent(t, scan.scan, nil)
	h := a.handler()
	a.scanOnce(context.Background())

	for range 5 {
		scrapeFamilies(t, h)
	}
	if scan.calls != 1 {
		t.Errorf("scan calls = %d, want 1", scan.calls)
	}
}

func TestAgentHandlerUnknownPath(t *testing.T) {
	a := newTestAgent(t, (&scriptedScan{}).scan, nil)
	if rec := get(t, a.handler(), "/nope"); rec.Code != http.StatusNotFound {
		t.Errorf("/nope status = %d, want 404", rec.Code)
	}
}

func TestAgentScanPublishesContainersAndSkips(t *testing.T) {
	sample := containerSample{key: containerKey{namespace: "ns", pod: "p", container: "c"}, aligned: true, cpuNUMANodes: 1, localBytes: 7}
	outcomes := []func() (scanResult, string, error){
		func() (scanResult, string, error) {
			return scanResult{containers: []containerSample{sample}, skipped: map[string]int{"cgroup": 1}}, "", nil
		},
		func() (scanResult, string, error) { return scanResult{}, "cri", errors.New("boom") },
		func() (scanResult, string, error) { return scanResult{}, "", context.Canceled },
	}
	calls := 0
	ctx, cancel := context.WithCancel(context.Background())
	a := newTestAgent(t, func(context.Context) (scanResult, string, error) {
		o := outcomes[calls]
		calls++
		if calls == len(outcomes) {
			cancel()
		}
		return o()
	}, nil)
	h := a.handler()

	assertPublished := func(stage string) {
		t.Helper()
		fams := gatherFamilies(t, a)
		want := []series{{containerLabels("ns", "p", "c", "cpu_pinning", "shared"), 1}}
		if got := familySeries(t, fams[alignedName]); !reflect.DeepEqual(got, want) {
			t.Errorf("aligned series %s = %v, want %v", stage, got, want)
		}
		if got := familySeries(t, fams[lastSuccessName]); len(got) != 1 || got[0].value != 1.7e9 {
			t.Errorf("%s %s = %v, want one series at 1.7e9", lastSuccessName, stage, got)
		}
	}

	a.scanOnce(ctx)
	assertPublished("after success")
	if rec := get(t, h, "/readyz"); rec.Code != http.StatusOK {
		t.Errorf("/readyz after success = %d, want 200", rec.Code)
	}
	a.scanOnce(ctx)
	assertPublished("after a failed scan")
	a.scanOnce(ctx)
	assertPublished("after a cancelled scan")

	want := map[string]float64{"cri": 1, "cgroup": 1, "podresources": 0, "sysfs": 0}
	if got := scanErrorValues(t, gatherFamilies(t, a)[scanErrorsName]); !reflect.DeepEqual(got, want) {
		t.Errorf("scan errors = %v, want %v", got, want)
	}
}
