package metricproxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"sync"
	"time"

	"github.com/wrouesnel/reverse_exporter/pkg/config"
	"go.uber.org/zap"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"google.golang.org/protobuf/proto"
)

var (
	_ MetricProxy = &execProxy{}
	_ MetricProxy = &execCachingProxy{}
)

var (
	// ErrScrapeTimeoutBeforeExecFinished returned when a context times out before the exec exporter receives metrics.
	ErrScrapeTimeoutBeforeExecFinished = errors.New("scrape timed out before exec finished")
	// ErrExecTimedOut is returned when a cached metric script runs longer than its exec_interval.
	ErrExecTimedOut = errors.New("metric script timed out")
	// ErrExecCancelled is returned when a script run was stopped because nothing waited for it any more.
	ErrExecCancelled = errors.New("metric script run cancelled")
)

// scriptWaitDelay bounds how long a finished (or killed) script's output pipe is
// waited on, in case something the script started still holds it.
const scriptWaitDelay = time.Second

// runScript runs a metric script to completion and decodes its output. The script
// runs in its own process group, which is killed when the script exits or ctx
// ends, so children the script started can't keep it, or its output, alive.
func runScript(ctx context.Context, command string, args []string, maxBytes int64) ([]*dto.MetricFamily, error) {
	// Output over maxBytes stops the script, through the same path as cancellation.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	cmd := exec.CommandContext(ctx, command, args...) //nolint:gosec
	setProcessGroup(cmd)
	cmd.WaitDelay = scriptWaitDelay
	var output bytes.Buffer
	cmd.Stdout = limitWriter(&output, maxBytes, cancel)

	err := cmd.Run()
	// A run ends with the script: anything it left running in the background
	// would otherwise pile up, one more per scrape.
	killProcessGroup(cmd)
	if ctx.Err() != nil {
		return nil, fmt.Errorf("metric script stopped: %w", context.Cause(ctx))
	}
	if err != nil {
		return nil, fmt.Errorf("metric script failed: %w", err)
	}
	mfs, err := decodeMetrics(&output, expfmt.NewFormat(expfmt.TypeTextPlain))
	if err != nil {
		return nil, fmt.Errorf("metric decoding from script output failed: %w", err)
	}
	return mfs, nil
}

// execRun is one execution of an exec proxy's script, shared by every scrape which
// joins it while it runs.
type execRun struct {
	done    chan struct{}
	mfs     []*dto.MetricFamily
	err     error
	waiters int
	cancel  context.CancelCauseFunc
	// abandoned is set when every waiter left before the run finished: it has been
	// cancelled and new scrapes must start a fresh run instead of joining it.
	abandoned bool
}

// execProxy runs its script when scraped. Scrapes which arrive while the script is
// running share that run's result, and only one instance of the script ever runs
// at a time. A run nobody waits for any more is killed.
type execProxy struct {
	commandPath string
	arguments   []string
	maxBytes    int64
	ctx         context.Context //nolint:containedctx // lifetime of the proxy

	mtx     sync.Mutex
	current *execRun // the run new scrapes join; nil when none

	log *zap.Logger
}

// newExecProxy initializes a new execProxy. Runs stop when ctx ends.
func newExecProxy(ctx context.Context, config *config.ExecExporterConfig) *execProxy {
	return &execProxy{
		commandPath: config.Command,
		arguments:   config.Args,
		maxBytes:    config.MaxResponseBytes,
		ctx:         ctx,
		log:         zap.L().With(zap.String("exporter_name", config.Name)),
	}
}

// join returns the run a new scrape should wait on, starting one if needed.
// Must be called with ep.mtx held.
func (ep *execProxy) join() *execRun {
	if ep.current != nil && !ep.current.abandoned {
		ep.current.waiters++
		return ep.current
	}
	previous := ep.current
	runCtx, cancel := context.WithCancelCause(ep.ctx)
	run := &execRun{done: make(chan struct{}), waiters: 1, cancel: cancel}
	ep.current = run

	go func() {
		defer cancel(nil)
		if previous != nil {
			// Never run two instances: let an abandoned run finish dying first.
			<-previous.done
		}
		ep.log.Debug("Executing metric script")
		mfs, err := runScript(runCtx, ep.commandPath, ep.arguments, ep.maxBytes)
		if err != nil {
			ep.log.Error("Metric script run failed", zap.Error(err))
		}

		ep.mtx.Lock()
		run.mfs, run.err = mfs, err
		if ep.current == run {
			ep.current = nil
		}
		ep.mtx.Unlock()
		close(run.done)
	}()
	return run
}

