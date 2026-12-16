package metricproxy

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	dto "github.com/prometheus/client_model/go"
	"github.com/wrouesnel/reverse_exporter/pkg/promutil"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
)

const (
	// upMetricName reports, per exporter, whether its scrape succeeded.
	upMetricName = "reverse_exporter_up"
	upMetricHelp = "Whether the last scrape of the exporter succeeded (1) or failed (0)."
)

// ErrDuplicateSeries is returned when the merged metrics contain the same series twice.
var ErrDuplicateSeries = errors.New("duplicate series in merged metrics")

// backendResult is the outcome of scraping one backend of an endpoint.
type backendResult struct {
	name string
	mfs  []*dto.MetricFamily
	err  error
}

// mergeMetricFamilies combines the backends' metric families into one family per
// metric name, adds the reverse_exporter_up gauge, and returns them sorted by name.
// Families whose type conflicts with an earlier family of the same name are dropped
// (and logged). A backend whose own output repeats a series is reported down.
// Identical series from different backends are an error: the endpoint would
// otherwise serve samples Prometheus rejects.
func mergeMetricFamilies(log *zap.Logger, results []backendResult) ([]*dto.MetricFamily, error) {
	byName := make(map[string]*dto.MetricFamily)

	addFamily := func(source string, mf *dto.MetricFamily) {
		existing, found := byName[mf.GetName()]
		if !found {
			// Copy the family so merging never modifies a backend's (possibly cached) result.
			byName[mf.GetName()] = &dto.MetricFamily{
				Name:   mf.Name,
				Help:   mf.Help,
				Type:   mf.Type,
				Unit:   mf.Unit,
				Metric: append([]*dto.Metric(nil), mf.GetMetric()...),
			}
			return
		}
		if existing.GetType() != mf.GetType() {
			log.Error("Dropping metric family whose type conflicts with another exporter's",
				zap.String("exporter_name", source),
				zap.String("metric", mf.GetName()),
				zap.String("type", mf.GetType().String()),
				zap.String("existing_type", existing.GetType().String()))
			return
		}
		existing.Metric = append(existing.Metric, mf.GetMetric()...)
	}

	up := &dto.MetricFamily{
		Name: proto.String(upMetricName),
		Help: proto.String(upMetricHelp),
		Type: dto.MetricType_GAUGE.Enum(),
	}
	for _, result := range results {
		upValue := 1.0
		if result.err == nil {
			// A backend repeating a series is broken by itself: report it down
			// rather than failing the whole endpoint.
			result.err = checkDuplicateSeries(familiesByName(result.mfs))
		}
		if result.err != nil {
			upValue = 0
			log.Error("Error while scraping backend handler for endpoint",
				zap.String("exporter_name", result.name), zap.Error(result.err))
		}
		up.Metric = append(up.Metric, &dto.Metric{
			Label: []*dto.LabelPair{{Name: proto.String(reverseProxyNameLabel), Value: proto.String(result.name)}},
			Gauge: &dto.Gauge{Value: proto.Float64(upValue)},
		})
		if result.err != nil {
			continue
		}
		for _, mf := range result.mfs {
			addFamily(result.name, mf)
		}
	}
	addFamily("", up)

	if err := checkDuplicateSeries(byName); err != nil {
		return nil, err
	}

	return promutil.NormalizeMetricFamilies(byName), nil
}

// checkDuplicateSeries returns ErrDuplicateSeries naming every series which
// appears more than once in a family.
func checkDuplicateSeries(byName map[string]*dto.MetricFamily) error {
	var duplicates []string
	for name, mf := range byName {
		seen := make(map[string]struct{}, len(mf.GetMetric()))
		for _, metric := range mf.GetMetric() {
			key := seriesKey(metric)
			if _, found := seen[key]; found {
				duplicates = append(duplicates, name+"{"+key+"}")
				continue
			}
			seen[key] = struct{}{}
		}
	}
	if len(duplicates) == 0 {
		return nil
	}
	sort.Strings(duplicates)
	return fmt.Errorf("%w: %s", ErrDuplicateSeries, strings.Join(duplicates, ", "))
}

// seriesKey renders a metric's label set in a canonical (sorted) form.
func seriesKey(metric *dto.Metric) string {
	pairs := make([]string, 0, len(metric.GetLabel()))
	for _, lp := range metric.GetLabel() {
		pairs = append(pairs, fmt.Sprintf("%s=%q", lp.GetName(), lp.GetValue()))
	}
	sort.Strings(pairs)
	return strings.Join(pairs, ",")
}

// familiesByName groups one backend's metrics by family name, as merging will.
func familiesByName(mfs []*dto.MetricFamily) map[string]*dto.MetricFamily {
	byName := make(map[string]*dto.MetricFamily, len(mfs))
	for _, mf := range mfs {
		if existing, found := byName[mf.GetName()]; found {
			byName[mf.GetName()] = &dto.MetricFamily{
				Name:   mf.Name,
				Metric: append(append([]*dto.Metric(nil), existing.GetMetric()...), mf.GetMetric()...),
			}
			continue
		}
		byName[mf.GetName()] = mf
	}
	return byName
}
