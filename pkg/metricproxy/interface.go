package metricproxy

import (
	"context"
	"net/url"

	"github.com/pkg/errors"
	"github.com/wrouesnel/reverse_exporter/pkg/config"
	"github.com/wrouesnel/reverse_exporter/pkg/middleware/auth"
	"go.uber.org/zap"

	"net/http"
	"time"

	"github.com/prometheus/common/model"

	dto "github.com/prometheus/client_model/go"
)

var (
	ErrNameFieldOverrideAttempted = errors.New("cannot override name field with additional labels")
	ErrFileProxyScrapeError       = errors.New("file proxy file read failed")
	ErrNetProxyScrapeError        = errors.New("HTTP proxy failed to read backend")
	ErrExporterNameUsedTwice      = errors.New("cannot use the same exporter name twice for one endpoint")
	ErrInvalidExecInterval        = errors.New("exec_cached exporters need a positive exec_interval")
)

// MetricProxy presents an interface which allows a context-cancellable scrape of a backend proxy.
type MetricProxy interface {
	// Scrape returns the metrics.
	Scrape(ctx context.Context, values url.Values) ([]*dto.MetricFamily, error)
}

// NewMetricReverseProxy initializes a new reverse proxy from the given configuration.
// Scripts its exporters run are stopped when ctx ends.
func NewMetricReverseProxy(ctx context.Context, reverseExporter *config.ReverseExporterConfig) (http.Handler, error) {
	log := zap.L().With(zap.String("path", reverseExporter.Path))

	// Initialize a basic reverse proxy
	backend := &ReverseProxyEndpoint{
		metricPath: reverseExporter.Path,
		backends:   make([]*rewriteProxy, 0),
	}
	backend.handler = backend.serveMetricsHTTP

	usedNames := make(map[string]struct{})

	exporters := reverseExporter.Exporters
	if exporters == nil {
		// An endpoint with no exporters key serves only reverse_exporter_up (none).
		exporters = &config.ExportersConfig{}
	}

	proxies, err := newProxies(ctx, exporters)
	if err != nil {
		return nil, err
	}

	for _, configured := range proxies {
		baseExporter := configured.base
		eLog := log.With(zap.String("name", baseExporter.Name))

		// Got reverseExporter, now add a rewrite proxy in front of it
		labels := make(model.LabelSet)

		// Keep track of reverseExporter name use to pre-empt collisions
		if _, found := usedNames[baseExporter.Name]; !found {
			usedNames[baseExporter.Name] = struct{}{}
		} else {
			eLog.Error("Exporter name re-use even if rewrite is disabled is not allowed")
			return nil, ErrExporterNameUsedTwice
		}

		// If not rewriting, eLog it.
		if !baseExporter.NoRewrite {
			labels[reverseProxyNameLabel] = model.LabelValue(baseExporter.Name)
		} else {
			eLog.Debug("Disabled explicit reverseExporter name")
		}

		// Set the additional labels.
		for k, v := range baseExporter.Labels {
			if k == reverseProxyNameLabel {
				return nil, ErrNameFieldOverrideAttempted
			}
			labels[model.LabelName(k)] = model.LabelValue(v)
		}

		// Configure the rewriting proxy shim.
		rewriteProxy := &rewriteProxy{
			name:   baseExporter.Name,
			proxy:  configured.proxy,
			labels: labels,
		}

		// Add the new backend to the endpoint
		backend.backends = append(backend.backends, rewriteProxy)
	}

	backend.handler = auth.SetupAuthHandler(reverseExporter.Auth, backend.handler)

	return backend, nil
}

// configuredProxy is a backend proxy and the common settings of its exporter.
type configuredProxy struct {
	base  config.Exporter
	proxy MetricProxy
}

// newProxies creates the backend proxies for an endpoint's exporters, in the
// order HTTP, file, exec, exec_cached.
func newProxies(ctx context.Context, exporters *config.ExportersConfig) ([]configuredProxy, error) {
	// Check everything before starting any exec_cached script.
	for _, e := range exporters.ExecCachedExporters {
		if e.ExecInterval <= 0 {
			return nil, errors.Wrapf(ErrInvalidExecInterval, "exporter %q", e.Name)
		}
	}

	proxies := make([]configuredProxy, 0, len(exporters.All()))
	for _, e := range exporters.HTTPExporters {
		proxies = append(proxies, configuredProxy{e.Exporter, &netProxy{
			address:            e.Address,
			deadline:           time.Duration(e.Timeout),
			forwardQueryParams: e.ForwardURLParams,
			maxBytes:           e.MaxResponseBytes,
		}})
	}
	for _, e := range exporters.FileExporters {
		proxies = append(proxies, configuredProxy{e.Exporter, newFileProxy(e)})
	}
	for _, e := range exporters.ExecExporters {
		proxies = append(proxies, configuredProxy{e.Exporter, newExecProxy(ctx, e)})
	}
	for _, e := range exporters.ExecCachedExporters {
		proxies = append(proxies, configuredProxy{e.Exporter, newExecCachingProxy(ctx, e)})
	}
	return proxies, nil
}
