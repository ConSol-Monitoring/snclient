package snclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/consol-monitoring/snclient/pkg/convert"
	"github.com/consol-monitoring/snclient/pkg/humanize"
	"github.com/consol-monitoring/snclient/pkg/utils"
)

const POWERSHELL = "powershell.exe -nologo -noprofile -WindowStyle hidden -NonInteractive -ExecutionPolicy Bypass"

const (
	// DefaultPassword sets default password, login with default password is not
	// possible. It needs to be changed in the ini file.
	DefaultPassword = "CHANGEME"

	// DefaultNastyCharacters set the list of nasty characters which are not allowed
	DefaultNastyCharacters = "$|`&><'\"\\[]{};\n\r"

	// SystemCmdNastyCharacters is a list of nasty characters which are not allowed in host names, ex.: in check_ping
	SystemCmdNastyCharacters = "$|`&><'\"\\{};\n\r"

	// CacheFileMOde sets the mode to create cache folder
	CacheFileMode = 0o750
)

var DefaultConfig = map[string]TypedConfigData{
	"/modules": {
		"OpAMPClient":            TypedKey{"disabled", TypeBool},
		"Logrotate":              TypedKey{"enabled", TypeBool},
		"ProcessMemoryWatcher":   TypedKey{"enabled", TypeBool},
		"CheckSystem":            TypedKey{"enabled", TypeBool},
		"CheckSystemUnix":        TypedKey{"enabled", TypeBool},
		"CheckAlias":             TypedKey{"enabled", TypeBool},
		"CheckMulti":             TypedKey{"enabled", TypeBool},
		"CheckExternalScripts":   TypedKey{"disabled", TypeBool},
		"CheckDisk":              TypedKey{"enabled", TypeBool},
		"CheckDriveIO":           TypedKey{"enabled", TypeBool},
		"CheckSwapIO":            TypedKey{"enabled", TypeBool},
		"CheckWMI":               TypedKey{"disabled", TypeBool},
		"CheckLogFile":           TypedKey{"disabled", TypeBool},
		"CheckBuiltinPlugins":    TypedKey{"disabled", TypeBool},
		"NRPEServer":             TypedKey{"disabled", TypeBool},
		"WEBServer":              TypedKey{"enabled", TypeBool},
		"WEBAdminServer":         TypedKey{"disabled", TypeBool},
		"PrometheusServer":       TypedKey{"disabled", TypeBool},
		"NodeExporterServer":     TypedKey{"disabled", TypeBool},
		"WindowsExporterServer":  TypedKey{"disabled", TypeBool},
		"ExporterExporterServer": TypedKey{"disabled", TypeBool},
		"ManagedExporterServer":  TypedKey{"disabled", TypeBool},
		"Updates":                TypedKey{"enabled", TypeBool},
	},
	"/settings/default": {
		"nasty characters":         TypedKey{DefaultNastyCharacters, TypeString},
		"allow control characters": TypedKey{"false", TypeBool},
	},
	"/settings/wmi": {
		// number of WMI queries that may run in parallel; <= 1 uses the default client
		"worker pool": TypedKey{"3", TypeInt},
	},
	"/settings/updates": {
		"channel": TypedKey{"stable", TypeString},
	},
	"/settings/updates/channel": {
		"stable": TypedKey{"https://api.github.com/repos/ConSol-monitoring/snclient/releases", TypeURL},
		"dev":    TypedKey{"https://api.github.com/repos/ConSol-monitoring/snclient/actions/artifacts", TypeURL},
	},
	"/settings/check/files": {
		"max files limit": TypedKey{fmt.Sprintf("%d", CheckFilesMaxFilesLimit), TypeInt},
	},
	"/settings/check/logfile": {
		"max lines per file limit": TypedKey{fmt.Sprintf("%d", maxLinesPerFileMax), TypeInt},
		"allowed pattern":          TypedKey{"", TypeStringList},
	},
	"/settings/check/multi": {
		"max checks": TypedKey{fmt.Sprintf("%d", defaultMaxChecks), TypeInt},
	},
	"/settings/builtin plugins/default": {
		"disabled": TypedKey{"false", TypeBool},
	},
	"/settings/external scripts/alias/default": {
		"ignore perfdata": TypedKey{"false", TypeBool},
		"command":         TypedKey{"", TypeString},
	},
	"/settings/external scripts/scripts/default": {
		"ignore perfdata": TypedKey{"false", TypeBool},
		"command":         TypedKey{"", TypeString},
	},
	"/settings/log": {
		"level":     TypedKey{"info", TypeString},
		"file name": TypedKey{"", TypeString},
	},
	"/settings/system/default": {},
	"/settings/external scripts": {
		"timeout":                  TypedKey{"60", TypeDuration},
		"script root":              TypedKey{"${scripts}", TypeString}, // root path of all scripts
		"script path":              TypedKey{"", TypeString},           // load scripts from this folder automatically
		"allow arguments":          TypedKey{"false", TypeBool},
		"allow nasty characters":   TypedKey{"false", TypeBool},
		"allow control characters": TypedKey{"false", TypeBool},
		"ignore perfdata":          TypedKey{"false", TypeBool},
	},
	"/settings/external scripts/wrappings": {
		"bat": TypedKey{`${script root}\%SCRIPT% %ARGS%`, TypeString},
		"ps1": TypedKey{`cmd /c echo ` +
			`If (-Not (Test-Path "${script root}\%SCRIPT%") ) ` +
			`{ Write-Host "UNKNOWN: Script ` + "`\"%SCRIPT%`\" not found.\"; exit(3) }; " +
			`${script root}\%SCRIPT% $ARGS$; ` +
			`exit($lastexitcode) | ` + POWERSHELL + ` -command -`, TypeString},
		"vbs": TypedKey{`cscript.exe //T:30 //NoLogo "${script root}\%SCRIPT%" %ARGS%`, TypeString},
	},
}

