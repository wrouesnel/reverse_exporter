package promutil_test

import (
	"sort"
	"strings"
	"testing"

	dto "github.com/prometheus/client_model/go"
	"github.com/wrouesnel/reverse_exporter/pkg/promutil"
	"google.golang.org/protobuf/proto"
)

func labels(pairs ...string) []*dto.LabelPair {
	out := []*dto.LabelPair{}
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, &dto.LabelPair{Name: proto.String(pairs[i]), Value: proto.String(pairs[i+1])})
	}
	return out
}

func metric(ts *int64, pairs ...string) *dto.Metric {
	return &dto.Metric{Label: labels(pairs...), TimestampMs: ts}
}

// describe renders metrics as "labels@timestamp" for comparison.
func describe(metrics []*dto.Metric) string {
	parts := []string{}
	for _, m := range metrics {
		s := ""
		for _, lp := range m.Label {
			s += lp.GetName() + "=" + lp.GetValue() + ","
		}
		if m.TimestampMs != nil {
			s += "@" + string(rune('0'+m.GetTimestampMs()))
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, " ")
}

func TestLabelPairSorter(t *testing.T) {
	pairs := labels("c", "1", "a", "2", "b", "3")
	sort.Sort(promutil.LabelPairSorter(pairs))
	if pairs[0].GetName() != "a" || pairs[1].GetName() != "b" || pairs[2].GetName() != "c" {
		t.Fatalf("got %v", pairs)
	}
}

func TestMetricSorter(t *testing.T) {
	metrics := []*dto.Metric{
		metric(nil, "a", "2"),
		metric(proto.Int64(2), "a", "1"),
		metric(nil, "a", "1"), // no timestamp sorts after timestamped duplicates
		metric(proto.Int64(1), "a", "1"),
		metric(nil, "a", "1", "b", "1"), // more labels sorts after fewer
		metric(nil),
	}
	sort.Sort(promutil.MetricSorter(metrics))
	want := " a=1,@1 a=1,@2 a=1, a=2, a=1,b=1,"
	if got := describe(metrics); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestNormalizeMetricFamilies(t *testing.T) {
	family := func(name string, metrics ...*dto.Metric) *dto.MetricFamily {
		return &dto.MetricFamily{Name: proto.String(name), Metric: metrics}
	}
	result := promutil.NormalizeMetricFamilies(map[string]*dto.MetricFamily{
		"zz":    family("zz", metric(nil, "a", "2"), metric(nil, "a", "1")),
		"empty": family("empty"),
		"aa":    family("aa", metric(nil)),
	})
	if len(result) != 2 || result[0].GetName() != "aa" || result[1].GetName() != "zz" {
		t.Fatalf("got %v", result)
	}
	if describe(result[1].Metric) != "a=1, a=2," {
		t.Fatalf("metrics not sorted: %s", describe(result[1].Metric))
	}
}
