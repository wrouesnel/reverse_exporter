package metricproxy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/wrouesnel/reverse_exporter/pkg/config"
)

func cachedProxy(t *testing.T, script string, interval time.Duration) *execCachingProxy {
	t.Helper()
	return newExecCachingProxy(t.Context(), &config.ExecCachingExporterConfig{
		Exporter:     config.Exporter{Name: "cached"},
		Command:      writeScript(t, script),
		ExecInterval: model.Duration(interval),
	})
}

func TestExecCachedReportsFailures(t *testing.T) {
	cases := map[string]string{
		"exit status": "echo 'm 1'\nexit 3\n",
		"bad output":  "echo 'this is { not metrics'\n",
		"timed out":   "sleep 5\necho 'm 1'\n",
	}
	for name, script := range cases {
		t.Run(name, func(t *testing.T) {
			proxy := cachedProxy(t, script, 300*time.Millisecond)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			mfs, err := proxy.Scrape(ctx, nil)
			if err == nil || errors.Is(err, ErrScrapeTimeoutBeforeExecFinished) {
				t.Fatalf("expected the script's failure, got %v (%v)", err, mfs)
			}
			if name == "timed out" && !errors.Is(err, ErrExecTimedOut) {
				t.Fatalf("expected ErrExecTimedOut, got %v", err)
			}
		})
	}
}

func TestExecCachedScrapeTimesOutBeforeFirstRun(t *testing.T) {
	proxy := cachedProxy(t, "sleep 2\necho 'm 1'\n", 5*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := proxy.Scrape(ctx, nil); !errors.Is(err, ErrScrapeTimeoutBeforeExecFinished) {
		t.Fatalf("got %v", err)
	}
}

func TestExecCachedRecoversAfterFailure(t *testing.T) {
	flag := filepath.Join(t.TempDir(), "fail")
	if err := os.WriteFile(flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	proxy := cachedProxy(t, "if [ -e "+flag+" ]; then exit 1; fi\necho 'm 1'\n", 200*time.Millisecond)
	if _, err := proxy.Scrape(context.Background(), nil); err == nil {
		t.Fatal("first run should fail")
	}
	os.Remove(flag)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if mfs, err := proxy.Scrape(context.Background(), nil); err == nil && len(mfs) == 1 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("proxy never served the successful run")
}

// TestExecCachedReapsChildren checks finished scripts are waited for, not left as zombies.
func TestExecCachedReapsChildren(t *testing.T) {
	if _, err := os.Stat("/proc/self/task"); err != nil {
		t.Skip("needs /proc")
	}
	cachedProxy(t, "echo 'm 1'\n", 50*time.Millisecond)
	time.Sleep(600 * time.Millisecond)

	zombies := 0
	self := strconv.Itoa(os.Getpid())
	entries, _ := os.ReadDir("/proc")
	for _, entry := range entries {
		stat, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "stat"))
		if err != nil {
			continue
		}
		// Fields after the command name: state, ppid, ...
		fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
		if len(fields) > 1 && fields[0] == "Z" && fields[1] == self {
			zombies++
		}
	}
	if zombies > 0 {
		t.Fatalf("%d zombie children of the test process", zombies)
	}
}
