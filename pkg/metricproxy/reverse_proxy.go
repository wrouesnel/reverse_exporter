package metricproxy

import (
	"context"
	"net/http"
	"strconv"
	"sync"
	"time"

	"go.uber.org/zap"
)

// ReverseProxyEndpoint wraps a collection of ReverseProxyBackends. It exposes an HTTP endpoint
// able to be passed to the user and handles routing and authentication.
type ReverseProxyEndpoint struct {
	// metricPath is the path this RPE endpoint is being proxied under
	metricPath string
	// backends is a list of metric proxy's currently under this backend
	backends []*rewriteProxy
	// handler is the (possibly wrapped) function which provides the real ServeHTTP
	handler http.HandlerFunc
}

// ServeHTTP implements http.Handler by calling the designated wrapper function.
func (rpe *ReverseProxyEndpoint) ServeHTTP(wr http.ResponseWriter, req *http.Request) {
	rpe.handler(wr, req)
}

// serveMetricsHTTP implements http.Handler. Specifically: it serves the aggregated rewritten
// Prometheus endpoints contained underneath it. This function is the direct handler -
// ServeHTTP on the interface varies based on the other wrappers used to construct it.
//
// Every backend is scraped concurrently. Their metric families are merged by name, a
// reverse_exporter_up gauge reports which backends succeeded, and the endpoint fails with
// 500 if the merged result contains the same series twice.
func (rpe *ReverseProxyEndpoint) serveMetricsHTTP(wr http.ResponseWriter, req *http.Request) {
	log := zap.L().With(zap.String("path", rpe.metricPath))
	ctx := req.Context()
	if timeout := scrapeTimeout(req); timeout > 0 {
		// Leave time to answer before Prometheus gives up: backends which miss this
		// deadline are reported down instead of failing the whole scrape.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	query := req.URL.Query()

	// As an appliance, we return nothing till we know the result of our reverse
	// proxied metrics.
	log.Debug("Scraping", zap.Int("num_exporters", len(rpe.backends)))
	results := make([]backendResult, len(rpe.backends))
	wg := new(sync.WaitGroup)
	for idx, backend := range rpe.backends {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mfs, err := backend.Scrape(ctx, query)
			results[idx] = backendResult{name: backend.name, mfs: mfs, err: err}
		}()
	}
	wg.Wait()

	allMfs, err := mergeMetricFamilies(log, results)
	if err != nil {
		log.Error("Refusing to serve inconsistent metrics", zap.Error(err))
		http.Error(wr, "An error has occurred while merging metrics:\n\n"+err.Error(), http.StatusInternalServerError)
		return
	}
	// serialize the resulting metrics to the Prometheus format and return them
	handleSerializeMetrics(wr, req, allMfs)
}

// scrapeTimeoutHeader is how Prometheus tells targets its scrape timeout.
const scrapeTimeoutHeader = "X-Prometheus-Scrape-Timeout-Seconds"

// scrapeTimeoutMargin is the share of the scrape timeout kept back for merging and
// sending the response.
const scrapeTimeoutMargin = 0.1

// scrapeTimeout returns how long backends may take for this request, from the
// scraper's timeout header, or 0 if it didn't send one.
func scrapeTimeout(req *http.Request) time.Duration {
	seconds, err := strconv.ParseFloat(req.Header.Get(scrapeTimeoutHeader), 64)
	if err != nil || seconds <= 0 || seconds > 24*60*60 {
		return 0
	}
	return time.Duration(seconds * (1 - scrapeTimeoutMargin) * float64(time.Second))
}