var DefaultListenTCPConfig = TypedConfigData{
	"allowed hosts":       TypedKey{"127.0.0.1, [::1]", TypeStringList},
	"bind to":             TypedKey{"", TypeString},
	"cache allowed hosts": TypedKey{"1", TypeBool},
	"certificate":         TypedKey{"${certificate-path}/server.crt", TypeString},
	"certificate key":     TypedKey{"${certificate-path}/server.key", TypeString},
	"timeout":             TypedKey{"30", TypeDuration},
	"use ssl":             TypedKey{"0", TypeBool},
}

var DefaultListenHTTPConfig = TypedConfigData{
	"password":         TypedKey{DefaultPassword, TypeString},
	"require password": TypedKey{"true", TypeBool},
	"use hsts header":  TypedKey{"false", TypeBool},
}

var DefaultHTTPClientConfig = TypedConfigData{
	"insecure":            TypedKey{"false", TypeBool},
	"tls min version":     TypedKey{"tls1.2", TypeString},
	"request timeout":     TypedKey{"60", TypeInt},
	"username":            TypedKey{"", TypeString},
	"password":            TypedKey{"", TypeString},
	"client certificates": TypedKey{"", TypeStringList},
}

func init() {
	// HTTP inherits TCP defaults
	DefaultListenHTTPConfig.Merge(DefaultListenTCPConfig)
	defaultSettings := DefaultConfig["/settings/default"]
	defaultSettings.Merge(DefaultListenHTTPConfig)
	defaultSettings.Merge(DefaultHTTPClientConfig)
	systemSettings := DefaultConfig["/settings/system/default"]
	systemSettings.Merge(DefaultSystemTaskConfig)
}

type ConfigFiles []string

// String returns the config files list as string.
func (c *ConfigFiles) String() string {
	return fmt.Sprintf("%s", *c)
}

// Set appends a config file to the list of config files.
func (c *ConfigFiles) Set(value string) error {
	// check if the file exists but skip errors for file globs
	_, err := os.Stat(value)
	if err != nil && !strings.ContainsAny(value, "?*") {
		return fmt.Errorf("failed to read config file: %s", err.Error())
	}

	*c = append(*c, value)

	return nil
}

// Config contains the merged config over all config files.
type Config struct {
	sections        map[string]*ConfigSection
	alreadyIncluded map[string]string
	recursive       bool // read includes as they appear in the config
	sources         []ConfigSource
	defaultMacros   *map[string]string
}

func NewConfig(recursive bool) *Config {
	conf := &Config{
		sections:        make(map[string]*ConfigSection, 0),
		alreadyIncluded: make(map[string]string, 0),
		recursive:       recursive,
	}

	return conf
}

func (config *Config) ToString() string {
	sortedSections := config.SectionNamesSorted()

	data := ""
	for _, name := range sortedSections {
		section := strings.TrimSpace(config.Section(name).String())
		data += section
		data += "\n\n\n"
	}

	// keep windows newlines in the ini file
	if runtime.GOOS == "windows" {
		data = strings.ReplaceAll(data, "\n", "\r\n")
	}

	return data
}

func (config *Config) WriteINI(iniPath string) error {
	// only update file if content has changed
	configData := strings.TrimSpace(config.ToString())
	currentData, err := os.ReadFile(iniPath)
	if err == nil {
		// file exists and was readable
		currentData = bytes.TrimSpace(currentData)
		if string(currentData) == configData {
			return nil
		}
	}

	file, err := os.Create(iniPath)
	if err != nil {
		return fmt.Errorf("failed to write ini %s: %s", iniPath, err.Error())
	}

	_, err = file.WriteString(configData)
	if err != nil {
		LogDebug(file.Close())

		return fmt.Errorf("failed to write ini %s: %s", iniPath, err.Error())
	}

	err = file.Close()
	if err != nil {
		return fmt.Errorf("failed to write ini %s: %s", iniPath, err.Error())
	}

	return nil
}

// ReadINI opens the config file and reads all key value pairs, separated through = and commented out with ";" and "#".
func (config *Config) ReadINI(iniPath string, snc *Agent) error {
	if prev, ok := config.alreadyIncluded[iniPath]; ok {
		return fmt.Errorf("duplicate config file found: %s, already included from %s", iniPath, prev)
	}
	config.alreadyIncluded[iniPath] = "commandline args"
	log.Tracef("stat config path: %s", iniPath)
	fileStat, err := os.Stat(iniPath)
	if err != nil {
		return fmt.Errorf("%s: %s", iniPath, err.Error())
	}

	if !fileStat.IsDir() {
		return config.ParseINIFile(iniPath, snc)
	}

	// read sub folder
	log.Debugf("recursing into config folder: %s", iniPath)
	err = filepath.WalkDir(iniPath, func(path string, dir fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("%s: %s", path, err.Error())
		}
		if dir.IsDir() {
			return nil
		}
		if match, _ := filepath.Match(`*.ini`, dir.Name()); !match {
			return nil
		}

		return config.ReadINI(path, snc)
	})
	if err != nil {
		return fmt.Errorf("%s: %s", iniPath, err.Error())
	}

	return nil
}

