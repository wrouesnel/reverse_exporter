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

// ensure fileProxy implements MetricProxy.
var _ MetricProxy = &execProxy{}

var (
	// ErrScrapeTimeoutBeforeExecFinished returned when a context times out before the exec exporter receives metrics.
	ErrScrapeTimeoutBeforeExecFinished = errors.New("scrape timed out before exec finished")
	// ErrExecTimedOut is returned when a cached metric script runs longer than its exec_interval.
	ErrExecTimedOut = errors.New("metric script timed out")
)

// scrapeResult is used to communicate the result of a scrape to waiting listeners.
// Since scrapes can fail, it includes an error to allow scrapers to definitely
// detect errors without waiting for timeouts.
type execProxyScrapeResult struct {
	mfs []*dto.MetricFamily
	err error
}

// execProxy implements an efficient script metric proxy which aggregates scrapes.
type execProxy struct {
	commandPath string
	arguments   []string
	// waitingScrapes is a map of channels which indicates the number of waiting scrape requests
	waitingScrapes map[<-chan *execProxyScrapeResult]chan<- *execProxyScrapeResult
	// drainMtx prevents new scrapes being accepted while results are being distributed.
	drainMtx *sync.Mutex
	// shouldScrapeCond is signalled whenever scrapes enter or leave
	scrapeEventCond *sync.Cond
	log             *zap.Logger
}

// execCachingProxy implements a caching proxy for metrics produced by a periodically executed script.
type execCachingProxy struct {
	commandPath  string
	arguments    []string
	execInterval time.Duration

	lastExec      time.Time
	lastResult    []*dto.MetricFamily
	lastErr       error
	resultReadyCh <-chan struct{}
	lastResultMtx *sync.RWMutex

	log *zap.Logger
}

// newExecProxy initializes a new execProxy and its goroutines.
func newExecProxy(config *config.ExecExporterConfig) *execProxy {
	newProxy := execProxy{
		commandPath:     config.Command,
		arguments:       config.Args,
		waitingScrapes:  map[<-chan *execProxyScrapeResult]chan<- *execProxyScrapeResult{},
		drainMtx:        &sync.Mutex{},
		scrapeEventCond: sync.NewCond(&sync.Mutex{}),
		log:             zap.L(),
	}

	go newProxy.execer()

	return &newProxy
}

// doExec handles the actual application execution. ctx, when cancelled, cancel's all execution.
func (ep *execProxy) doExec(ctx context.Context) *execProxyScrapeResult {
	// allocate a new result struct now
	result := &execProxyScrapeResult{
		mfs: nil,
		err: nil,
	}

	ep.log.Debug("Executing metric script")
	// Have at least 1 listener, start executing.

	cmd := exec.Command(ep.commandPath, ep.arguments...) //nolint:gosec
	outRdr, perr := cmd.StdoutPipe()
	if perr != nil {
		result.err = perr
		ep.log.
			Error("Error opening stdout pipe to metric script", zap.Error(perr))
		return result
	}

	if err := cmd.Start(); err != nil {
		result.err = err
		ep.log.Error("Error starting metric script", zap.Error(err))
		return result
	}

	finished := make(chan struct{})

	// Start a watcher on the number of requestors. If it drops to 0, then kill the process
	// and terminate.
	go func() {
		select {
		case <-ctx.Done():
			ep.log.Info("Context done (no more scapers) - killing subprocess.")
			err := cmd.Process.Kill()
			if err != nil {
				ep.log.Error("Error during subprocess kill", zap.Error(err))
			}
		case <-finished:
			// Cancel the context listen
			return
		}
	}()

	mfs, derr := decodeMetrics(outRdr, expfmt.FmtText)

	// Wait for the process to exit.
	werr := cmd.Wait() //nolint:ifshort
	ep.log.Debug("Subprocess finished.")
	close(finished) // Disable the watchdog above
	if werr != nil {
		result.err = werr
		ep.log.Error("Metric script exited with error", zap.Error(werr))
		return result
	}

	if derr != nil {
		result.err = derr
		ep.log.Error("Metric decoding from script output failed", zap.Error(derr))
		return result
	}
	result.mfs = mfs
	return result
}

func (ep *execProxy) execer() {
	ep.log.Debug("ExecProxy started")

	for {
		ep.scrapeEventCond.L.Lock()
		// Wait for some scrapes to arrive
		for len(ep.waitingScrapes) == 0 {
			ep.scrapeEventCond.Wait()
		}

		// Have waiting scrapes, kick off the the execer
		ctx, cancelFn := context.WithCancel(context.Background())

		// Wait for more scrape events and cancel the exec if we drop back to 0 before finishing
		// (note we are implicitly using the lock from the outer loop)
		done := new(bool)
		*done = false
		finishedCh := make(chan struct{})
		go func(done *bool, doneCh chan<- struct{}) {
			ep.scrapeEventCond.L.Lock()
			// Watch for number of waiting scrapes to fall to 0
			for len(ep.waitingScrapes) != 0 && !*done {
				ep.log.Debug("Waiting scrapers", zap.Int("waiting_scrapers", len(ep.waitingScrapes)))
				ep.scrapeEventCond.Wait()
			}
			cancelFn()
			if *done {
				ep.log.Debug("Watcher exiting after successful execution.")
			} else {
				ep.log.Debug("No more listeners, watcher requested subprocess exit")
			}
			ep.scrapeEventCond.L.Unlock()
			close(doneCh)
		}(done, finishedCh)

		// Allow the above goroutine to start
		ep.scrapeEventCond.L.Unlock()

		// doExec always returns results (since the goroutine above will cause it's subprocess to
		// force kill if everyone gives up on it.
		results := ep.doExec(ctx)

		// Dispatch results
		ep.scrapeEventCond.L.Lock()

		ep.log.Debug("Emitting results to remaining scrapers")
		for _, outCh := range ep.waitingScrapes {
			outCh <- results
		}
		// Ensure the watcher routine above exits
		*done = true

		// Order is important here - lock drainMtx to block new scrapers
		ep.log.Debug("Waiting for scrapers to finish")
		ep.drainMtx.Lock()
		ep.scrapeEventCond.L.Unlock()

		// We're unlocked now, wait for the watcher routine above to close the finishedCh when
		// number of waiting scrapes falls to 0
		<-finishedCh
		ep.drainMtx.Unlock() // Allow new scrapers to start accumulating
	}
}

