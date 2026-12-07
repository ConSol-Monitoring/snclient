package snclient

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const remotePolicySection = "/settings/remote config policy"

type remotePolicy struct {
	allow    []*regexp.Regexp
	deny     []*regexp.Regexp
	hasAllow bool
}

func compilePolicyList(val string) (list []*regexp.Regexp, err error) {
	for pat := range strings.SplitSeq(val, ",") {
		pat = strings.TrimSpace(pat)
		if pat == "" {
			continue
		}
		re, err := regexp.Compile("(?is)^" + strings.ReplaceAll(regexp.QuoteMeta(pat), `\*`, ".*") + "$")
		if err != nil {
			return nil, fmt.Errorf("invalid pattern %q: %s", pat, err.Error())
		}
		list = append(list, re)
	}

	return list, nil
}

// newRemotePolicy reads the attribute policy from the (trusted) local config.
// hasPolicy is false if neither allow nor deny is set.
func newRemotePolicy(conf *Config) (policy *remotePolicy, hasPolicy bool, err error) {
	policy = &remotePolicy{}
	section := conf.Section(remotePolicySection)
	allow, hasAllow := section.GetString("allow")
	deny, hasDeny := section.GetString("deny")
	policy.hasAllow = hasAllow
	if policy.allow, err = compilePolicyList(allow); err != nil {
		return nil, false, fmt.Errorf("%s allow: %s", remotePolicySection, err.Error())
	}
	if policy.deny, err = compilePolicyList(deny); err != nil {
		return nil, false, fmt.Errorf("%s deny: %s", remotePolicySection, err.Error())
	}

	return policy, hasAllow || hasDeny, nil
}

func (p *remotePolicy) permits(section, key string) bool {
	name := section + ":" + key
	for _, re := range p.deny {
		if re.MatchString(name) {
			return false
		}
	}
	if !p.hasAllow {
		return true
	}
	for _, re := range p.allow {
		if re.MatchString(name) {
			return true
		}
	}

	return false
}

// checkINI parses the ini text without resolving includes and checks every assignment.
func (p *remotePolicy) checkINI(source, data string) error {
	scratch := NewConfig(false)
	if err := scratch.ParseINI(data, source, nil); err != nil {
		return err
	}
	for _, name := range scratch.SectionNames() {
		if strings.HasPrefix(name, "/includes") || name == remotePolicySection {
			return fmt.Errorf("%s: section %s is not allowed in remote config", source, name)
		}
		for _, key := range scratch.sections[name].keys {
			if !p.permits(name, key) {
				return fmt.Errorf("%s: remote config policy denies %s:%s", source, name, key)
			}
		}
	}

	return nil
}

// opampConfigFiles returns the active pushed *.ini files in load order.
func opampConfigFiles(dir string) []string {
	files, _ := filepath.Glob(filepath.Join(dir, "*.ini"))
	sort.Strings(files)

	return files
}

// readOpAMPConfig adds the pushed config files if the OpAMPClient module is enabled locally.
func (snc *Agent) readOpAMPConfig(config *Config) error {
	if enabled, _ := config.Section("/modules").GetString("OpAMPClient"); !strings.EqualFold(enabled, "enabled") {
		return nil
	}
	files := opampConfigFiles(opampConfigDir(config))
	if len(files) == 0 {
		return nil
	}
	policy, ok, err := newRemotePolicy(config)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("pushed config requires a local [%s] policy", remotePolicySection)
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return fmt.Errorf("reading %s: %s", file, err.Error())
		}
		if err := policy.checkINI(filepath.Base(file), string(data)); err != nil {
			return err
		}
		if err := config.ParseINIFile(file, snc); err != nil {
			return err
		}
	}

	return nil
}