// ParseINIFile reads ini style configuration from file path.
func (config *Config) ParseINIFile(iniPath string, snc *Agent) error {
	log.Debugf("reading config: %s", iniPath)
	data, err := os.ReadFile(iniPath)
	if err != nil {
		return fmt.Errorf("%s: %s", iniPath, err.Error())
	}
	sum := sha256.Sum256(data)
	config.sources = append(config.sources, ConfigSource{Source: redactURLPassword(iniPath), SHA256: hex.EncodeToString(sum[:])})
	err = config.ParseINI(string(data), iniPath, snc)
	if err != nil {
		return fmt.Errorf("config error in file %s: %s", iniPath, err.Error())
	}

	return nil
}

// ParseINI reads ini style configuration and updates config object.
// it returns the first error found but still reads the hole file
func (config *Config) ParseINI(configData, iniPath string, snc *Agent) error {
	parseErrors := []error{}
	var currentSection *ConfigSection
	currentComments := make([]string, 0)

	// trim UTF-8 BOM from start of file
	configData = strings.TrimPrefix(configData, "\xEF\xBB\xBF")

	lines := strings.Split(configData, "\n")

	// trim empty elements from the end
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}

	for lineIndex := 0; lineIndex < len(lines); lineIndex++ {
		lineNr := lineIndex + 1
		line := strings.TrimSpace(lines[lineIndex])
		if line == "" || line[0] == ';' || line[0] == '#' {
			currentComments = append(currentComments, line)

			continue
		}

		// start of a new section
		if line[0] == '[' { //nolint:nestif // it is what it is...
			// new section started, check if previous was a include section. If so, do the include
			if config.recursive && currentSection != nil {
				err := config.parseIncludeSection(currentSection, iniPath, snc)
				if err != nil {
					parseErrors = append(parseErrors, fmt.Errorf("config error in %s:%d: %s", iniPath, lineNr, err.Error()))
				}
			}
			// append comments to previous section unless they cuddle next section without newlines
			if currentSection != nil && len(currentComments) > 0 {
				// search comments (in reverse) for the first empty line and split those onto the next section
				for i := range slices.Backward(currentComments) {
					if currentComments[i] == "" {
						currentSection.comments["_END"] = currentComments[:i]
						currentComments = currentComments[i:]

						break
					}
				}
			}
			currentBlock := strings.TrimSuffix(strings.TrimPrefix(line, "["), "]")
			currentSection = config.Section(currentBlock)
			if len(currentComments) > 0 {
				currentSection.comments["_BEGIN"] = currentComments
				currentComments = make([]string, 0)
			}

			continue
		}

		if currentSection == nil {
			parseErrors = append(parseErrors, fmt.Errorf("parse error in %s:%d: found key=value pair outside of ini block", iniPath, lineNr))

			continue
		}

		// parse key and value
		val := strings.SplitN(line, "=", 2)

		if len(val) < 2 {
			parseErrors = append(parseErrors, fmt.Errorf("parse error in %s:%d: found key without '='", iniPath, lineNr))

			continue
		}
		val[0] = strings.TrimSpace(val[0])

		// Require whitespace before continuation to preserve trailing Windows path separators.
		for strings.HasSuffix(val[1], " \\") || strings.HasSuffix(val[1], "\t\\") {
			if lineIndex+1 == len(lines) || strings.TrimSpace(lines[lineIndex+1]) == "" {
				parseErrors = append(parseErrors, fmt.Errorf("config error in %s:%d: unfinished line continuation", iniPath, lineNr))

				break
			}
			lineIndex++
			val[1] = strings.TrimSpace(strings.TrimSuffix(val[1], "\\")) + " " + strings.TrimSpace(lines[lineIndex])
		}
		val[1] = strings.TrimSpace(val[1])

		// silently skip UNKNOWN values which were placeholder in nsclient
		if val[1] == "UNKNOWN" {
			continue
		}

		setErr := currentSection.SetRaw(val[0], val[1])
		if setErr != nil {
			parseErrors = append(parseErrors, fmt.Errorf("config error in %s:%d: %s", iniPath, lineNr, setErr.Error()))
		}
		// remember where this key came from, for typed validation errors.
		// strip a trailing '+' (append syntax) like SetRaw does.
		if key, ok := strings.CutSuffix(val[0], "+"); ok {
			currentSection.recordSource(strings.TrimSpace(key), iniPath, lineNr)
		} else {
			currentSection.recordSource(val[0], iniPath, lineNr)
		}

		if len(currentComments) > 0 {
			currentSection.comments[val[0]] = currentComments
			currentComments = make([]string, 0)
		}

		// recurse directly when in the /includes section to maintain order of settings
		if config.recursive && currentSection.name == "/includes" && setErr == nil {
			value, err := configParseValue(val[1])
			if err != nil {
				parseErrors = append(parseErrors, fmt.Errorf("%s (included in %s:%d)", err.Error(), iniPath, lineNr))

				continue
			}
			if value == "" {
				parseErrors = append(parseErrors, fmt.Errorf("config error in %s:%d: empty include path", iniPath, lineNr))

				continue
			}
			err = config.parseInclude(value, iniPath, currentSection, snc)
			if err != nil {
				parseErrors = append(parseErrors, fmt.Errorf("%s (included in %s:%d)", err.Error(), iniPath, lineNr))

				continue
			}
		}
	}

	if len(currentComments) > 0 {
		if currentSection == nil {
			currentSection = config.Section("")
		}
		currentSection.comments["_END"] = currentComments
	}

	// new section started, check if previous was a include section. If so, do the include
	if config.recursive && currentSection != nil {
		err := config.parseIncludeSection(currentSection, iniPath, snc)
		if err != nil {
			parseErrors = append(parseErrors, fmt.Errorf("config error in %s: %s", iniPath, err.Error()))
		}
	}

	if len(parseErrors) > 0 {
		return parseErrors[0]
	}

	return nil
}

