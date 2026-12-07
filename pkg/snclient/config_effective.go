package snclient

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// ConfigSource is one parsed config file with the sha256 of its exact bytes.
type ConfigSource struct {
	Source string `json:"source"`
	SHA256 string `json:"sha256"`
}

var (
	effectiveSecretKey = regexp.MustCompile(`(?i)password|secret|token|(^|[^a-z])key($|[^a-z])`)
	effectiveSkipKey   = regexp.MustCompile(`(?i)^(host ?name|agent ?id)$`)
	effectiveSkipSect  = regexp.MustCompile(`^(/includes|/settings/external scripts)(/|$)`)
	effectiveURLCreds  = regexp.MustCompile(`://[^/\s]*@|[?&](token|key|secret|password)=`)
)

// EffectiveINI renders the redacted canonical INI used for the config hash.
// Values are taken before macro expansion. Command definitions and
// credential bearing values are omitted.
func (config *Config) EffectiveINI() []byte {
	var out strings.Builder
	names := config.SectionNames()
	sort.Strings(names)
	for _, name := range names {
		if effectiveSkipSect.MatchString(name) {
			continue
		}
		section := config.sections[name]
		keys := append([]string(nil), section.keys...)
		sort.Strings(keys)
		lines := []string{}
		for _, key := range keys {
			val := section.data[key]
			switch {
			case effectiveSkipKey.MatchString(key), effectiveURLCreds.MatchString(val):
				continue
			case effectiveSecretKey.MatchString(key):
				val = "<redacted>"
			}
			val = strings.NewReplacer("\\", "\\\\", "\r", "\\r", "\n", "\\n").Replace(val)
			lines = append(lines, fmt.Sprintf("%s = %s\n", key, val))
		}
		if len(lines) > 0 {
			out.WriteString("[" + name + "]\n" + strings.Join(lines, ""))
		}
	}

	return []byte(out.String())
}

// ConfigHash returns the lowercase sha256 of the effective ini.
func (rs *AgentRunSet) ConfigHash() string {
	sum := sha256.Sum256(rs.effectiveINI)

	return hex.EncodeToString(sum[:])
}
