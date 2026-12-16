package metricproxy

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"github.com/wrouesnel/reverse_exporter/pkg/config"
)

// staticBackend serves body as text-format metrics and records the query strings it sees.
func staticBackend(t *testing.T, body string) (*httptest.Server, *[]string) {
	t.Helper()
	var mtx sync.Mutex
	queries := []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mtx.Lock()
		queries = append(queries, r.URL.RawQuery)
		mtx.Unlock()
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &queries
}

func httpExporter(name, address string) *config.HTTPExporterConfig {
	return &config.HTTPExporterConfig{
		Exporter: config.Exporter{Name: name},
		Address:  address,
		Timeout:  model.Duration(5 * time.Second),
	}
}

func newEndpoint(t *testing.T, exporters *config.ExportersConfig) http.Handler {
	t.Helper()
	handler, err := NewMetricReverseProxy(t.Context(), &config.ReverseExporterConfig{Path: "/metrics", Exporters: exporters})
	if err != nil {
		t.Fatalf("NewMetricReverseProxy: %v", err)
	}
	return handler
}

// get scrapes the handler and returns the status and body.
func get(t *testing.T, handler http.Handler, target string, header http.Header) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	for k, v := range header {
		req.Header[k] = v
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// parseStrict parses text-format output with the same parser promtool uses, which
// rejects a metric family that appears twice.
func parseStrict(t *testing.T, body string) {
	t.Helper()
	parser := expfmt.NewTextParser(model.UTF8Validation)
	if _, err := parser.TextToMetricFamilies(strings.NewReader(body)); err != nil {
		t.Fatalf("output is not valid exposition format: %v\n%s", err, body)
	}
}

const commonMetrics = `# HELP process_cpu_seconds_total Total CPU time.
# TYPE process_cpu_seconds_total counter
process_cpu_seconds_total 1.5
# HELP go_goroutines Goroutines.
# TYPE go_goroutines gauge
go_goroutines 7
`

func TestEndpointMergesFamiliesByName(t *testing.T) {
	a, _ := staticBackend(t, commonMetrics)
	b, _ := staticBackend(t, commonMetrics)
	handler := newEndpoint(t, &config.ExportersConfig{HTTPExporters: []*config.HTTPExporterConfig{
		httpExporter("b", a.URL), httpExporter("a", b.URL),
	}})

	code, body := get(t, handler, "/metrics", nil)
	if code != http.StatusOK {
		t.Fatalf("status %d: %s", code, body)
	}
	parseStrict(t, body)

	want := `# HELP go_goroutines Goroutines.
# TYPE go_goroutines gauge
go_goroutines{exporter_name="a"} 7
go_goroutines{exporter_name="b"} 7
# HELP process_cpu_seconds_total Total CPU time.
# TYPE process_cpu_seconds_total counter
process_cpu_seconds_total{exporter_name="a"} 1.5
process_cpu_seconds_total{exporter_name="b"} 1.5
# HELP reverse_exporter_up Whether the last scrape of the exporter succeeded (1) or failed (0).
# TYPE reverse_exporter_up gauge
reverse_exporter_up{exporter_name="a"} 1
reverse_exporter_up{exporter_name="b"} 1
`
	if body != want {
		t.Fatalf("unexpected output:\n%s\nwant:\n%s", body, want)
	}
	// Output must be identical from scrape to scrape.
	for range 5 {
		if _, again := get(t, handler, "/metrics", nil); again != body {
			t.Fatalf("output changed between scrapes:\n%s", again)
		}
	}
}

func TestEndpointReportsFailedBackends(t *testing.T) {
	good, _ := staticBackend(t, commonMetrics)
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	broken, _ := staticBackend(t, "this is { not metrics\n")
	handler := newEndpoint(t, &config.ExportersConfig{HTTPExporters: []*config.HTTPExporterConfig{
		httpExporter("good", good.URL), httpExporter("down", down.URL), httpExporter("broken", broken.URL),
	}})

	code, body := get(t, handler, "/metrics", nil)
	if code != http.StatusOK {
		t.Fatalf("partial results should still be served, got %d: %s", code, body)
	}
	parseStrict(t, body)
	for _, line := range []string{
		`reverse_exporter_up{exporter_name="good"} 1`,
		`reverse_exporter_up{exporter_name="down"} 0`,
		`reverse_exporter_up{exporter_name="broken"} 0`,
		`go_goroutines{exporter_name="good"} 7`,
	} {
		if !strings.Contains(body, line+"\n") {
			t.Errorf("missing %q in:\n%s", line, body)
		}
	}
}

func TestEndpointRejectsDuplicateSeries(t *testing.T) {
	a, _ := staticBackend(t, commonMetrics)
	b, _ := staticBackend(t, commonMetrics)
	noRewrite := func(name, address string) *config.HTTPExporterConfig {
		e := httpExporter(name, address)
		e.NoRewrite = true
		return e
	}
	handler := newEndpoint(t, &config.ExportersConfig{HTTPExporters: []*config.HTTPExporterConfig{
		noRewrite("a", a.URL), noRewrite("b", b.URL),
	}})

	code, body := get(t, handler, "/metrics", nil)
	if code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for colliding no_rewrite exporters, got %d:\n%s", code, body)
	}
	if !strings.Contains(body, "go_goroutines{}") || !strings.Contains(body, "process_cpu_seconds_total{}") {
		t.Fatalf("error should name the duplicated series: %s", body)
	}
}