func (config *Config) parseIncludeSection(section *ConfigSection, srcPath string, snc *Agent) error {
	if !strings.HasPrefix(section.name, "/includes/") {
		return nil
	}

	urlStr, ok := section.GetString("url")
	if !ok || urlStr == "" {
		return fmt.Errorf("include section %s has no url set", section.name)
	}

	return config.parseInclude(urlStr, srcPath, section, snc)
}

func (config *Config) parseInclude(inclPath, srcPath string, section *ConfigSection, snc *Agent) error {
	log.Tracef("reading config include: %s", redactURLPassword(inclPath))
	if strings.HasPrefix(inclPath, "http://") || strings.HasPrefix(inclPath, "https://") {
		return config.parseHTTPInclude(inclPath, srcPath, section, snc)
	}
	if !filepath.IsAbs(inclPath) {
		inclPath = filepath.Join(filepath.Dir(srcPath), inclPath)
	}
	matchingPaths, err := filepath.Glob(inclPath)
	if err != nil {
		return fmt.Errorf("malformed include path: %s", err.Error())
	}
	if !strings.ContainsAny(inclPath, "*?") && len(matchingPaths) == 0 {
		return fmt.Errorf("no file matched: %s", inclPath)
	}

	if _, ok := config.alreadyIncluded[inclPath]; ok {
		return nil
	}

	for _, inclFile := range matchingPaths {
		err := config.ReadINI(inclFile, snc)
		if err != nil {
			return fmt.Errorf("loading included %s failed: %s", inclFile, err.Error())
		}
		config.alreadyIncluded[inclFile] = srcPath
	}

	return nil
}

// redactURLPassword removes the password from the userinfo part of a url, i.e user:password@host.com
// It keeps the username so log messages stay usable.
func redactURLPassword(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err == nil {
		if parsed.User == nil {
			return rawURL
		}
		if _, hasPassword := parsed.User.Password(); !hasPassword {
			return rawURL
		}
		parsed.User = url.UserPassword(parsed.User.Username(), "...")

		return parsed.String()
	}

	// url.Parse rejects malformed escapes, so redact the userinfo manually if parsing fails.
	schemeEnd := strings.Index(rawURL, "://")
	if schemeEnd < 0 {
		return rawURL
	}
	authorityStart := schemeEnd + len("://")
	authorityEnd := len(rawURL)
	if idx := strings.IndexAny(rawURL[authorityStart:], "/?#"); idx >= 0 {
		authorityEnd = authorityStart + idx
	}
	atIndex := strings.LastIndex(rawURL[authorityStart:authorityEnd], "@")
	if atIndex < 0 {
		return rawURL
	}
	userinfo := rawURL[authorityStart : authorityStart+atIndex]
	if !strings.Contains(userinfo, ":") {
		return rawURL
	}
	username, _, _ := strings.Cut(userinfo, ":")

	return rawURL[:authorityStart] + username + ":..." + rawURL[authorityStart+atIndex:]
}

func (config *Config) parseHTTPInclude(inclURL, srcPath string, section *ConfigSection, snc *Agent) error {
	sum, err := utils.Sha256Sum(inclURL)
	if err != nil {
		return fmt.Errorf("failed to create temp file: %s", err.Error())
	}

	cacheDir := snc.getCacheFolder()
	err = os.MkdirAll(cacheDir, CacheFileMode)
	if err != nil {
		return fmt.Errorf("failed to create cache folder %s: %s", cacheDir, err.Error())
	}

	cacheFile := filepath.Clean(filepath.Join(cacheDir, fmt.Sprintf("snclient-%s.ini", sum)))
	config.alreadyIncluded[inclURL] = srcPath

	// check if fetch is required (file not found, oneshotmode, ..., reload?)
	fetch := true
	exists := false
	if stat, err2 := os.Lstat(cacheFile); err2 == nil {
		if err = validateHTTPIncludeCacheFile(cacheFile, stat); err != nil {
			return fmt.Errorf("refusing unsafe http include cache file %s: %s", cacheFile, err.Error())
		}
		exists = true
		if snc.Flags.Mode == ModeOneShot {
			fetch = false
		}
		// fetch if file is older than one day
		if stat.ModTime().Before(time.Now().Add(-86400 * time.Second)) {
			fetch = true
		}
	}

	if fetch {
		err = config.fetchHTTPInclude(inclURL, cacheFile, section, snc)
		if err != nil {
			if !exists {
				// fetch failed and no cache file yet is fatal
				return err
			}
			// only log a warning if file already exists and use the old one
			log.Warnf("cannot refresh http include %s: %s", redactURLPassword(inclURL), err.Error())
		}
	}

	err = config.ReadINI(cacheFile, snc)
	if err != nil {
		// if loading the config failed, but we did not refresh the file this run, remove and load fresh
		if !fetch {
			os.Remove(cacheFile)
			_ = config.fetchHTTPInclude(inclURL, cacheFile, section, snc)
			err = config.ReadINI(cacheFile, snc)
		}
		if err != nil {
			return fmt.Errorf("loading included %s (cached as %s) failed: %s", redactURLPassword(inclURL), cacheFile, err.Error())
		}
	}

	return nil
}

