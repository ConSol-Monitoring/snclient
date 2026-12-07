package snclient

import (
	"fmt"
	"regexp"

	"github.com/consol-monitoring/snclient/pkg/convert"
	"github.com/consol-monitoring/snclient/pkg/utils"
)

type ConfigType int

const (
	TypeString ConfigType = iota
	TypeBool
	TypeDuration
)

type KeySchema struct {
	Type ConfigType
}

type ConfigSchema struct {
	Sections map[string]map[string]KeySchema
}

var (
	// "0" and "1" stay plain numbers: existing configs use them as bools
	// but also as counts, so they must never be rejected.
	rePlainNum = regexp.MustCompile(`^[01]$`)
	reDuration = regexp.MustCompile(`^[-+]?\d*\.?\d+(ms|s|m|h|d|w|y)$`)
)

// inferKeySchema derives the type of a key from its default value. Bools are
// read with GetBool, durations with GetDuration. Plain numbers are ambiguous
// (seconds, counts or 0/1 bools) and stay type-less, so a value can never be
// rejected for them.
func inferKeySchema(val string) KeySchema {
	if !rePlainNum.MatchString(val) {
		if _, err := convert.BoolE(val); err == nil {
			return KeySchema{Type: TypeBool}
		}
	}
	if reDuration.MatchString(val) {
		return KeySchema{Type: TypeDuration}
	}

	return KeySchema{}
}

// newConfigSchema builds the schema from the known defaults. Defaults merge
// into /settings/default, so keys inherited by every section are only
// registered there.
func newConfigSchema() ConfigSchema {
	schema := ConfigSchema{Sections: map[string]map[string]KeySchema{}}
	for section, defaults := range DefaultConfig {
		schema.Sections[section] = make(map[string]KeySchema, len(defaults))
		for key, val := range defaults {
			schema.Sections[section][key] = inferKeySchema(val)
		}
	}
	for section, initConf := range moduleConfigDefaults {
		for _, data := range initConf {
			sectionDefaults, ok := data.(ConfigData)
			if !ok {
				continue
			}
			keys, ok := schema.Sections[section]
			if !ok {
				keys = make(map[string]KeySchema, len(sectionDefaults))
				schema.Sections[section] = keys
			}
			for key, val := range sectionDefaults {
				keys[key] = inferKeySchema(val)
			}
		}
	}
	for _, mod := range AvailableTasks {
		keys := schema.Sections[mod.ConfigKey]
		if keys == nil {
			keys = make(map[string]KeySchema)
			schema.Sections[mod.ConfigKey] = keys
		}
		// the per-section module switch is read with GetBool
		keys[mod.ModuleKey] = KeySchema{Type: TypeBool}
	}

	return schema
}

// checkValue checks one value against the schema of its key.
func (ks KeySchema) checkValue(val string) error {
	if val == "" {
		return nil
	}
	switch ks.Type {
	case TypeBool:
		if _, err := convert.BoolE(val); err != nil {
			return fmt.Errorf("not a bool")
		}
	case TypeDuration:
		if _, err := utils.ExpandDuration(val); err != nil {
			return fmt.Errorf("not a duration")
		}
	default:
	}

	return nil
}

// validateTypes runs the static type validation over the fully merged config.
func (snc *Agent) validateTypes(conf *Config) {
	_, err := newConfigSchema().CheckTypes(conf)
	if err == nil {
		return
	}
	// the schema is inferred from defaults shipped with this binary, so a
	// value the admin wrote cannot break an existing setup: warn only
	log.Warnf("config type check: %s", err.Error())
}

// CheckTypes validates every known key of the parsed config against the schema.
// Unknown sections are allowed (forward compatibility). Unknown keys in known
// sections are a warning. A known key with a value that fails its type check
// is an error.
func (schema ConfigSchema) CheckTypes(conf *Config) (warnings []string, err error) {
	for _, name := range conf.SectionNames() {
		keys, known := schema.Sections[name]
		if !known {
			continue
		}
		for _, key := range conf.sections[name].keys {
			keySchema, knownKey := keys[key]
			switch {
			case !knownKey:
				warnings = append(warnings, fmt.Sprintf("%s: unknown key %s", name, key))
			default:
				val, _ := conf.sections[name].data[key]
				if err = keySchema.checkValue(val); err != nil {
					err = fmt.Errorf("%s: %s: %s", name, key, err.Error())

					return warnings, err
				}
			}
		}
	}

	return warnings, nil
}