func TestEndpointNoRewriteWithDistinctLabels(t *testing.T) {
	a, _ := staticBackend(t, commonMetrics)
	b, _ := staticBackend(t, commonMetrics)
	e1, e2 := httpExporter("a", a.URL), httpExporter("b", b.URL)
	e1.NoRewrite, e2.NoRewrite = true, true
	e1.Labels = map[string]string{"site": "one"}
	e2.Labels = map[string]string{"site": "two"}
	handler := newEndpoint(t, &config.ExportersConfig{HTTPExporters: []*config.HTTPExporterConfig{e1, e2}})

	code, body := get(t, handler, "/metrics", nil)
	if code != http.StatusOK {
		t.Fatalf("status %d: %s", code, body)
	}
	parseStrict(t, body)
	if !strings.Contains(body, `go_goroutines{site="one"} 7`) || strings.Contains(body, `go_goroutines{exporter_name=`) {
		t.Fatalf("no_rewrite should add only the configured labels:\n%s", body)
	}
}

func TestEndpointLabels(t *testing.T) {
	srv, _ := staticBackend(t, "# TYPE m gauge\nm{env=\"upstream\",keep=\"yes\"} 1\n")
	exporter := httpExporter("a", srv.URL)
	exporter.Labels = map[string]string{"env": "overridden", "extra": "x"}
	handler := newEndpoint(t, &config.ExportersConfig{HTTPExporters: []*config.HTTPExporterConfig{exporter}})

	_, body := get(t, handler, "/metrics", nil)
	if !strings.Contains(body, `m{env="overridden",exporter_name="a",extra="x",keep="yes"} 1`) {
		t.Fatalf("labels were not appended and overridden:\n%s", body)
	}
}

func TestEndpointNestsUpstreamExporterName(t *testing.T) {
	// Metrics from a reverse_exporter behind this one keep their inner name, nested
	// under the outer one.
	srv, _ := staticBackend(t, "# TYPE m gauge\nm{exporter_name=\"inner\"} 1\nm 2\n")
	handler := newEndpoint(t, &config.ExportersConfig{HTTPExporters: []*config.HTTPExporterConfig{httpExporter("outer", srv.URL)}})
	_, body := get(t, handler, "/metrics", nil)
	if !strings.Contains(body, `m{exporter_name="outer/inner"} 1`) || !strings.Contains(body, `m{exporter_name="outer"} 2`) {
		t.Fatalf("exporter_name not nested:\n%s", body)
	}
}

// TestEndpointChained serves a reverse_exporter endpoint through another one.
func TestEndpointChained(t *testing.T) {
	a, _ := staticBackend(t, commonMetrics)
	b, _ := staticBackend(t, commonMetrics)
	inner := httptest.NewServer(newEndpoint(t, &config.ExportersConfig{HTTPExporters: []*config.HTTPExporterConfig{
		httpExporter("a", a.URL), httpExporter("b", b.URL),
	}}))
	t.Cleanup(inner.Close)
	outer := newEndpoint(t, &config.ExportersConfig{HTTPExporters: []*config.HTTPExporterConfig{httpExporter("inner", inner.URL)}})

	code, body := get(t, outer, "/metrics", nil)
	if code != http.StatusOK {
		t.Fatalf("status %d: %s", code, body)
	}
	parseStrict(t, body)
	for _, line := range []string{
		`go_goroutines{exporter_name="inner/a"} 7`,
		`go_goroutines{exporter_name="inner/b"} 7`,
		`reverse_exporter_up{exporter_name="inner"} 1`,
		`reverse_exporter_up{exporter_name="inner/a"} 1`,
		`reverse_exporter_up{exporter_name="inner/b"} 1`,
	} {
		if !strings.Contains(body, line+"\n") {
			t.Errorf("missing %q in:\n%s", line, body)
		}
	}
}