func validateHTTPIncludeCacheFile(fileName string, stat os.FileInfo) error {
	if !stat.Mode().IsRegular() {
		return fmt.Errorf("cache file is not a regular file")
	}

	return validateHTTPIncludeCacheFileOwner(fileName, stat)
}

func (config *Config) fetchHTTPInclude(inclURL, cacheFile string, section *ConfigSection, snc *Agent) error {
	if snc == nil || snc.config == nil {
		log.Fatalf("cannot retrieve http include, got no agent")
	}
	log.Debugf("fetching config include from url: %s", redactURLPassword(inclURL))

	httpClientSection := section.Clone()
	if section.name == "/includes" {
		httpClientSection = NewConfigSection(nil, section.name)
	}
	httpClientSection.MergeData(snc.config.Section("/settings/default").data)
	httpClientSection.MergeData(DefaultHTTPClientConfig.data())
	httpOptions, err := snc.buildClientHTTPOptions(httpClientSection)
	if err != nil {
		return err
	}
	resp, err := snc.httpDo(context.TODO(), httpOptions, "GET", inclURL, nil)
	if err != nil {
		return fmt.Errorf("failed to fetch include: %s -> %s", redactURLPassword(inclURL), err.Error())
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to fetch include: %s -> got status: %d", redactURLPassword(inclURL), resp.StatusCode)
	}

	// save ini to cache file
	contents, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to read http response: %s", err.Error())
	}
	// remove password before saving url
	contents = append([]byte(
		fmt.Sprintf("# snclient cached ini file\n# source: %s\n# last updated: %s\n",
			redactURLPassword(resp.Request.URL.String()),
			time.Now().String()),
	),
		contents...)
	err = os.WriteFile(cacheFile, contents, 0o600)
	if err != nil {
		return fmt.Errorf("failed to write cached ini to %s: %s", cacheFile, err.Error())
	}
	log.Debugf("cached ini %s written", cacheFile)

	return nil
}

// Section returns section by name or empty section.
func (config *Config) Section(name string) *ConfigSection {
	// strip square brackets
	if strings.HasPrefix(name, "[") && strings.HasSuffix(name, "]") {
		name = strings.TrimPrefix(name, "[")
		name = strings.TrimSuffix(name, "]")
	}

	if section, ok := config.sections[name]; ok {
		return section
	}

	section := NewConfigSection(config, name)
	config.sections[name] = section

	return section
}

// SectionsByPrefix returns all sections with given prefix as map.
// ex.: SectionsByPrefix("/settings/updates/channel/").
// appending trailing slash will prevent matching the parent section.
func (config *Config) SectionsByPrefix(prefix string) map[string]*ConfigSection {
	list := make(map[string]*ConfigSection, 0)
	for name := range config.sections {
		if strings.HasPrefix(name, prefix) {
			list[name] = config.Section(name)
		}
	}

	return list
}

func (config *Config) getCombine(section, key string) (combine, trim string) {
	switch section {
	case "/settings/check/logfile":
		if key == "allowed pattern" {
			return " , ", ", "
		}
	default:
		if key == "allowed hosts" {
			return " , ", ", "
		}
	}

	return "", ""
}

// parseString parses string from config section.
func configParseString(val string) (string, error) {
	val = strings.TrimSpace(val)

	switch {
	case strings.HasPrefix(val, `"`):
		count := strings.Count(val, `"`)
		switch count {
		case 1:
			return "", fmt.Errorf("unclosed quotes")
		case 2:
			if strings.HasSuffix(val, `"`) {
				val = strings.TrimPrefix(val, `"`)
				val = strings.TrimSuffix(val, `"`)
			}
		}

	case strings.HasPrefix(val, `'`):
		count := strings.Count(val, `'`)
		switch count {
		case 1:
			return "", fmt.Errorf("unclosed quotes")
		case 2:
			if strings.HasSuffix(val, `'`) {
				val = strings.TrimPrefix(val, `'`)
				val = strings.TrimSuffix(val, `'`)
			}
		}
	}

	return val, nil
}

func configParseValue(val string) (string, error) {
	val, err := configParseString(val)
	if err != nil {
		return "", err
	}

	return ReplaceEnvMacros(val)
}

func (config *Config) SectionNames() []string {
	keys := make([]string, 0, len(config.sections))
	for name := range config.sections {
		keys = append(keys, name)
	}

	return keys
}

func (config *Config) SectionNamesSorted() []string {
	keys := config.SectionNames()
	ranks := map[string]int{
		"/paths":            1,
		"/modules":          5,
		"/settings/default": 10,
		"/settings":         15,
		"default":           20,
		"/includes":         50,
	}

	return utils.SortRanked(keys, ranks)
}

/* ReplaceOnDemandConfigMacros replaces any config variable macro in given string (config ini file style macros).
 * possible macros are:
 *   ${/settings/section/attribute}
 *   %(/settings/section/attribute)
 */
func (config *Config) ReplaceOnDemandConfigMacros(value string, timezone *time.Location) string {
	value = reOnDemandMacro.ReplaceAllStringFunc(value, func(macro string) string {
		orig := macro
		macro = extractMacroString(macro)

		if !strings.HasPrefix(macro, "/settings/") {
			return orig
		}

		flag := ""
		flags := strings.SplitN(macro, ":", 2)
		if len(flags) == 2 {
			macro = flags[0]
			flag = strings.ToLower(flags[1])
		}

		sectionName := path.Dir(macro)
		attribute := path.Base(macro)

		section := config.Section(sectionName)
		val, ok := section.GetString(attribute)
		if !ok {
			return orig
		}

		macroSets := map[string]string{
			macro: val,
		}

		if flag != "" {
			macro = fmt.Sprintf("%s:%s", macro, flag)
		}

		return getMacrosetsValue(macro, orig, timezone, macroSets)
	})

	return value
}

