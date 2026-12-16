package metricproxy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/wrouesnel/reverse_exporter/pkg/config"
	"google.golang.org/protobuf/proto"
)

// cancellingReader cancels its context and then fails, as a read racing a cancel does.
type cancellingReader struct{ cancel context.CancelFunc }

func (r *cancellingReader) Read([]byte) (int, error) {
	r.cancel()
	return 0, errors.New("read failed")
}

func (r *cancellingReader) Close() error { return nil }

func TestCancelReadCloserReportsCancelOverReadError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	_, err := newCancelReadCloser(ctx, &cancellingReader{cancel: cancel}).Read(make([]byte, 1))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

func TestLimitedReaderStaysFailed(t *testing.T) {
	reader := limitReader(strings.NewReader("0123456789"), 4)
	buf := make([]byte, 64)
	if _, err := reader.Read(buf); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("first read: %v", err)
	}
	if n, err := reader.Read(buf); n != 0 || !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("read after the limit gave %d, %v", n, err)
	}
}

func TestScriptUnderLimit(t *testing.T) {
	ep := newExecProxy(t.Context(), &config.ExecExporterConfig{
		Exporter: config.Exporter{Name: "e", MaxResponseBytes: 1024},
		Command:  writeScript(t, "echo '# TYPE m gauge'\necho 'm 1'\n"),
	})
	mfs, err := ep.Scrape(t.Context(), nil)
	if err != nil || len(mfs) != 1 || mfs[0].GetName() != "m" {
		t.Fatalf("got %v, %v", mfs, err)
	}
}

func TestNetProxyErrors(t *testing.T) {
	status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "broken", http.StatusInternalServerError)
	}))
	t.Cleanup(status.Close)

	if _, err := (&netProxy{address: status.URL}).Scrape(t.Context(), nil); !errors.Is(err, ErrNetProxyScrapeError) ||
		!strings.Contains(err.Error(), "500") {
		t.Errorf("non-200 status: got %v", err)
	}
	if _, err := (&netProxy{address: "http://[::1"}).Scrape(t.Context(), nil); err == nil {
		t.Error("invalid address accepted")
	}
}

func TestNetProxyWithoutTimeout(t *testing.T) {
	// timeout: 0s means no deadline of its own: the scrape's context still applies.
	srv, _ := staticBackend(t, commonMetrics)
	mfs, err := (&netProxy{address: srv.URL, deadline: 0}).Scrape(t.Context(), nil)
	if err != nil || len(mfs) != 2 {
		t.Fatalf("got %v, %v", mfs, err)
	}
}

// failingWriter is a client which went away.
type failingWriter struct{ header http.Header }

func (f *failingWriter) Header() http.Header       { return f.header }
func (f *failingWriter) Write([]byte) (int, error) { return 0, errors.New("client went away") }
func (f *failingWriter) WriteHeader(int)           {}

func TestSerializeErrors(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)

	// A family the encoder refuses: it has no name.
	rec := httptest.NewRecorder()
	handleSerializeMetrics(rec, req, []*dto.MetricFamily{{Type: dto.MetricType_GAUGE.Enum()}})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("unencodable family: got %d", rec.Code)
	}

	// Writing to a client which went away is only logged.
	handleSerializeMetrics(&failingWriter{header: http.Header{}}, req, []*dto.MetricFamily{{
		Name:   proto.String("m"),
		Type:   dto.MetricType_GAUGE.Enum(),
		Metric: []*dto.Metric{{Gauge: &dto.Gauge{Value: proto.Float64(1)}}},
	}})
}

// TestExecWaitsForAbandonedRun starts a scrape while an abandoned run is still
// dying: it must wait for that run to end rather than run the script twice.
func TestExecWaitsForAbandonedRun(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("needs setsid")
	}
	dir := t.TempDir()
	pidFile, runs := filepath.Join(dir, "escaped.pid"), filepath.Join(dir, "runs")
	// The first run leaves a process outside its process group holding its output,
	// so after the kill it takes scriptWaitDelay to finish dying.
	script := writeScript(t, "echo run >> "+runs+"\n"+
		"if [ ! -e "+pidFile+" ]; then setsid sh -c 'echo $$ > "+pidFile+"; exec sleep 30' & sleep 30; fi\n"+
		"echo 'm 1'\n")
	t.Cleanup(func() {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	ep := newExecProxy(t.Context(), &config.ExecExporterConfig{Command: script})

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, err := ep.Scrape(ctx, nil); !errors.Is(err, ErrScrapeTimeoutBeforeExecFinished) {
		t.Fatalf("first scrape: %v", err)
	}
	ep.mtx.Lock()
	abandoned := ep.current != nil && ep.current.abandoned
	ep.mtx.Unlock()
	if !abandoned {
		t.Fatal("the first run should still be dying")
	}

	start := time.Now()
	if _, err := ep.Scrape(t.Context(), nil); err != nil {
		t.Fatalf("second scrape: %v", err)
	}
	if time.Since(start) < scriptWaitDelay/2 {
		t.Fatal("second run didn't wait for the abandoned one")
	}
	raw, _ := os.ReadFile(runs)
	if n := strings.Count(string(raw), "run"); n != 2 {
		t.Fatalf("script ran %d times", n)
	}
}