// A backend repeating a series is reported down; the others are still served.
func TestEndpointBackendWithDuplicateSeries(t *testing.T) {
	good, _ := staticBackend(t, commonMetrics)
	broken, _ := staticBackend(t, "# TYPE foo gauge\nfoo{a=\"1\"} 1\nfoo{a=\"1\"} 2\n")
	handler := newEndpoint(t, &config.ExportersConfig{HTTPExporters: []*config.HTTPExporterConfig{
		httpExporter("good", good.URL), httpExporter("broken", broken.URL),
	}})
	code, body := get(t, handler, "/metrics", nil)
	if code != http.StatusOK {
		t.Fatalf("status %d: %s", code, body)
	}
	parseStrict(t, body)
	if !strings.Contains(body, `reverse_exporter_up{exporter_name="broken"} 0`) || strings.Contains(body, "foo{") ||
		!strings.Contains(body, `go_goroutines{exporter_name="good"} 7`) {
		t.Fatalf("unexpected output:\n%s", body)
	}
}

func TestEndpointConfigErrors(t *testing.T) {
	srv, _ := staticBackend(t, commonMetrics)
	nameLabel := httpExporter("a", srv.URL)
	nameLabel.Labels = map[string]string{"exporter_name": "sneaky"}

	cases := map[string]struct {
		exporters *config.ExportersConfig
		want      error
	}{
		"name used twice across types": {&config.ExportersConfig{
			HTTPExporters: []*config.HTTPExporterConfig{httpExporter("same", srv.URL)},
			FileExporters: []*config.FileExporterConfig{{Exporter: config.Exporter{Name: "same"}, Path: "/dev/null"}},
		}, ErrExporterNameUsedTwice},
		"exporter_name in labels": {&config.ExportersConfig{
			HTTPExporters: []*config.HTTPExporterConfig{nameLabel},
		}, ErrNameFieldOverrideAttempted},
		"exec_cached without interval": {&config.ExportersConfig{
			ExecCachedExporters: []*config.ExecCachingExporterConfig{{Exporter: config.Exporter{Name: "c"}, Command: "/bin/true"}},
		}, ErrInvalidExecInterval},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := NewMetricReverseProxy(t.Context(), &config.ReverseExporterConfig{Path: "/metrics", Exporters: tc.exporters})
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestEndpointForwardURLParams(t *testing.T) {
	srv, queries := staticBackend(t, commonMetrics)
	forwarding := httpExporter("fwd", srv.URL+"/probe?module=http_2xx&target=default")
	forwarding.ForwardURLParams = true
	plain := httpExporter("plain", srv.URL+"/probe?module=http_2xx&target=default")
	handler := newEndpoint(t, &config.ExportersConfig{HTTPExporters: []*config.HTTPExporterConfig{forwarding}})
	plainHandler := newEndpoint(t, &config.ExportersConfig{HTTPExporters: []*config.HTTPExporterConfig{plain}})

	get(t, handler, "/metrics?target=example.com", nil)
	get(t, handler, "/metrics", nil)
	get(t, plainHandler, "/metrics?target=example.com", nil)

	want := []string{
		"module=http_2xx&target=example.com", // request parameter overrides, the address's own is kept
		"module=http_2xx&target=default",     // nothing to forward: address used as configured
		"module=http_2xx&target=default",     // forwarding off: request parameters ignored
	}
	if strings.Join(*queries, " ") != strings.Join(want, " ") {
		t.Fatalf("backend saw queries %q, want %q", *queries, want)
	}
}

func TestEndpointHTTPTimeout(t *testing.T) {
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); slow.Close() })
	exporter := httpExporter("slow", slow.URL)
	exporter.Timeout = model.Duration(200 * time.Millisecond)
	handler := newEndpoint(t, &config.ExportersConfig{HTTPExporters: []*config.HTTPExporterConfig{exporter}})

	start := time.Now()
	_, body := get(t, handler, "/metrics", nil)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("timeout not applied: scrape took %s", elapsed)
	}
	if !strings.Contains(body, `reverse_exporter_up{exporter_name="slow"} 0`) {
		t.Fatalf("timed-out exporter should be reported down:\n%s", body)
	}
}