// ReplaceMacrosDefault replaces default macros in all config data.
func (config *Config) ReplaceMacrosDefault(section *ConfigSection, timezone *time.Location) error {
	defaultMacros := config.DefaultMacros()
	for key, val := range section.data {
		val = ReplaceMacros(val, timezone, defaultMacros)
		section.data[key] = val

		raw := section.raw[key]
		for i, r := range raw {
			envExpanded, err := ReplaceEnvMacros(r)
			if err != nil {
				return fmt.Errorf("config error in section %s key %q: %s", section.name, key, err.Error())
			}
			raw[i] = ReplaceMacros(envExpanded, timezone, defaultMacros)
		}
		section.raw[key] = raw
	}

	return nil
}

// DefaultMacros returns a map of default macros.
// basically the /paths section and hostnames.
func (config *Config) DefaultMacros() map[string]string {
	if config.defaultMacros != nil {
		return *config.defaultMacros
	}

	defaultMacros := map[string]string{}
	maps.Copy(defaultMacros, config.Section("/paths").data)
	maps.Copy(defaultMacros, GlobalMacros)

	config.defaultMacros = &defaultMacros

	return *config.defaultMacros
}

// Reset default macros which are cached otherwise
func (config *Config) ResetDefaultMacros() {
	config.defaultMacros = nil
	config.DefaultMacros()
}

func (config *Config) ApplyMergeDefaultsAll(initConf map[string]ConfigInit) {
	for key := range initConf {
		config.ApplyMergeDefaultsKey(key, initConf)
	}
}

func (config *Config) ApplyMergeDefaultsKey(key string, initConf map[string]ConfigInit) {
	log.Tracef("applying module defaults: %s", key)
	section := config.Section(key)
	modConf := initConf[key]
	for _, modInit := range modConf {
		switch val := modInit.(type) {
		case string:
			s := config.Section(val)
			section.MergeData(s.data)
		case TypedConfigData:
			section.MergeData(val.data())
		case ConfigData:
			section.MergeData(val)
		default:
			log.Panicf("unsupported config init type: %#v", val)
		}
	}
}

// configKeySource is the file and line a config key was set in.
type configKeySource struct {
	file string
	line int
}

// ConfigSection contains a single config section.
type ConfigSection struct {
	cfg      *Config                    // reference to parent config collection
	name     string                     // section name
	data     ConfigData                 // actual config data
	raw      map[string][]string        // raw config data (including quotes and such)
	keys     []string                   // keys from config data
	comments map[string][]string        // comments sorted by config keys
	sources  map[string]configKeySource // file:line of file-set keys
}

// NewConfigSection creates a new ConfigSection.
func NewConfigSection(cfg *Config, name string) *ConfigSection {
	section := &ConfigSection{
		cfg:      cfg,
		name:     name,
		data:     make(map[string]string, 0),
		raw:      make(map[string][]string, 0),
		keys:     make([]string, 0),
		comments: make(map[string][]string, 0),
		sources:  make(map[string]configKeySource, 0),
	}

	return section
}

// String returns section as string
func (cs *ConfigSection) String() string {
	data := []string{}
	data = append(data, cs.comments["_BEGIN"]...)
	data = append(data, fmt.Sprintf("[%s]", cs.name))

	for _, key := range cs.keys {
		data = append(data, cs.comments[key]...)
		val := cs.data[key]
		raw := cs.raw[key]
		switch len(raw) {
		// none-multiline entries
		case 0, 1:
			if val == "" {
				data = append(data, fmt.Sprintf("%s =", key))
			} else {
				data = append(data, fmt.Sprintf("%s = %s", key, strings.Join(raw, "")))
			}
		// multiline entries
		default:
			for i, line := range raw {
				if i == 0 {
					data = append(data, fmt.Sprintf("%s  = %s", key, line))
				} else {
					data = append(data, fmt.Sprintf("%s += %s", key, line))
				}
			}
		}
	}

	data = append(data, cs.comments["_END"]...)

	return strings.Join(data, "\n")
}

// Set sets a raw single key/value pair. Existing keys will be overwritten.
// Raw means this value will be stored parsed (stripping quotes) but also
// be stored as is, including quotes.
// It replaces environment variable macros if it can resolve them.
func (cs *ConfigSection) SetRaw(key, value string) error {
	rawValue := value
	newRawValue := []string{rawValue}

	useAppend := false
	if cut, ok := strings.CutSuffix(key, "+"); ok {
		key = strings.TrimSpace(cut)
		useAppend = true
	}

	value, err := configParseString(value)
	if err != nil {
		return err
	}

	// keep the unexpanded value on env errors, so the setting survives config rewrites
	parsedValue := value
	expandedValue, envErr := ReplaceEnvMacros(value)
	if envErr == nil {
		value = expandedValue
	} else {
		value = parsedValue
	}

	if useAppend {
		curRaw, cur, ok := cs.GetStringRaw(key)
		if ok {
			newRawValue = append(curRaw, rawValue)
			combine, trim := cs.cfg.getCombine(cs.name, key)
			if combine == "" {
				value = cur + value
			} else {
				value = strings.TrimRight(cur, trim) + combine + strings.TrimLeft(value, trim)
			}
		}
	}

	// nasty characters will contain escape sequences
	if key == "nasty characters" {
		value = unescapeNastyCharacters(value)
	}

	if !cs.HasKey(key) {
		cs.keys = append(cs.keys, key)
	}

	cs.data[key] = value
	cs.raw[key] = newRawValue

	return envErr
}