// newScrapeRequest adds a channel to the list of waiting channels.
func (ep *execProxy) newScrapeRequest() <-chan *execProxyScrapeResult {
	// This forms part of a double mutex setup which allows old requests to drain.
	// See execer for implementations (basically drainMtx is locked while old requests
	// are cleaning up after results have been distributed).
	ep.drainMtx.Lock()

	ep.scrapeEventCond.L.Lock()

	// Add scrape (use buffered channel to avoid blocking when scrapers would like to exit)
	waitCh := make(chan *execProxyScrapeResult, 1)
	ep.waitingScrapes[waitCh] = waitCh

	ep.scrapeEventCond.L.Unlock()

	// Signal new scrape event
	ep.scrapeEventCond.Broadcast()

	ep.drainMtx.Unlock()

	return waitCh
}

// delScrapeRequest removes a request from the list of waiting channels.
func (ep *execProxy) delScrapeRequest(waitCh <-chan *execProxyScrapeResult) {
	ep.scrapeEventCond.L.Lock()

	// Delete waiting scrape
	delete(ep.waitingScrapes, waitCh)

	ep.scrapeEventCond.L.Unlock()

	// Signal new scrape event
	ep.scrapeEventCond.Broadcast()
}

// Scrape scrapes the underlying metric endpoint. values are URL parameters
// to be used with the request if needed.
func (ep *execProxy) Scrape(ctx context.Context, values url.Values) ([]*dto.MetricFamily, error) {
	// Get a new waitCh
	waitCh := ep.newScrapeRequest()

	defer ep.delScrapeRequest(waitCh) // Always clean up request afterwards

	// Wait for results or for our context to finish
	select {
	case results := <-waitCh:
		ep.log.Debug("Scraper exiting with results")
		if results.err != nil {
			return nil, results.err
		}
		// Every waiting scraper receives the same result, and scrapes rewrite the
		// labels of the metrics they return: each gets its own copy.
		return cloneMetricFamilies(results.mfs), nil
	case <-ctx.Done():
		ep.log.Debug("Scraper exiting due to context finished")
		return nil, ErrScrapeTimeoutBeforeExecFinished
	}
}

// newExecProxy initializes a new execProxy and its goroutines.
func newExecCachingProxy(config *config.ExecCachingExporterConfig) *execCachingProxy {
	rdyCh := make(chan struct{})

	newProxy := execCachingProxy{
		commandPath:  config.Command,
		arguments:    config.Args,
		execInterval: time.Duration(config.ExecInterval),

		lastResult:    make([]*dto.MetricFamily, 0),
		resultReadyCh: rdyCh,
		lastResultMtx: &sync.RWMutex{},

		log: zap.L(),
	}

	go newProxy.execer(rdyCh)

	return &newProxy
}

// runOnce executes the script, waiting for it to exit, and decodes its output. A run
// which takes longer than the exec interval is killed.
func (ecp *execCachingProxy) runOnce() ([]*dto.MetricFamily, error) {
	ctx, cancel := context.WithTimeout(context.Background(), ecp.execInterval)
	defer cancel()

	cmd := exec.CommandContext(ctx, ecp.commandPath, ecp.arguments...) //nolint:gosec
	// Don't wait forever on output pipes held open by the script's own children.
	cmd.WaitDelay = time.Second
	output, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, fmt.Errorf("%w: ran longer than exec_interval %s", ErrExecTimedOut, ecp.execInterval)
	}
	if err != nil {
		return nil, fmt.Errorf("metric script failed: %w", err)
	}
	mfs, err := decodeMetrics(bytes.NewReader(output), expfmt.FmtText)
	if err != nil {
		return nil, fmt.Errorf("metric decoding from script output failed: %w", err)
	}
	return mfs, nil
}

func (ecp *execCachingProxy) execer(rdyCh chan<- struct{}) {
	ecp.log.Debug("ExecCachingProxy started")

	for {
		nextExec := ecp.lastExec.Add(ecp.execInterval)
		ecp.log.Debug("Waiting for next interval", zap.Time("next_exec", nextExec))
		<-time.After(time.Until(nextExec))
		ecp.log.Debug("Executing metric script on timeout")

		ecp.lastExec = time.Now()
		mfs, err := ecp.runOnce()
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
		zap.L().Debug("Returning cached results of scrape")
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
