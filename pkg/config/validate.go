package config

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/prometheus/common/model"
)

// ErrInvalidConfig is wrapped by every validation failure.
var ErrInvalidConfig = errors.New("invalid configuration")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidConfig, fmt.Sprintf(format, args...))
}

// validatePath checks an HTTP path the router will register: it must be absolute
// and can't contain the router's wildcard syntax.
func validatePath(field, path string) error {
	if !strings.HasPrefix(path, "/") {
		return invalid("%s %q must start with /", field, path)
	}
	if strings.ContainsAny(path, ":*") {
		return invalid("%s %q can't contain : or *", field, path)
	}
	return nil
}

// validateLabels checks configured labels would be accepted by Prometheus as is.
func validateLabels(exporter string, labels map[string]string) error {
	for name, value := range labels {
		if strings.HasPrefix(name, "__") {
			return invalid("exporter %q: label name %q is reserved", exporter, name)
		}
		//nolint:staticcheck // the legacy character set is what every consumer accepts unescaped
		if !model.LegacyValidation.IsValidLabelName(name) {
			return invalid("exporter %q: invalid label name %q", exporter, name)
		}
		if !utf8.ValidString(value) {
			return invalid("exporter %q: label %q has a value which isn't valid UTF-8", exporter, name)
		}
	}
	return nil
}

// Validate checks the parts of a decoded configuration which decoding can't.
//
//nolint:cyclop
func (c *Config) Validate() error {
	if c.Web == nil {
		return invalid("web must be a map")
	}
	if c.Web.ContextPath != "" {
		if err := validatePath("web.context_path", c.Web.ContextPath); err != nil {
			return err
		}
	}
	for idx, reverseExporter := range c.ReverseExporters {
		if reverseExporter == nil {
			return invalid("reverse_exporters item %d is empty", idx)
		}
		if err := validatePath("reverse_exporters path", reverseExporter.Path); err != nil {
			return err
		}
		if reverseExporter.Auth != nil {
			for _, credential := range reverseExporter.Auth.BasicAuthCredentials {
				if credential.Username == "" || credential.Password == "" {
					return invalid("path %s: basic_auth entries need a username and a password", reverseExporter.Path)
				}
			}
		}
		if reverseExporter.Exporters == nil {
			continue
		}
		if reverseExporter.Exporters.hasEmptyItem() {
			return invalid("path %s: an exporter item is empty", reverseExporter.Path)
		}
		for _, exporter := range reverseExporter.Exporters.All() {
			base := exporter.GetBaseExporter()
			if base.Name == "" {
				return invalid("path %s: every exporter needs a name", reverseExporter.Path)
			}
			if base.MaxResponseBytes < 0 {
				return invalid("exporter %q: max_response_bytes can't be negative", base.Name)
			}
			if err := validateLabels(base.Name, base.Labels); err != nil {
				return err
			}
		}
	}
	return nil
}

// hasEmptyItem reports whether any exporter list contains an empty (null) item.
func (ex *ExportersConfig) hasEmptyItem() bool {
	for _, e := range ex.HTTPExporters {
		if e == nil {
			return true
		}
	}
	for _, e := range ex.FileExporters {
		if e == nil {
			return true
		}
	}
	for _, e := range ex.ExecExporters {
		if e == nil {
			return true
		}
	}
	for _, e := range ex.ExecCachedExporters {
		if e == nil {
			return true
		}
	}
	return false
}