// recordSource remembers the file and line a key was set in. It is only
// called for values read from a file, so keys without a source are defaults.
func (cs *ConfigSection) recordSource(key, file string, line int) {
	if cs.sources == nil {
		cs.sources = make(map[string]configKeySource, 0)
	}
	cs.sources[key] = configKeySource{file: file, line: line}
}

// Source returns the file and line a key was set in, and whether it was.
// Keys set by defaults have no source.
func (cs *ConfigSection) Source(key string) (file string, line int, ok bool) {
	src, ok := cs.sources[key]

	return src.file, src.line, ok
}

// Set sets a single key/value pair. Existing keys will be overwritten.
func (cs *ConfigSection) Set(key, value string) {
	if !cs.HasKey(key) {
		cs.keys = append(cs.keys, key)
	}

	cs.data[key] = value
	cs.raw[key] = []string{value}
}

// Insert is just like Set but tries to find the key in comments first and will uncomment that one
func (cs *ConfigSection) Insert(key, value string) error {
	if cs.HasKey(key) {
		cs.data[key] = value
		cs.raw[key] = []string{value}

		return nil
	}

	// search in comments
	foundComment := false
	for name, comments := range cs.comments {
		if name == "_BEGIN" {
			continue
		}

		prefix := fmt.Sprintf("; %s =", key)
		for i, com := range comments {
			if strings.HasPrefix(com, prefix) {
				// replace with actual value
				comments[i] = fmt.Sprintf("%s = %s", key, value)
				foundComment = true

				break
			}
		}

		if foundComment {
			break
		}
	}

	if foundComment {
		// parse section back again
		tmpCfg := NewConfig(false)
		LogDebug(tmpCfg.ParseINI(cs.String(), "tmp.ini", nil))
		tmpSection := tmpCfg.Section(cs.name)
		cs.data = tmpSection.data
		cs.keys = tmpSection.keys
		cs.comments = tmpSection.comments
		cs.raw[key] = []string{value}
	} else {
		// append normally
		err := cs.SetRaw(key, value)
		if err != nil {
			return err
		}
		// migrate existing comments from the end to this option so the new option appears last
		if com, ok := cs.comments["_END"]; ok {
			cs.comments[key] = com
			delete(cs.comments, "_END")
		}
	}

	return nil
}

// Remove removes a single key.
func (cs *ConfigSection) Remove(key string) {
	delete(cs.data, key)
	delete(cs.raw, key)

	index := slices.Index(cs.keys, key)
	if index != -1 {
		cs.keys = slices.Delete(cs.keys, index, index+1)
	}
}

// Merge merges defaults into ConfigSection.
// (first value wins, later ones will be discarded)
func (cs *ConfigSection) MergeSection(defaults *ConfigSection) {
	cs.MergeData(defaults.data)
}

// MergeSections merges multiple defaults into ConfigSection.
// (first value wins, later ones will be discarded)
func (cs *ConfigSection) MergeSections(defaults ...*ConfigSection) {
	for _, def := range defaults {
		cs.MergeSection(def)
	}
}

// MergeData merges config maps into a section
func (cs *ConfigSection) MergeData(defaults ConfigData) {
	for key, val := range defaults {
		if !cs.HasKey(key) {
			cs.Set(key, val)
		}
	}
}

// Clone creates a copy.
func (cs *ConfigSection) Clone() *ConfigSection {
	clone := NewConfigSection(cs.cfg, cs.name)
	for k, v := range cs.data {
		clone.data[k] = v
		clone.raw[k] = cs.raw[k]
	}
	clone.keys = append(clone.keys, cs.keys...)
	clone.cfg = cs.cfg
	clone.name = cs.name

	maps.Copy(clone.sources, cs.sources)

	return clone
}

// Keys returns list of config keys.
func (cs *ConfigSection) Keys() []string {
	return cs.keys
}

// HasKey returns true if given key exists in this config section
func (cs *ConfigSection) HasKey(key string) (ok bool) {
	_, ok = cs.data[key]

	return ok
}

// GetString returns string from config section.
// it returns the value if found and sets ok to true.
func (cs *ConfigSection) GetString(key string) (val string, ok bool) {
	_, val, ok = cs.GetStringRaw(key)

	return val, ok
}

// GetStringRaw returns the raw string, including quotes, and the clean string from the configuration section.
// If it finds the value, it returns it and sets ok to true.
// It returns an array because += syntax can split a value across multiple lines.
func (cs *ConfigSection) GetStringRaw(key string) (raw []string, val string, ok bool) {
	raw = cs.raw[key]
	val, ok = cs.data[key]
	if len(raw) == 0 {
		raw = []string{val}
	}
	if ok && cs.isUsable(key, val) {
		macros := make([]map[string]string, 0)
		if cs.cfg != nil {
			macros = append(macros, cs.cfg.DefaultMacros())
		}
		macros = append(macros, GlobalMacros)
		val = ReplaceMacros(val, nil, macros...)
		val = cs.cfg.ReplaceOnDemandConfigMacros(val, nil)

		return raw, val, ok
	}

	if cs.cfg == nil {
		return raw, val, ok
	}

	// try default folder for defaults
	base := path.Base(cs.name)
	folder := path.Dir(cs.name)
	if base != "default" && folder != "/" {
		defSection := cs.cfg.Section(folder + "/default")
		raw, val, ok = defSection.GetStringRaw(key)
		if ok {
			return raw, val, ok
		}
	}
	if folder != cs.name {
		defSection := cs.cfg.Section(folder)
		if defSection.name == cs.name {
			return raw, val, ok
		}
		raw, val, ok = defSection.GetStringRaw(key)
		if ok {
			return raw, val, ok
		}
	}
	parent := path.Dir(strings.TrimSuffix(folder, "/"))
	if parent != "." && parent != "/" && parent != "" {
		parSection := cs.cfg.Section(parent)
		raw, val, ok = parSection.GetStringRaw(key)
		if ok {
			return raw, val, ok
		}
	}

	return raw, val, ok
}

