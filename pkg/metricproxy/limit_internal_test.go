package metricproxy

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/wrouesnel/reverse_exporter/pkg/config"
)

func TestMaxResponseBytes(t *testing.T) {
	small := "# TYPE m gauge\nm 1\n" // 18 bytes
	big := "# TYPE m gauge\nm 1\n" + strings.Repeat("# padding comment\n", 100)
	smallSrv, _ := staticBackend(t, small)
	bigSrv, _ := staticBackend(t, big)
	dir := t.TempDir()
	bigFile := filepath.Join(dir, "big.prom")
	if err := os.WriteFile(bigFile, []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}
	limited := func(e config.Exporter) config.Exporter {
		e.MaxResponseBytes = int64(len(small))
		return e
	}
	httpSmall, httpBig := httpExporter("http_small", smallSrv.URL), httpExporter("http_big", bigSrv.URL)
	httpSmall.Exporter, httpBig.Exporter = limited(httpSmall.Exporter), limited(httpBig.Exporter)

	handler := newEndpoint(t, &config.ExportersConfig{
		HTTPExporters: []*config.HTTPExporterConfig{httpSmall, httpBig},
		FileExporters: []*config.FileExporterConfig{{Exporter: limited(config.Exporter{Name: "file_big"}), Path: bigFile}},
		ExecExporters: []*config.ExecExporterConfig{{
			// A script which would write forever must be stopped, not just ignored.
			Exporter: limited(config.Exporter{Name: "exec_endless"}), Command: writeScript(t, "yes '# endless'\n"),
		}},
		ExecCachedExporters: []*config.ExecCachingExporterConfig{{
			Exporter: limited(config.Exporter{Name: "cached_big"}), Command: writeScript(t, "printf '"+strings.ReplaceAll(big, "\n", `\n`)+"'\n"),
			ExecInterval: model.Duration(time.Second),
		}},
	})

	start := time.Now()
	code, body := get(t, handler, "/metrics", http.Header{})
	if time.Since(start) > 5*time.Second {
		t.Fatalf("scrape took %s", time.Since(start))
	}
	if code != http.StatusOK {
		t.Fatalf("status %d: %s", code, body)
	}
	for _, line := range []string{
		`m{exporter_name="http_small"} 1`,
		`reverse_exporter_up{exporter_name="http_small"} 1`,
		`reverse_exporter_up{exporter_name="http_big"} 0`,
		`reverse_exporter_up{exporter_name="file_big"} 0`,
		`reverse_exporter_up{exporter_name="exec_endless"} 0`,
		`reverse_exporter_up{exporter_name="cached_big"} 0`,
	} {
		if !strings.Contains(body, line+"\n") {
			t.Errorf("missing %q in:\n%s", line, body)
		}
	}
}

func TestLimitedReaderExactLimit(t *testing.T) {
	data := "0123456789"
	buf := make([]byte, 64)
	reader := limitReader(strings.NewReader(data), int64(len(data)))
	n, _ := reader.Read(buf)
	if string(buf[:n]) != data {
		t.Fatalf("read %q", buf[:n])
	}
	if _, err := reader.Read(buf); errors.Is(err, ErrResponseTooLarge) {
		t.Fatal("exactly the limit should be allowed")
	}
	over := limitReader(strings.NewReader(data+"x"), int64(len(data)))
	var err error
	for err == nil {
		_, err = over.Read(buf)
	}
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("got %v", err)
	}
}
