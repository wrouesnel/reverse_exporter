package metricproxy

import (
	"errors"
	"strings"
	"testing"

	dto "github.com/prometheus/client_model/go"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
)

func gaugeFamily(name string, labelValues ...string) *dto.MetricFamily {
	mf := &dto.MetricFamily{Name: proto.String(name), Type: dto.MetricType_GAUGE.Enum()}
	for _, v := range labelValues {
		mf.Metric = append(mf.Metric, &dto.Metric{
			Label: []*dto.LabelPair{{Name: proto.String("l"), Value: proto.String(v)}},
			Gauge: &dto.Gauge{Value: proto.Float64(1)},
		})
	}
	return mf
}

func TestMergeDropsConflictingTypes(t *testing.T) {
	counter := &dto.MetricFamily{
		Name: proto.String("m"), Type: dto.MetricType_COUNTER.Enum(),
		Metric: []*dto.Metric{{Counter: &dto.Counter{Value: proto.Float64(1)}}},
	}
	merged, err := mergeMetricFamilies(zap.NewNop(), []backendResult{
		{name: "a", mfs: []*dto.MetricFamily{gaugeFamily("m", "a")}},
		{name: "b", mfs: []*dto.MetricFamily{counter}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(merged) != 2 || merged[0].GetName() != "m" || merged[0].GetType() != dto.MetricType_GAUGE || len(merged[0].Metric) != 1 {
		t.Fatalf("conflicting family should be dropped, got %v", merged)
	}
}

func TestMergeDoesNotModifyInputs(t *testing.T) {
	first := gaugeFamily("m", "a")
	second := gaugeFamily("m", "b")
	if _, err := mergeMetricFamilies(zap.NewNop(), []backendResult{
		{name: "a", mfs: []*dto.MetricFamily{first}},
		{name: "b", mfs: []*dto.MetricFamily{second}},
	}); err != nil {
		t.Fatal(err)
	}
	if len(first.Metric) != 1 || len(second.Metric) != 1 {
		t.Fatal("merging appended to a backend's own family")
	}
}

func TestMergeDropsEmptyFamiliesAndSorts(t *testing.T) {
	merged, err := mergeMetricFamilies(zap.NewNop(), []backendResult{
		{name: "a", mfs: []*dto.MetricFamily{gaugeFamily("zz", "2", "1"), gaugeFamily("empty")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, mf := range merged {
		names = append(names, mf.GetName())
	}
	if strings.Join(names, ",") != "reverse_exporter_up,zz" {
		t.Fatalf("got families %v", names)
	}
	if merged[1].Metric[0].Label[0].GetValue() != "1" {
		t.Fatal("metrics within a family should be sorted by label value")
	}
}

func TestMergeReportsBackendWithDuplicatesDown(t *testing.T) {
	merged, err := mergeMetricFamilies(zap.NewNop(), []backendResult{
		{name: "a", mfs: []*dto.MetricFamily{gaugeFamily("m", "x"), gaugeFamily("m", "x")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(merged) != 1 || merged[0].GetName() != upMetricName || merged[0].Metric[0].GetGauge().GetValue() != 0 {
		t.Fatalf("backend repeating a series should be reported down, got %v", merged)
	}
}

func TestMergeDetectsDuplicatesAcrossExporters(t *testing.T) {
	_, err := mergeMetricFamilies(zap.NewNop(), []backendResult{
		{name: "a", mfs: []*dto.MetricFamily{gaugeFamily("m", "x")}},
		{name: "b", mfs: []*dto.MetricFamily{gaugeFamily("m", "x")}},
	})
	if !errors.Is(err, ErrDuplicateSeries) || !strings.Contains(err.Error(), `m{l="x"}`) {
		t.Fatalf("got %v", err)
	}
}

func TestMergeUpMetricCollision(t *testing.T) {
	// A backend's own reverse_exporter_up series can't take the place of the one
	// reported for the backend itself.
	upstreamUp := gaugeFamily(upMetricName)
	upstreamUp.Metric = []*dto.Metric{{
		Label: []*dto.LabelPair{{Name: proto.String(reverseProxyNameLabel), Value: proto.String("outer")}},
		Gauge: &dto.Gauge{Value: proto.Float64(1)},
	}}
	_, err := mergeMetricFamilies(zap.NewNop(), []backendResult{{name: "outer", mfs: []*dto.MetricFamily{upstreamUp}}})
	if !errors.Is(err, ErrDuplicateSeries) {
		t.Fatalf("got %v", err)
	}
}