// GetStringList returns list of strings from config section.
// it returns the value if found and sets ok to true.
func (cs *ConfigSection) GetStringList(key string) (val []string, ok bool) {
	// parse comma separated list
	str, ok := cs.GetString(key)
	if !ok {
		return val, false
	}

	if str != "" {
		for el := range strings.SplitSeq(str, ",") {
			el = strings.TrimSpace(el)
			if el == "" {
				continue
			}
			val = append(val, el)
		}
	}

	return val, ok
}

// returns true if value is usable (ex, password is not default)
func (cs *ConfigSection) isUsable(key, val string) bool {
	if key == "password" && val == DefaultPassword {
		return false
	}

	return true
}

// GetInt returns the int value from config section. Values are validated at
// load time, so ok is false only when the key is absent.
func (cs *ConfigSection) GetInt(key string) (num int64, ok bool) {
	val, ok := cs.GetString(key)
	if !ok {
		return 0, false
	}
	num, _ = strconv.ParseInt(val, 10, 64)

	return num, true
}

// GetBool returns the bool value from config section. Values are validated at
// load time, so ok is false only when the key is absent.
func (cs *ConfigSection) GetBool(key string) (val, ok bool) {
	raw, ok := cs.GetString(key)
	if !ok {
		return false, false
	}
	val, _ = convert.BoolE(raw)

	return val, true
}

// GetDuration returns the duration value from config section. Values are
// validated at load time, so ok is false only when the key is absent.
func (cs *ConfigSection) GetDuration(key string) (val time.Duration, ok bool) {
	raw, ok := cs.GetString(key)
	if !ok {
		return 0, false
	}
	num, _ := utils.ExpandDuration(raw)

	return time.Duration(num * float64(time.Second)), true
}

// GetBytes returns the size value from config section. Values are validated
// at load time, so ok is false only when the key is absent.
func (cs *ConfigSection) GetBytes(key string) (val uint64, ok bool) {
	raw, ok := cs.GetString(key)
	if !ok {
		return 0, false
	}
	num, _ := humanize.ParseBytes(raw)

	return num, true
}

// GetRegexp returns the compiled regexp from config section. Values are
// validated at load time, so ok is false only when the key is absent.
func (cs *ConfigSection) GetRegexp(key string) (val *regexp.Regexp, ok bool) {
	raw, ok := cs.GetString(key)
	if !ok || raw == "" {
		return nil, false
	}
	re, _ := regexp.Compile(raw)

	return re, true
}

// ConfigData contains data for a section.
type ConfigData map[string]string

// Merge merges two config maps (unordered)
func (d *ConfigData) Merge(defaults ConfigData) {
	for key, value := range defaults {
		if _, ok := (*d)[key]; !ok {
			(*d)[key] = value
		}
	}
}

type ConfigInit []any

// MergeIniFile merges settings from mergeFile into srcFile and return new config.
func MergeIniFile(srcFile, mergeFile string, snc *Agent) *Config {
	tmpConfig := NewConfig(false)
	err := tmpConfig.ParseINIFile(mergeFile, snc)
	if err != nil {
		log.Errorf("failed to parse %s: %s", mergeFile, err.Error())
	}

	targetConfig := NewConfig(false)
	err = targetConfig.ParseINIFile(srcFile, snc)
	if err != nil {
		log.Errorf("failed to parse %s: %s", srcFile, err.Error())
	}

	for name, section := range tmpConfig.SectionsByPrefix("/") {
		targetSection := targetConfig.Section(name)
		err = handleMergeSection(section, targetSection)
		if err != nil {
			log.Errorf("failed to merge section %s from %s : %s", name, mergeFile, err.Error())
		}
	}

	return targetConfig
}

func handleMergeSection(section, targetSection *ConfigSection) (err error) {
	for _, key := range section.Keys() {
		switch key {
		case "password":
			val, _ := section.GetString(key)
			if val == DefaultPassword {
				continue
			}

			if val != "" {
				val = toPassword(val)
			}
			err = targetSection.Insert(key, val)
		case "use ssl", "WEBServer", "NRPEServer", "PrometheusServer":
			val, _ := section.GetString(key)
			err = targetSection.Insert(key, toBool(val))
		case "port", "allowed hosts":
			val, _ := section.GetString(key)
			err = targetSection.Insert(key, val)
		case "installer":
			val, _ := section.GetString(key)
			if val != "" {
				err = targetSection.Insert(key, val)
			}
		default:
			// a newer snclient version may add keys; skip them like the
			// rest of the config pipeline does, instead of aborting install
			log.Errorf("unhandled merge ini key: %s, skipping", key)
		}
	}

	return err
}

func toPassword(val string) string {
	if strings.HasPrefix(val, "SHA256:") {
		return val
	}

	sum, _ := utils.Sha256Sum(val)

	return fmt.Sprintf("%s:%s", "SHA256", sum)
}

func toBool(val string) string {
	switch val {
	case "1":
		return "enabled"
	default:
		return "disabled"
	}
}