// leave removes a waiter which gave up on run, cancelling the run if it was the last.
func (ep *execProxy) leave(run *execRun) {
	ep.mtx.Lock()
	defer ep.mtx.Unlock()
	run.waiters--
	if run.waiters == 0 && !run.abandoned {
		select {
		case <-run.done:
		default:
			ep.log.Debug("No scrapes waiting - stopping metric script")
			run.abandoned = true
			run.cancel(ErrExecCancelled)
		}
	}
}

// Scrape runs the script, or joins the run in progress, and returns its metrics.
func (ep *execProxy) Scrape(ctx context.Context, values url.Values) ([]*dto.MetricFamily, error) {
	ep.mtx.Lock()
	run := ep.join()
	ep.mtx.Unlock()

	select {
	case <-run.done:
		ep.leave(run)
		if run.err != nil {
			return nil, run.err
		}
		// Every waiter receives the same result, and scrapes rewrite the labels of
		// the metrics they return: each gets its own copy.
		return cloneMetricFamilies(run.mfs), nil
	case <-ctx.Done():
		ep.leave(run)
		return nil, ErrScrapeTimeoutBeforeExecFinished
	}
}

// execCachingProxy runs its script every execInterval and serves the last result.
type execCachingProxy struct {
	commandPath  string
	arguments    []string
	execInterval time.Duration
	maxBytes     int64

	lastResult    []*dto.MetricFamily
	lastErr       error
	resultReadyCh <-chan struct{}
	lastResultMtx *sync.RWMutex

	log *zap.Logger
}

// newExecCachingProxy initializes a new execCachingProxy and starts running its
// script. It stops when ctx ends.
func newExecCachingProxy(ctx context.Context, config *config.ExecCachingExporterConfig) *execCachingProxy {
	rdyCh := make(chan struct{})

	newProxy := execCachingProxy{
		commandPath:  config.Command,
		arguments:    config.Args,
		execInterval: time.Duration(config.ExecInterval),
		maxBytes:     config.MaxResponseBytes,

		lastResult:    make([]*dto.MetricFamily, 0),
		resultReadyCh: rdyCh,
		lastResultMtx: &sync.RWMutex{},

		log: zap.L().With(zap.String("exporter_name", config.Name)),
	}

	go newProxy.execer(ctx, rdyCh)

	return &newProxy
}

// runOnce executes the script, killing it if it runs longer than the exec interval.
func (ecp *execCachingProxy) runOnce(ctx context.Context) ([]*dto.MetricFamily, error) {
	runCtx, cancel := context.WithTimeoutCause(ctx, ecp.execInterval,
		fmt.Errorf("%w: ran longer than exec_interval %s", ErrExecTimedOut, ecp.execInterval))
	defer cancel()
	return runScript(runCtx, ecp.commandPath, ecp.arguments, ecp.maxBytes)
}

func (ecp *execCachingProxy) execer(ctx context.Context, rdyCh chan<- struct{}) {
	ecp.log.Debug("ExecCachingProxy started")
	var lastExec time.Time

	for {
		nextExec := lastExec.Add(ecp.execInterval)
		ecp.log.Debug("Waiting for next interval", zap.Time("next_exec", nextExec))
		select {
		case <-time.After(time.Until(nextExec)):
		case <-ctx.Done():
			ecp.log.Debug("ExecCachingProxy stopped")
			return
		}
		ecp.log.Debug("Executing metric script on timeout")

		lastExec = time.Now()
		mfs, err := ecp.runOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			ecp.log.Error("Cached metric script run failed", zap.Error(err))
		}

		ecp.lastResultMtx.Lock()
		ecp.lastResult = mfs
		ecp.lastErr = err
		if rdyCh != nil {
			// The first run has finished, successfully or not: scrapes stop waiting.
			close(rdyCh)
			rdyCh = nil
		}
		ecp.lastResultMtx.Unlock()
	}
}

// Scrape returns a copy of the last run's metrics, or the error it failed with.
func (ecp *execCachingProxy) Scrape(ctx context.Context, values url.Values) ([]*dto.MetricFamily, error) {
	select {
	case <-ecp.resultReadyCh:
		ecp.log.Debug("Returning cached results of scrape")
	case <-ctx.Done():
		return []*dto.MetricFamily{}, ErrScrapeTimeoutBeforeExecFinished
	}

	ecp.lastResultMtx.RLock()
	defer ecp.lastResultMtx.RUnlock()
	if ecp.lastErr != nil {
		return nil, ecp.lastErr
	}

	// Scrapes rewrite the labels of the metrics they return, so each gets its own copy.
	return cloneMetricFamilies(ecp.lastResult), nil
}

// cloneMetricFamilies deep-copies metric families.
func cloneMetricFamilies(mfs []*dto.MetricFamily) []*dto.MetricFamily {
	clones := make([]*dto.MetricFamily, 0, len(mfs))
	for _, mf := range mfs {
		clones = append(clones, proto.CloneOf(mf))
	}
	return clones
}
