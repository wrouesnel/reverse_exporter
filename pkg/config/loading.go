package config

import (
	"os"

	"github.com/mitchellh/mapstructure"
	"github.com/pkg/errors"
	"gopkg.in/yaml.v3"
)

// loadConfigMap unmarshals config bytes into the map for mapstructure.
func loadConfigMap(configBytes []byte) (map[string]any, error) {
	configMap := make(map[string]any)
	if err := yaml.Unmarshal(configBytes, configMap); err != nil {
		return configMap, errors.Wrapf(err, "yaml unmarshalling failed")
	}
	return configMap, nil
}

// configMapMerge merges left into right, in favour of right. Maps and nested maps
// are merged key by key; lists and other values on the right are kept. right
// must not be nil.
func configMapMerge(left, right map[string]any) {
	for k, leftValue := range left {
		rightValue, found := right[k]
		if !found {
			right[k] = leftValue
			continue
		}
		// Descend only where both sides are maps.
		rightMap, rightIsMap := rightValue.(map[string]any)
		leftMap, leftIsMap := leftValue.(map[string]any)
		if rightIsMap && leftIsMap {
			configMapMerge(leftMap, rightMap)
		}
	}
}

// mergeExporterDefaults merges exporter_defaults into every exporter of every
// endpoint. Parts of the map with the wrong shape are skipped: decoding reports them.
func mergeExporterDefaults(configMap map[string]any) {
	exporterDefaults, _ := configMap["exporter_defaults"].(map[string]any)
	reverseExporters, _ := configMap["reverse_exporters"].([]any)
	for _, reverseExporterIntf := range reverseExporters {
		reverseExporter, _ := reverseExporterIntf.(map[string]any)
		exporters, _ := reverseExporter["exporters"].(map[string]any)
		for exporterType, servicesIntf := range exporters {
			defaults, _ := exporterDefaults[exporterType].(map[string]any)
			services, _ := servicesIntf.([]any)
			for _, serviceIntf := range services {
				if service, ok := serviceIntf.(map[string]any); ok {
					configMapMerge(defaults, service)
				}
			}
		}
	}
}

// decode decodes a config map into target (a pointer), rejecting unknown keys.
//
//nolint:exhaustruct
func decode(configMap map[string]any, target any) error {
	decoder, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
		ErrorUnused: true,
		DecodeHook:  mapstructure.TextUnmarshallerHookFunc(),
		Result:      target,
	})
	if err == nil {
		err = decoder.Decode(configMap)
	}
	return errors.Wrap(err, "config map decoding failed")
}

// Load loads a configuration file from the supplied bytes. The embedded default
// configuration fills in anything the file doesn't set.
func Load(configData []byte) (*Config, error) {
	defaultMap, err := loadConfigMap(DefaultConfigFile())
	if err != nil {
		return nil, errors.Wrap(err, "BUG: embedded default configuration is invalid")
	}
	configMap, err := loadConfigMap(configData)
	if err != nil {
		return nil, errors.Wrap(err, "Load: failed")
	}

	configMapMerge(defaultMap, configMap)
	mergeExporterDefaults(configMap)

	cfg := new(Config)
	if err := decode(configMap, cfg); err != nil {
		return nil, errors.Wrap(err, "Load: failed")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// LoadFromFile loads a configuration file from disk.
func LoadFromFile(filename string) (*Config, error) {
	content, err := os.ReadFile(filename)
	if err != nil {
		return nil, errors.Wrapf(err, "LoadFromFile failed: %s", filename)
	}
	return Load(content)
}
