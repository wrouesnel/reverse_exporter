package config_test

import (
	"errors"
	"testing"

	"github.com/wrouesnel/reverse_exporter/pkg/config"
)

func TestValidateRejects(t *testing.T) {
	cases := map[string]string{
		"null web":               "web: null\n",
		"empty endpoint":         "reverse_exporters:\n-\n",
		"empty exporter":         "reverse_exporters:\n- path: /m\n  exporters:\n    http: [~]\n",
		"relative path":          "reverse_exporters:\n- path: metrics\n",
		"blank path":             "reverse_exporters:\n- path: \"\"\n",
		"wildcard path":          "reverse_exporters:\n- path: /a/:x\n",
		"catch-all path":         "reverse_exporters:\n- path: /a/*x\n",
		"relative context":       "web:\n  context_path: prefix\n",
		"unnamed exporter":       "reverse_exporters:\n- path: /m\n  exporters:\n    file:\n    - path: /dev/null\n",
		"reserved label":         "reverse_exporters:\n- path: /m\n  exporters:\n    file:\n    - name: f\n      path: /dev/null\n      labels:\n        __name__: evil\n",
		"invalid label":          "reverse_exporters:\n- path: /m\n  exporters:\n    file:\n    - name: f\n      path: /dev/null\n      labels:\n        bad-name: x\n",
		"empty file item":        "reverse_exporters:\n- path: /m\n  exporters:\n    file: [~]\n",
		"empty exec item":        "reverse_exporters:\n- path: /m\n  exporters:\n    exec: [~]\n",
		"empty exec_cached item": "reverse_exporters:\n- path: /m\n  exporters:\n    exec_cached: [~]\n",
		"negative max bytes":     "reverse_exporters:\n- path: /m\n  exporters:\n    file:\n    - name: f\n      path: /dev/null\n      max_response_bytes: -1\n",
		"no password":            "reverse_exporters:\n- path: /m\n  auth:\n    basic_auth:\n    - username: root\n",
		"no username":            "reverse_exporters:\n- path: /m\n  auth:\n    basic_auth:\n    - password: secret\n",
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := config.Load([]byte(input))
			if !errors.Is(err, config.ErrInvalidConfig) {
				t.Fatalf("got %v, want ErrInvalidConfig", err)
			}
		})
	}
}

func TestValidateAccepts(t *testing.T) {
	_, err := config.Load([]byte(`
web:
  context_path: /prefix
reverse_exporters:
- path: /metrics
  auth:
    basic_auth:
    - username: root
      password: secret
  exporters:
    file:
    - name: f
      path: /dev/null
      labels:
        node_uuid: "ünïcode value"
`))
	if err != nil {
		t.Fatal(err)
	}
}

func TestLoadRejectsMalformedConfig(t *testing.T) {
	cases := map[string]string{
		"invalid yaml":        "web: [unterminated\n",
		"unknown key":         "web:\n  bogus: 1\n",
		"wrong shape":         "reverse_exporters:\n  not: a list\n",
		"unknown default key": "exporter_defaults:\n  http:\n    bogus: 1\n",
		"unknown exporter":    "reverse_exporters:\n- path: /m\n  exporters:\n    bogus: []\n",
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := config.Load([]byte(input)); err == nil {
				t.Fatal("malformed config accepted")
			}
		})
	}
}

func TestLoadFromMissingFile(t *testing.T) {
	if _, err := config.LoadFromFile(t.TempDir() + "/missing.yml"); err == nil {
		t.Fatal("missing file accepted")
	}
}
