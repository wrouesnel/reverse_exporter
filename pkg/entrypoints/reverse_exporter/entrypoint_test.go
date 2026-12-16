package reverse_exporter_test //nolint:revive,staticcheck // named for the binary, per golang-template

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wrouesnel/ctxstdio"
	"github.com/wrouesnel/reverse_exporter/pkg/config"
	"github.com/wrouesnel/reverse_exporter/pkg/entrypoints/reverse_exporter"
	"github.com/wrouesnel/reverse_exporter/pkg/metricproxy"
	"github.com/wrouesnel/reverse_exporter/version"
)

// runEntrypoint invokes the entrypoint as though from the command line and captures its output.
func runEntrypoint(ctx context.Context, t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	stdOut, stdErr := new(bytes.Buffer), new(bytes.Buffer)
	exitCode := reverse_exporter.Entrypoint(ctxstdio.Set(ctx, stdOut, stdErr, os.Stdin), args)
	return exitCode, stdOut.String(), stdErr.String()
}

// writeFile writes content to name in dir and returns its path.
func writeFile(t *testing.T, dir string, name string, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// freeAddr returns a loopback address with a port that was free a moment ago.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

func TestVersion(t *testing.T) {
	t.Parallel()
	exitCode, stdOut, _ := runEntrypoint(context.Background(), t, "--version")
	if exitCode != 0 {
		t.Fatalf("exit code: got %d, want 0", exitCode)
	}
	if !strings.Contains(stdOut, version.Version) {
		t.Errorf("stdout %q does not contain version %q", stdOut, version.Version)
	}
}

func TestInvalidFlagFails(t *testing.T) {
	t.Parallel()
	exitCode, _, stdErr := runEntrypoint(context.Background(), t, "--no-such-flag")
	if exitCode == 0 {
		t.Fatal("exit code: got 0, want non-zero")
	}
	if !strings.Contains(stdErr, "no-such-flag") {
		t.Errorf("stderr %q does not mention the bad flag", stdErr)
	}
}

func TestMissingConfigFileFails(t *testing.T) {
	t.Parallel()
	configPath := filepath.Join(t.TempDir(), "missing.yml")
	if exitCode, _, _ := runEntrypoint(context.Background(), t, "--config-file", configPath); exitCode != 1 {
		t.Fatalf("exit code: got %d, want 1", exitCode)
	}
}

// TestServesFileExporter runs the exporter with a file exporter, scrapes it, and
// checks that it shuts down cleanly when its context is cancelled.
func TestServesFileExporter(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	metricsPath := writeFile(t, dir, "metrics.prom",
		"# HELP test_metric A test metric.\n# TYPE test_metric gauge\ntest_metric 42\n")
	addr := freeAddr(t)
	configPath := writeFile(t, dir, "config.yml", fmt.Sprintf(`
web:
  listen:
    - tcp://%s
reverse_exporters:
- path: /metrics
  exporters:
    file:
    - name: test_file
      path: %s
`, addr, metricsPath))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() {
		exitCode, _, _ := runEntrypoint(ctx, t, "--config-file", configPath)
		done <- exitCode
	}()

	url := fmt.Sprintf("http://%s/metrics", addr)
	var body string
	deadline := time.Now().Add(10 * time.Second)
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status: got %d, want 200", resp.StatusCode)
			}
			body = string(b)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("exporter never answered at %s: %v", url, err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	want := `test_metric{exporter_name="test_file"} 42`
	if !strings.Contains(body, want) {
		t.Errorf("scrape %q does not contain %q", body, want)
	}

	cancel()
	select {
	case exitCode := <-done:
		if exitCode != 0 {
			t.Fatalf("exit code: got %d, want 0", exitCode)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("exporter did not shut down after its context was cancelled")
	}
}

// TestListenerFailureExitsNonZero checks that a listener which can't be opened
// (here, a port already in use) makes the exporter exit 1 rather than 0.
func TestListenerFailureExitsNonZero(t *testing.T) {
	t.Parallel()
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()

	configPath := writeFile(t, t.TempDir(), "config.yml", fmt.Sprintf(`
web:
  listen:
    - tcp://%s
reverse_exporters: []
`, busy.Addr().String()))

	done := make(chan int, 1)
	go func() {
		exitCode, _, _ := runEntrypoint(context.Background(), t, "--config-file", configPath)
		done <- exitCode
	}()
	select {
	case exitCode := <-done:
		if exitCode != 1 {
			t.Fatalf("exit code: got %d, want 1", exitCode)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("exporter kept running although its listener could not be opened")
	}
}

// startExporter runs the exporter with the given config (formatted with its listen
// address) until the test ends, and returns its base URL once it answers.
func startExporter(t *testing.T, configTemplate string, readyPath string) string {
	t.Helper()
	addr := freeAddr(t)
	configPath := writeFile(t, t.TempDir(), "config.yml", fmt.Sprintf(configTemplate, addr))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		exitCode, _, _ := runEntrypoint(ctx, t, "--config-file", configPath)
		done <- exitCode
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("exporter did not shut down")
		}
	})

	base := "http://" + addr
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := http.Get(base + readyPath)
		if err == nil {
			_ = resp.Body.Close()
			return base
		}
		if time.Now().After(deadline) {
			t.Fatalf("exporter never answered: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestReadHeaderTimeout(t *testing.T) {
	t.Parallel()
	base := startExporter(t, `
web:
  read_header_timeout: 300ms
  listen:
    - tcp://%s
reverse_exporters: []
`, "/")

	conn, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Send an incomplete request and never finish the headers.
	if _, err := conn.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n")); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	start := time.Now()
	_, err = io.ReadAll(conn)
	if elapsed := time.Since(start); err != nil || elapsed > 3*time.Second {
		t.Fatalf("connection with unfinished headers was not closed by the server (after %s, err %v)", elapsed, err)
	}
}

func TestContextPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	metricsPath := writeFile(t, dir, "metrics.prom", "# TYPE m gauge\nm 1\n")
	base := startExporter(t, `
web:
  context_path: /prefix
  listen:
    - tcp://%s
reverse_exporters:
- path: /metrics
  exporters:
    file:
    - name: f
      path: `+metricsPath+`
`, "/")

	for path, want := range map[string]int{"/prefix/metrics": http.StatusOK, "/metrics": http.StatusNotFound} {
		resp, err := http.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%s: got %d, want %d", path, resp.StatusCode, want)
		}
	}
}