func TestEndpointNegotiatesFormat(t *testing.T) {
	srv, _ := staticBackend(t, commonMetrics)
	handler := newEndpoint(t, &config.ExportersConfig{HTTPExporters: []*config.HTTPExporterConfig{httpExporter("a", srv.URL)}})

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Accept", acceptHeader)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected gzip, got headers %v", rec.Header())
	}
	format := expfmt.ResponseFormat(rec.Header())
	if format.FormatType() != expfmt.TypeProtoDelim {
		t.Fatalf("expected delimited protobuf, got %q", rec.Header().Get("Content-Type"))
	}
}

func TestEndpointBasicAuth(t *testing.T) {
	srv, _ := staticBackend(t, commonMetrics)
	handler, err := NewMetricReverseProxy(t.Context(), &config.ReverseExporterConfig{
		Path:      "/metrics",
		Auth:      &config.AuthConfig{BasicAuthCredentials: []config.BasicAuthConfig{{Username: "u", Password: "p"}}},
		Exporters: &config.ExportersConfig{HTTPExporters: []*config.HTTPExporterConfig{httpExporter("a", srv.URL)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := get(t, handler, "/metrics", nil); code != http.StatusUnauthorized {
		t.Fatalf("no credentials: got %d", code)
	}
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.SetBasicAuth("u", "p")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid credentials: got %d", rec.Code)
	}
}

func writeScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "script.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestEndpointConcurrentExecScrapes runs coalesced exec scrapes in parallel: each must get
// its own copy of the results, which the race detector checks.
func TestEndpointConcurrentExecScrapes(t *testing.T) {
	script := writeScript(t, "sleep 0.2\necho '# TYPE m gauge'\necho 'm{a=\"b\"} 1'\n")
	cachedScript := writeScript(t, "echo '# TYPE c gauge'\necho 'c 1'\n")
	handler := newEndpoint(t, &config.ExportersConfig{
		ExecExporters: []*config.ExecExporterConfig{{Exporter: config.Exporter{Name: "exec"}, Command: script}},
		ExecCachedExporters: []*config.ExecCachingExporterConfig{{
			Exporter: config.Exporter{Name: "cached"}, Command: cachedScript, ExecInterval: model.Duration(time.Second),
		}},
	})

	var wg sync.WaitGroup
	bodies := make([]string, 8)
	for i := range bodies {
		wg.Go(func() { _, bodies[i] = get(t, handler, "/metrics", nil) })
	}
	wg.Wait()
	for _, body := range bodies {
		parseStrict(t, body)
		if !strings.Contains(body, `m{a="b",exporter_name="exec"} 1`) || !strings.Contains(body, `c{exporter_name="cached"} 1`) {
			t.Fatalf("unexpected output:\n%s", body)
		}
	}
}

func TestEndpointWithoutExporters(t *testing.T) {
	handler, err := NewMetricReverseProxy(t.Context(), &config.ReverseExporterConfig{Path: "/metrics"})
	if err != nil {
		t.Fatal(err)
	}
	if code, body := get(t, handler, "/metrics", nil); code != http.StatusOK || body != "" {
		t.Fatalf("got %d %q", code, body)
	}
}

// A backend slower than Prometheus's scrape timeout is reported down in time for
// the rest of the scrape to be served.
func TestEndpointHonoursScrapeTimeout(t *testing.T) {
	good, _ := staticBackend(t, commonMetrics)
	handler := newEndpoint(t, &config.ExportersConfig{
		HTTPExporters: []*config.HTTPExporterConfig{httpExporter("good", good.URL)},
		ExecExporters: []*config.ExecExporterConfig{{Exporter: config.Exporter{Name: "slow"}, Command: writeScript(t, "sleep 10\n")}},
	})
	start := time.Now()
	code, body := get(t, handler, "/metrics", http.Header{"X-Prometheus-Scrape-Timeout-Seconds": {"1"}})
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("scrape took %s despite a 1s scrape timeout", elapsed)
	}
	if code != http.StatusOK || !strings.Contains(body, `reverse_exporter_up{exporter_name="slow"} 0`) ||
		!strings.Contains(body, `go_goroutines{exporter_name="good"} 7`) {
		t.Fatalf("got %d:\n%s", code, body)
	}
}
