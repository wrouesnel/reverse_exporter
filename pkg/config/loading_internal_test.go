package config

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestBrokenEmbeddedDefaultConfig(t *testing.T) {
	saved := defaultConfig
	t.Cleanup(func() { defaultConfig = saved })
	defaultConfig = []byte("web: [unterminated")
	if _, err := Load(nil); err == nil || !strings.Contains(err.Error(), "BUG") {
		t.Fatalf("got %v", err)
	}
}

func TestConfigMapMerge(t *testing.T) {
	left := map[string]any{
		"added":  1,
		"nested": map[string]any{"a": 1, "b": 2},
		"scalar": map[string]any{"x": 1}, // a map on the left, a scalar on the right
		"list":   []any{1},
		"keep":   "left",
	}
	right := map[string]any{
		"nested": map[string]any{"b": 3},
		"scalar": 5,
		"list":   map[string]any{"y": 1}, // a map on the right, a list on the left
		"keep":   "right",
	}
	configMapMerge(left, right)
	want := map[string]any{
		"added":  1,
		"nested": map[string]any{"a": 1, "b": 3},
		"scalar": 5,
		"list":   map[string]any{"y": 1},
		"keep":   "right",
	}
	if !reflect.DeepEqual(right, want) {
		t.Fatalf("got %v, want %v", right, want)
	}
	// A nil left side merges nothing.
	configMapMerge(nil, right)
	if !reflect.DeepEqual(right, want) {
		t.Fatalf("nil merge changed the map: %v", right)
	}
}

func TestDecodeNeedsPointer(t *testing.T) {
	if err := decode(map[string]any{}, Config{}); err == nil {
		t.Fatal("decoding into a non-pointer should fail")
	}
}

func TestValidateRejectsInvalidUTF8LabelValue(t *testing.T) {
	cfg := &Config{
		Web: &WebConfig{},
		ReverseExporters: []*ReverseExporterConfig{{
			Path: "/m",
			Exporters: &ExportersConfig{FileExporters: []*FileExporterConfig{{
				Exporter: Exporter{Name: "f", Labels: map[string]string{"l": "\xff"}},
			}}},
		}},
	}
	if err := cfg.Validate(); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("got %v", err)
	}
}
