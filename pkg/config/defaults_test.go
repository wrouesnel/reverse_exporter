package config_test

import (
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/wrouesnel/reverse_exporter/pkg/config"
)

func TestExporterDefaultsApplied(t *testing.T) {
	cfg, err := config.Load([]byte(`
exporter_defaults:
  exec_cached:
    exec_interval: 30s
    labels:
      team: ops
reverse_exporters:
- path: /m
  exporters:
    http:
    - name: default_timeout
      address: http://127.0.0.1:1/metrics
    - name: own_timeout
      address: http://127.0.0.1:1/metrics
      timeout: 5s
    exec_cached:
    - name: c
      command: /bin/true
      labels:
        extra: x
- path: /no_exporters
`))
	if err != nil {
		t.Fatal(err)
	}
	exporters := cfg.ReverseExporters[0].Exporters
	if got := exporters.HTTPExporters[0].Timeout; got != model.Duration(time.Second) {
		t.Errorf("built-in http timeout default not applied: %s", got)
	}
	if got := exporters.HTTPExporters[1].Timeout; got != model.Duration(5*time.Second) {
		t.Errorf("explicit timeout overridden by default: %s", got)
	}
	cached := exporters.ExecCachedExporters[0]
	if cached.ExecInterval != model.Duration(30*time.Second) {
		t.Errorf("exec_cached default not applied: %s", cached.ExecInterval)
	}
	if cached.Labels["team"] != "ops" || cached.Labels["extra"] != "x" {
		t.Errorf("default labels should merge with the exporter's own: %v", cached.Labels)
	}
}
