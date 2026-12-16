package metricproxy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/wrouesnel/reverse_exporter/pkg/config"
)

func execProxyFor(t *testing.T, script string) *execProxy {
	t.Helper()
	return newExecProxy(t.Context(), &config.ExecExporterConfig{
		Exporter: config.Exporter{Name: "exec"},
		Command:  writeScript(t, script),
	})
}

// A scrape joining just after every earlier scrape gave up must get a fresh run,
// not the cancelled run's failure.
func TestExecLateJoinerGetsFreshRun(t *testing.T) {
	ep := execProxyFor(t, "sleep 1\necho 'x 1'\n")
	ctxA, cancelA := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancelA()
	if _, err := ep.Scrape(ctxA, nil); !errors.Is(err, ErrScrapeTimeoutBeforeExecFinished) {
		t.Fatalf("A: got %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	ctxB, cancelB := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancelB()
	if _, err := ep.Scrape(ctxB, nil); err != nil {
		t.Fatalf("late joiner got another run's failure: %v", err)
	}
}

// Scrapes without deadlines must never fail.
func TestExecConcurrentScrapesNeverKilled(t *testing.T) {
	ep := execProxyFor(t, "echo 'x 1'\n")
	var wg sync.WaitGroup
	var failed atomic.Int64
	for range 4 {
		wg.Go(func() {
			for range 300 {
				if _, err := ep.Scrape(t.Context(), nil); err != nil {
					failed.Add(1)
				}
			}
		})
	}
	wg.Wait()
	if failed.Load() > 0 {
		t.Fatalf("%d of 1200 scrapes without deadlines failed", failed.Load())
	}
}

// Staggered scrapes joining and leaving runs must never deadlock.
func TestExecStaggeredScrapesDontDeadlock(t *testing.T) {
	ep := execProxyFor(t, "sleep 0.02\necho 'x 1'\n")
	var wg sync.WaitGroup
	var finished atomic.Int64
	for i := range 1000 {
		wg.Go(func() {
			time.Sleep(time.Duration(i) * time.Millisecond)
			ctx := t.Context()
			if i%3 == 0 {
				// Some scrapes give up part-way through a run.
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 10*time.Millisecond)
				defer cancel()
			}
			_, _ = ep.Scrape(ctx, nil)
			finished.Add(1)
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatalf("deadlocked after %d of 1000 scrapes", finished.Load())
	}
}

// Concurrent scrapes share one run of the script.
func TestExecCoalescesConcurrentScrapes(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "runs")
	ep := execProxyFor(t, "echo run >> "+counter+"\nsleep 0.3\necho 'x 1'\n")
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			if _, err := ep.Scrape(t.Context(), nil); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	runs, _ := os.ReadFile(counter)
	if n := strings.Count(string(runs), "run"); n != 1 {
		t.Fatalf("10 concurrent scrapes ran the script %d times", n)
	}
}

// pidAlive reports whether a process exists (and isn't a zombie we'd still reap).
func pidAlive(t *testing.T, pidFile string) bool {
	t.Helper()
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("pid file: %v", err)
	}
	stat, err := os.ReadFile("/proc/" + strings.TrimSpace(string(raw)) + "/stat")
	if err != nil {
		return false
	}
	fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
	return len(fields) > 0 && fields[0] != "Z"
}

// A script which leaves a background child holding its stdout must not wedge the
// proxy, and the child must not outlive the run.
func TestExecBackgroundChildDoesntWedge(t *testing.T) {
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("needs /proc")
	}
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	ep := execProxyFor(t, "sleep 1000 &\necho $! > "+pidFile+"\necho 'x 1'\n")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	start := time.Now()
	_, err := ep.Scrape(ctx, nil)
	if errors.Is(err, ErrScrapeTimeoutBeforeExecFinished) {
		t.Fatal("scrape wedged on the background child")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("scrape took %s", time.Since(start))
	}
	waitDead(t, pidFile)
	// A later scrape must still work promptly.
	ctx2, cancel2 := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel2()
	if _, err := ep.Scrape(ctx2, nil); errors.Is(err, ErrScrapeTimeoutBeforeExecFinished) {
		t.Fatal("proxy stayed wedged")
	}
}

// Abandoned runs and shutdown kill the script's whole process group.
func TestExecKillsProcessGroup(t *testing.T) {
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("needs /proc")
	}
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	script := "sleep 1000 &\necho $! > " + pidFile + "\nwait\n"

	t.Run("abandoned", func(t *testing.T) {
		ep := execProxyFor(t, script)
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		_, _ = ep.Scrape(ctx, nil)
		waitDead(t, pidFile)
	})

	t.Run("shutdown", func(t *testing.T) {
		os.Remove(pidFile)
		lifetime, stop := context.WithCancel(t.Context())
		ep := newExecProxy(lifetime, &config.ExecExporterConfig{Command: writeScript(t, script)})
		result := make(chan error, 1)
		go func() {
			_, err := ep.Scrape(t.Context(), nil)
			result <- err
		}()
		for i := 0; i < 50 && !fileExists(pidFile); i++ {
			time.Sleep(20 * time.Millisecond)
		}
		stop()
		select {
		case err := <-result:
			if err == nil {
				t.Fatal("a run killed by shutdown should fail")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("scrape didn't return after shutdown")
		}
		waitDead(t, pidFile)
	})
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func waitDead(t *testing.T, pidFile string) {
	t.Helper()
	for range 100 {
		if !pidAlive(t, pidFile) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	raw, _ := os.ReadFile(pidFile)
	pid := 0
	for _, c := range strings.TrimSpace(string(raw)) {
		pid = pid*10 + int(c-'0')
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatal("the script's child outlived the run")
}

// Stopping an exec_cached proxy kills a script in progress.
func TestExecCachedStopsOnShutdown(t *testing.T) {
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("needs /proc")
	}
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	lifetime, stop := context.WithCancel(t.Context())
	newExecCachingProxy(lifetime, &config.ExecCachingExporterConfig{
		Command:      writeScript(t, "sleep 1000 &\necho $! > "+pidFile+"\nwait\n"),
		ExecInterval: 30 * 1e9,
	})
	for i := 0; i < 100 && !fileExists(pidFile); i++ {
		time.Sleep(20 * time.Millisecond)
	}
	stop()
	waitDead(t, pidFile)
}
