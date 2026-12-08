package snclient

import (
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strconv"

	"github.com/consol-monitoring/snclient/pkg/convert"
	"github.com/consol-monitoring/snclient/pkg/humanize"
	"github.com/consol-monitoring/snclient/pkg/utils"
)

// ConfigType is the declared type of a config key.
type ConfigType int

const (
	TypeString ConfigType = iota
	TypeBool
	TypeInt
	TypeDuration
	TypeBytes
	TypeRegexp
	TypeStringList
	TypeURL
)

// TypedKey is a default value with its declared type.
type TypedKey struct {
	Value string
	Type  ConfigType
}

// TypedConfigData is a nested default config whose entries carry their type.
type TypedConfigData map[string]TypedKey

func (d TypedConfigData) Merge(other TypedConfigData) {
	for key, val := range other {
		if _, ok := d[key]; !ok {
			d[key] = val
		}
	}
}

// data returns the plain string values.
func (d TypedConfigData) data() ConfigData {
	out := make(ConfigData, len(d))
	for key, val := range d {
		out[key] = val.Value
	}

	return out
}

// checkValue validates a raw value against its declared type.
func checkValue(typ ConfigType, val string) error {
	if val == "" {
		return nil
	}
	switch typ {
	case TypeBool:
		if _, err := convert.BoolE(val); err != nil {
			return fmt.Errorf("not a bool")
		}
	case TypeInt:
		if _, err := strconv.ParseInt(val, 10, 64); err != nil {
			return fmt.Errorf("not an int")
		}
	case TypeDuration:
		if _, err := utils.ExpandDuration(val); err != nil {
			return fmt.Errorf("not a duration")
		}
	case TypeBytes:
		if _, err := humanize.ParseBytes(val); err != nil {
			return fmt.Errorf("not a size")
		}
	case TypeRegexp:
		if _, err := regexp.Compile(val); err != nil {
			return fmt.Errorf("not a regexp")
		}
	case TypeURL:
		u, err := url.Parse(val)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "file") {
			return fmt.Errorf("not a url (file, http or https)")
		}
	default:
		// TypeString and TypeStringList have no validation
	}

	return nil
}

// userKeyTypes declares the type of user-defined keys in a section. The
// updates channel section maps channel names (any name) to update urls.
var userKeyTypes = map[string]ConfigType{
	"/settings/updates/channel": TypeURL,
}

// knownSection reports whether the section has its own declared defaults.
// Unknown sections are allowed (forward compatibility); unknown keys in a
// known section are a warning.
func knownSection(section string) bool {
	if _, ok := DefaultConfig[section]; ok {
		return true
	}

	_, ok := moduleConfigDefaults[section]

	return ok
}

// defaultType resolves the declared type of a key in a section from the
// nested typed defaults. It follows the same inheritance the values use:
// the section's own defaults (including the dynamic sections registered by
// modules), then the sibling default section, then the parent sections,
// finally /settings/default. A key without a declared type is untyped.
func defaultType(section, key string) (ConfigType, bool) {
	if inits, ok := moduleConfigDefaults[section]; ok {
		for _, entry := range inits {
			switch def := entry.(type) {
			case TypedConfigData:
				if typed, found := def[key]; found {
					return typed.Type, true
				}
			case string:
				if typ, found := staticType(def, key); found {
					return typ, true
				}
			}
		}
	}
	if moduleSwitchKeys[section+":"+key] {
		return TypeBool, true
	}

	return staticType(section, key)
}

// staticType resolves a type from the static default config by walking the
// section hierarchy like the value lookup does.
func staticType(section, key string) (ConfigType, bool) {
	for section != "" && section != "/" {
		if keys, ok := DefaultConfig[section]; ok {
			if typed, found := keys[key]; found {
				return typed.Type, true
			}
		}
		base := path.Base(section)
		if base == "default" {
			section = path.Dir(section)

			continue
		}
		folder := path.Dir(section)
		if folder == "/" || folder == "." {
			break
		}
		section = folder + "/default"
	}

	return 0, false
}

// validateConfigTypes checks every value that has a declared type in the
// nested defaults. A typed value that fails its type check is an error. An
// unknown key in a known section is a warning. Unknown sections are allowed
// (forward compatibility). Values set by defaults carry no file and line.
func validateConfigTypes(conf *Config) (warnings []string, err error) {
	for _, name := range conf.SectionNames() {
		section := conf.sections[name]
		known := knownSection(name)
		for _, key := range section.keys {
			prefix := section.sourcePrefix(key)
			typ, typed := defaultType(name, key)
			if !typed {
				// user-defined keys (update channel names) use the
				// section's declared value type instead of a warning
				if utyp, ok := userKeyTypes[name]; ok {
					typ, typed = utyp, true
				}
			}
			if !typed {
				if known {
					warnings = append(warnings, fmt.Sprintf("%s%s: unknown key %s", prefix, name, key))
				}

				continue
			}
			// validate the macro-resolved value, the same one the getters read
			if val, ok := section.GetString(key); ok {
				if verr := checkValue(typ, val); verr != nil {
					return warnings, fmt.Errorf("%s%s: %s: %w", prefix, name, key, verr)
				}
			}
		}
	}

	return warnings, nil
}

// sourcePrefix returns a "file:line: " prefix for a key set from a config
// file. Keys set by defaults have no location and get an empty prefix.
func (cs *ConfigSection) sourcePrefix(key string) string {
	if file, line, ok := cs.Source(key); ok {
		return fmt.Sprintf("%s:%d: ", file, line)
	}

	return ""
}
