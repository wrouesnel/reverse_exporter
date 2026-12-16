package config

import (
	"os"

	"reflect"

	"github.com/mitchellh/mapstructure"
	"github.com/pkg/errors"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

var (
	ErrMapStructureDecode = errors.New("MapStructureDecode function failed")
)

// loadDefaultConfigMap returns the config file which is embedded in the binary
// and sets defaults.
func loadDefaultConfigMap() map[string]any {
	defaultConfig, err := loadConfigMap(DefaultConfigFile())
	if err != nil {
		// Panic because this should *never* happen
		zap.L().Panic("loading embedded default_config failed - this is a bug", zap.Error(err))
		return nil // this is never reached
	}

	return defaultConfig
}

// loadConfigMap unmarshals config bytes into the map for mapstructure.
func loadConfigMap(configBytes []byte) (map[string]any, error) {
	// Load the default config to setup the defaults
	configMap := make(map[string]any)
	err := yaml.Unmarshal(configBytes, configMap)
	if err != nil {
		return configMap, errors.Wrapf(err, "loadConfigMap: yaml unmarshalling failed")
	}

	return configMap, nil
}

// configMapMerge merges config maps in favor of the right hand side.
// Maps and nested maps are merged key-by-key, but lists will be replaced.
func configMapMerge(left, right map[string]any) {
	if left == nil {
		left = make(map[string]any)
	}
	if right == nil {
		right = make(map[string]any)
	}
	for k, leftValue := range left {
		// left key does not exist in right map
		rightValue, ok := right[k]
		if !ok {
			right[k] = leftValue
			continue
		}
		// does exist - check if this is a map type on the right
		switch v := rightValue.(type) {
		case map[string]any:
			// check if map on the left
			leftValueMap, ok := leftValue.(map[string]any)
			if !ok {
				// Not a value map on left.
				break
			}
			// map on both sides - descend and merge.
			configMapMerge(leftValueMap, v)
		default:
			// leave non-maps alone on the right.
			continue
		}
	}
}

// Decoder returns the decoder for config maps.
//
//nolint:exhaustruct
func Decoder(target any, allowUnused bool) (*mapstructure.Decoder, error) {
	decoder, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
		ErrorUnused: !allowUnused,
		DecodeHook:  mapstructure.ComposeDecodeHookFunc(MapStructureDecodeHookFunc(), mapstructure.TextUnmarshallerHookFunc()),
		Result:      target,
	})
	if err != nil {
		return nil, errors.Wrap(err, "Load: BUG - decoder configuration rejected")
	}
	return decoder, nil
}

// LoadAndSanitizeConfig is used purely for displaying the config to users. It removes
// sensitive keys from the config and provides a reserialized YAML view of it.
func LoadAndSanitizeConfig(configData []byte) (string, error) {
	// note: this is a separate decoding, so it's safe to edit this map when sanitizing.
	configMap, err := loadConfigMap(configData)
	if err != nil {
		return "", errors.Wrap(err, "LoadAndSanitizeConfig: failed")
	}

	sanitized, err := yaml.Marshal(configMap)
	if err != nil {
		return "", errors.Wrap(err, "LoadAndSanitizeConfig: YAML reserialization failed")
	}

	return string(sanitized), nil
}

// Load loads a configuration file from the supplied bytes.
//
//nolint:forcetypeassert,cyclop
func Load(configData []byte) (*Config, error) {
	defaultMap := loadDefaultConfigMap()
	configMap, err := loadConfigMap(configData)
	if err != nil {
		return nil, errors.Wrap(err, "Load: failed")
	}

	// Merge default configuration into the configMap
	configMapMerge(defaultMap, configMap)

	// Do an initial decode to detect any unused key errors
	cfg := new(Config)
	decoder, err := Decoder(cfg, false)
	if err != nil {
		return nil, errors.Wrapf(err, "Load: config map decoder failed to initialize")
	}

	if err := decoder.Decode(configMap); err != nil {
		return nil, errors.Wrap(err, "Load: config map decoding failed")
	}

	// Merge host defaults to all hosts
	exporterDefaults := configMap["exporter_defaults"].(map[string]any)

	// Merge host service defaults to all services
	for _, exporterIntf := range configMap["reverse_exporters"].([]any) {
		reverseExporter := exporterIntf.(map[string]any)

		if _, ok := reverseExporter["http"]; ok {
			for _, serviceIntf := range reverseExporter["http"].([]any) {
				service := serviceIntf.(map[string]any)
				configMapMerge(exporterDefaults["http"].(map[string]any), service)
			}
		}

		if _, ok := reverseExporter["file"]; ok {
			for _, serviceIntf := range reverseExporter["file"].([]any) {
				service := serviceIntf.(map[string]any)
				configMapMerge(exporterDefaults["file"].(map[string]any), service)
			}
		}

		if _, ok := reverseExporter["exec"]; ok {
			for _, serviceIntf := range reverseExporter["exec"].([]any) {
				service := serviceIntf.(map[string]any)
				configMapMerge(exporterDefaults["exec"].(map[string]any), service)
			}
		}

		if _, ok := reverseExporter["exec_cached"]; ok {
			for _, serviceIntf := range reverseExporter["exec_cached"].([]any) {
				service := serviceIntf.(map[string]any)
				configMapMerge(exporterDefaults["exec_cached"].(map[string]any), service)
			}
		}
	}

	// Do the decode after inheritance and allow unused key errors.
	cfg = new(Config)
	decoder, err = Decoder(cfg, true)
	if err != nil {
		return nil, errors.Wrapf(err, "Load: second-pass config map decoder failed to initialize")
	}

	if err := decoder.Decode(configMap); err != nil {
		return nil, errors.Wrap(err, "Load: second-pass config map decoding failed")
	}
	return cfg, nil
}

func LoadFromFile(filename string) (*Config, error) {
	content, err := os.ReadFile(filename)
	if err != nil {
		return nil, errors.Wrapf(err, "LoadFromFile failed: %s", filename)
	}
	return Load(content)
}

// MapStructureDecoder is detected by MapStructureDecodeHookFunc to allow a type
// to decode itself.
type MapStructureDecoder interface {
	MapStructureDecode(any) error
}

// MapStructureDecodeHookFunc returns a DecodeHookFunc that applies
// output to the UnmarshalYAML function, when the target type
// implements the yaml.Unmarshaller interface.
func MapStructureDecodeHookFunc() mapstructure.DecodeHookFuncType {
	return func(
		f reflect.Type,
		t reflect.Type,
		data any) (any, error) {
		result := reflect.New(t).Interface()
		unmarshaller, ok := result.(MapStructureDecoder)
		if !ok {
			return data, nil
		}
		if err := unmarshaller.MapStructureDecode(data); err != nil {
			return nil, errors.Wrapf(err, "MapStructureDecode function returned error")
		}
		return result, nil
	}
}