// TestShippedConfigsStart checks every example config in the repository loads and
// builds its endpoints.
func TestShippedConfigsStart(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"reverse_exporter.yml", "reverse_exporter.complete.yml", "reverse_exporter.test.yml"} {
		t.Run(name, func(t *testing.T) {
			cfg, err := config.LoadFromFile(filepath.Join("..", "..", "..", name))
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			for _, re := range cfg.ReverseExporters {
				if _, err := metricproxy.NewMetricReverseProxy(t.Context(), re); err != nil {
					t.Errorf("endpoint %s: %v", re.Path, err)
				}
			}
		})
	}
}

func TestConflictingPathsFailCleanly(t *testing.T) {
	t.Parallel()
	for name, paths := range map[string][2]string{
		"trailing slash":    {"/metrics", "/metrics/"},
		"nested under path": {"/a", "/a/"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			configPath := writeFile(t, t.TempDir(), "config.yml", fmt.Sprintf(`
web:
  listen:
    - tcp://%s
reverse_exporters:
- path: %s
- path: %s
`, freeAddr(t), paths[0], paths[1]))
			exitCode, _, _ := runEntrypoint(t.Context(), t, "--config-file", configPath)
			if exitCode != 1 {
				t.Fatalf("exit code %d, want 1", exitCode)
			}
		})
	}
}
