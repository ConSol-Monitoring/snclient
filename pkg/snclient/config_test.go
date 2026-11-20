package snclient

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/consol-monitoring/snclient/pkg/convert"
	"github.com/consol-monitoring/snclient/pkg/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfigPkgDefaults(t *testing.T) {
	cfg := NewConfig(false)
	require.NoError(t, cfg.ParseINIFile("../../packaging/snclient.ini", nil))

	defaults := NewConfig(false)
	for name, data := range DefaultConfig {
		defaults.Section(name).MergeData(data)
	}
	defaults.ApplyMergeDefaultsAll(moduleConfigDefaults)

	// Resolve shared path macros equally without testing platform-specific installation paths.
	defaults.Section("/paths").MergeData(cfg.Section("/paths").data)

	exceptions := map[string]string{
		"/paths/exe-path":                         "Detected from the executable.",
		"/paths/shared-path":                      "Depends on the installation platform.",
		"/paths/scripts":                          "Depends on the installation platform.",
		"/paths/certificate-path":                 "Depends on the installation platform.",
		"/paths/cache-path":                       "Uses the environment or system temporary folder.",
		"/settings/log/file name":                 "The package enables file logging.",
		"/settings/check/logfile/allowed pattern": "The package permits specific log paths.",
		"/includes/local":                         "The package loads local configuration files.",
	}
	for _, name := range cfg.SectionNamesSorted() {
		section := cfg.Section(name)
		keys := append([]string(nil), section.Keys()...)
		for _, key := range defaults.Section(name).Keys() {
			if section.HasKey(key) {
				continue
			}
			if _, ok := section.GetString(key); ok {
				keys = append(keys, key)
			}
		}
		for _, key := range keys {
			t.Run(name+"/"+key, func(t *testing.T) {
				if reason, ok := exceptions[name+"/"+key]; ok {
					t.Log(reason)

					return
				}
				want := configPkgDefaultValue(t, section, key)
				candidate := defaults.Section(name)
				found := candidate.HasKey(key)
				if key == "password" {
					found = candidate.HasKey(key)
				}
				require.True(t, found, "[%s] %s has no code default or path exception", name, key)
				actual := configPkgDefaultValue(t, candidate, key)
				assert.Equal(t, want, actual, "[%s] %s: code default differs from packaging/snclient.ini", name, key)
			})
		}
	}

	nastyChars, _ := cfg.Section("/settings/WEB/server").GetString("nasty characters")
	assert.Equal(t, DefaultNastyCharacters, nastyChars)
	assert.Contains(t, nastyChars, "\\")
	assert.Contains(t, nastyChars, ";")
}

func configPkgDefaultValue(t *testing.T, section *ConfigSection, key string) string {
	t.Helper()

	value, _ := section.GetString(key)
	boolean := section.name == "/modules"
	switch key {
	case "password":
		return section.data[key]
	case "allowed hosts":
		hosts, _ := section.GetStringList(key)
		for index, host := range hosts {
			hosts[index] = strings.Trim(host, "[]")
		}

		return strings.Join(hosts, ",")
	case "bat":
		return strings.ReplaceAll(value, `\\`, `\`)
	case "cache allowed hosts", "use ssl", "require password", "use hsts header",
		"insecure", "allow arguments", "allow nasty characters", "allow control characters",
		"ignore perfdata", "disabled", "modules dir watcher", "kill orphaned",
		"automatic updates", "automatic restart", "pre release", "ProcessMemoryWatcher":
		boolean = true
	}
	if boolean {
		boolean, err := convert.BoolE(value)
		require.NoError(t, err)

		return strconv.FormatBool(boolean)
	}

	return value
}

func TestConfigBasic(t *testing.T) {
	configText := `
[/test]
Key1 = Value1
Key2 = "Value2"
Key3 = 'Value3'
test = 'C:\Program Files\snclient\snclient.exe' -V
test1 = test1 # test
test2 = test2 ; test
test3 = "test3" "test3"
test4 = "a"
test4 += 'b'
test4 += c
; comment
# also comment
	`
	cfg := NewConfig(true)
	err := cfg.ParseINI(configText, "testfile.ini", nil)

	require.NoErrorf(t, err, "config parsed")

	expData := ConfigData{
		"Key1":  "Value1",
		"Key2":  "Value2",
		"Key3":  "Value3",
		"test":  `'C:\Program Files\snclient\snclient.exe' -V`,
		"test1": `test1 # test`,
		"test2": `test2 ; test`,
		"test3": `"test3" "test3"`,
		"test4": "abc",
	}
	assert.Equalf(t, expData, cfg.Section("/test").data, "config parsed")
}

func TestConfigLineContinuation(t *testing.T) {
	configText := `[/settings/external scripts/scripts]
check_ext = snclient run check_dummy \
          0 \
          $ARGS$
[/test]
quoted = "hello \
          world"
path = C:\scripts\
next = unchanged
append = first
append += \
	second
`
	for _, newline := range []string{"\n", "\r\n"} {
		t.Run(fmt.Sprintf("newline=%q", newline), func(t *testing.T) {
			cfg := NewConfig(false)
			err := cfg.ParseINI(strings.ReplaceAll(configText, "\n", newline), "testfile.ini", nil)
			require.NoError(t, err)
			command, _ := cfg.Section("/settings/external scripts/scripts").GetString("check_ext")
			assert.Equal(t, "snclient run check_dummy 0 $ARGS$", command)
			assert.Equal(t, ConfigData{
				"quoted": "hello world",
				"path":   `C:\scripts\`,
				"next":   "unchanged",
				"append": "firstsecond",
			}, cfg.Section("/test").data)
		})
	}
}

func TestConfigLineContinuationErrors(t *testing.T) {
	for _, test := range []struct {
		name   string
		config string
		error  string
	}{
		{"unfinished", "[/test]\nkey = value \\", "testfile.ini:2: unfinished line continuation"},
		{"blank line", "[/test]\nkey = value \\\n\nnext = value\n", "testfile.ini:2: unfinished line continuation"},
		{"whitespace line", "[/test]\r\nkey = value \\\r\n \t\r\nnext = value\r\n", "testfile.ini:2: unfinished line continuation"},
		{"trailing blank line", "[/test]\nkey = value \\\n\n", "testfile.ini:2: unfinished line continuation"},
		{"line number", "[/test]\nkey = value \\\n more\nbad\n", "testfile.ini:4: found key without '='"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := NewConfig(false)
			err := cfg.ParseINI(test.config, "testfile.ini", nil)
			require.ErrorContains(t, err, test.error)
		})
	}
}

func TestConfigErrorI(t *testing.T) {
	configText := `
[/test]
Key1 = "Value1
	`
	cfg := NewConfig(true)
	err := cfg.ParseINI(configText, "testfile.ini", nil)

	require.Errorf(t, err, "config error found")
	require.ErrorContains(t, err, "config error in testfile.ini:3: unclosed quotes")
}

func TestConfigStringParent(t *testing.T) {
	configText := `
[/settings/default]
Key1 = Value1

[/settings/sub1]
Key4 = Value4

[/settings/sub1/default]
Key2 = Value2

[/settings/sub1/other]
Key3 = Value3

	`
	cfg := NewConfig(true)
	err := cfg.ParseINI(configText, "testfile.ini", nil)
	require.NoErrorf(t, err, "config parsed")

	section := cfg.Section("/settings/sub1/other")
	val3, _ := section.GetString("Key3")
	assert.Equalf(t, "Value3", val3, "got val3")

	val2, _ := section.GetString("Key2")
	assert.Equalf(t, "Value2", val2, "got val2")

	val1, _ := section.GetString("Key1")
	assert.Equalf(t, "Value1", val1, "got val1")

	val4, _ := section.GetString("Key4")
	assert.Equalf(t, "Value4", val4, "got val4")
}

func TestConfigDefaultPassword(t *testing.T) {
	defaultConfig := `
[/settings/WEB/server]
password = CHANGEME
	`
	customConfig := `
[/settings/default]
password = test
	`

	cfg := NewConfig(false)
	err := cfg.ParseINI(defaultConfig, "default.ini", nil)
	require.NoErrorf(t, err, "default config parsed")

	err = cfg.ParseINI(customConfig, "custom.ini", nil)
	require.NoErrorf(t, err, "custom config parsed")

	section := cfg.Section("/settings/WEB/server")
	val, _ := section.GetString("password")
	assert.Equalf(t, "test", val, "got custom password")
}

func TestConfigIncludeFile(t *testing.T) {
	testDir, _ := os.Getwd()
	configsDir := filepath.Join(testDir, "t", "configs")
	configText := fmt.Sprintf(`
[/settings/NRPE/server]
port = 5666

[/settings/WEB/server]
port = 443
password = supersecret

[/includes]
custom_ini = %s/nrpe_web_ports.ini

	`, configsDir)
	iniFile, _ := os.CreateTemp(t.TempDir(), "snclient-*.ini")
	defer os.Remove(iniFile.Name())
	_, _ = iniFile.WriteString(configText)
	err := iniFile.Close()
	require.NoErrorf(t, err, "config written")
	cfg := NewConfig(true)
	err = cfg.ReadINI(iniFile.Name(), nil)
	require.NoErrorf(t, err, "config parsed")

	section := cfg.Section("/settings/NRPE/server")
	nrpePort, _ := section.GetString("port")
	assert.Equalf(t, "15666", nrpePort, "got nrpe port")

	section = cfg.Section("/settings/WEB/server")
	webPort, _ := section.GetString("port")
	assert.Equalf(t, "1443", webPort, "got web port")
	webPassword, _ := section.GetString("password")
	assert.Equalf(t, "soopersecret", webPassword, "got web password")
}

func TestConfigIncludeDir(t *testing.T) {
	testDir, _ := os.Getwd()
	configsDir := filepath.Join(testDir, "t", "configs")
	customDir := filepath.Join(testDir, "t", "configs", "custom")
	configText := fmt.Sprintf(`
[/settings/NRPE/server]
port = 5666

[/settings/WEB/server]
port = 443
password = supersecret

[/includes]
custom_ini = %s/nrpe_web_ports.ini
custom_ini_dir = %s

	`, configsDir, customDir)
	iniFile, _ := os.CreateTemp(t.TempDir(), "snclient-*.ini")
	defer os.Remove(iniFile.Name())
	_, _ = iniFile.WriteString(configText)
	err := iniFile.Close()
	require.NoErrorf(t, err, "config written")
	cfg := NewConfig(true)
	err = cfg.ReadINI(iniFile.Name(), nil)
	require.NoErrorf(t, err, "config parsed")

	section := cfg.Section("/settings/NRPE/server")
	nrpePort, _ := section.GetString("port")
	assert.Equalf(t, "11111", nrpePort, "got nrpe port")

	section = cfg.Section("/settings/WEB/server")
	webPort, _ := section.GetString("port")
	assert.Equalf(t, "84433", webPort, "got web port")
	webPassword, _ := section.GetString("password")
	assert.Equalf(t, "consol123", webPassword, "got web password")
}

func TestConfigIncludeWildcards(t *testing.T) {
	testDir, _ := os.Getwd()
	configsDir := filepath.Join(testDir, "t", "configs")
	customDir := filepath.Join(testDir, "t", "configs", "custom")
	configText := fmt.Sprintf(`
[/settings/NRPE/server]
port = 5666

[/settings/WEB/server]
port = 443
password = supersecret

[/includes]
custom_ini = %s/nrpe_web_ports.ini
custom_ini_dir = %s
custom_ini_wc = %s/nrpe_web_ports_*.ini

	`, configsDir, customDir, configsDir)
	iniFile, _ := os.CreateTemp(t.TempDir(), "snclient-*.ini")
	defer os.Remove(iniFile.Name())
	_, _ = iniFile.WriteString(configText)
	err := iniFile.Close()
	require.NoErrorf(t, err, "config written")
	cfg := NewConfig(true)
	err = cfg.ReadINI(iniFile.Name(), nil)
	require.NoErrorf(t, err, "config parsed")

	section := cfg.Section("/settings/NRPE/server")
	nrpePort, _ := section.GetString("port")
	assert.Equalf(t, "12345", nrpePort, "got nrpe port")

	section = cfg.Section("/settings/WEB/server")
	webPort, _ := section.GetString("port")
	assert.Equalf(t, "1919", webPort, "got web port")
	webPassword, _ := section.GetString("password")
	assert.Equalf(t, "s00pers3cr3t", webPassword, "got web password")
}

func TestConfigUTF8BOM(t *testing.T) {
	testDir, _ := os.Getwd()
	configDir := filepath.Join(testDir, "t", "configs", "utf8_bom")

	cfg := NewConfig(true)
	err := cfg.ReadINI(configDir+"/snclient.ini", nil)
	require.NoErrorf(t, err, "config parsed")

	section := cfg.Section("/paths")
	exePath, _ := section.GetString("exe-path")
	assert.Equalf(t, "./tmp", exePath, "got path")
}

func TestConfigWrite(t *testing.T) {
	configText := `
; nrpe help
[/settings/NRPE/server]
; port - port description
port = 5666


; web help 1
; web help 2
[/settings/WEB/server]
; port - port description
port = 443

; use ssl - security is important hmmkay
; use ssl = false


[/includes]
; only comment1
; only comment2
`
	if runtime.GOOS == "windows" {
		// assume original config file has windows newlines
		configText = strings.ReplaceAll(configText, "\n", "\r\n")
	}

	cfg := NewConfig(false)
	err := cfg.ParseINI(configText, "test.ini", nil)

	require.NoErrorf(t, err, "parsed ini without error")
	assert.Equalf(t, strings.TrimSpace(configText), strings.TrimSpace(cfg.ToString()), "config did no change")

	changedConfig := `
; nrpe help
[/settings/NRPE/server]
; port - port description
port = 5666


; web help 1
; web help 2
[/settings/WEB/server]
; port - port description
port = 1234

; use ssl - security is important hmmkay
use ssl = enabled


[/includes]
; only comment1
; only comment2
test = ./test.ini
`
	if runtime.GOOS == "windows" {
		// assume original config file has windows newlines
		changedConfig = strings.ReplaceAll(changedConfig, "\n", "\r\n")
	}

	err = cfg.Section("/settings/WEB/server").Insert("port", "1234")
	require.NoError(t, err)

	err = cfg.Section("/settings/WEB/server").Insert("use ssl", "enabled")
	require.NoError(t, err)

	err = cfg.Section("/includes").Insert("test", "./test.ini")
	require.NoError(t, err)

	assert.Equalf(t, strings.TrimSpace(changedConfig), strings.TrimSpace(cfg.ToString()), "config changed correctly")
}

func TestConfigPackaging(t *testing.T) {
	testDir, _ := os.Getwd()
	pkgDir := filepath.Join(testDir, "..", "..", "packaging")
	pkgCfgFile := filepath.Join(pkgDir, "snclient.ini")

	data, err := os.ReadFile(pkgCfgFile)
	require.NoErrorf(t, err, "read ini without error")
	origConfig := strings.TrimSpace(string(data))

	if runtime.GOOS == "windows" {
		// assume original config file has windows newlines
		origConfig = strings.ReplaceAll(origConfig, "\r\n", "\n")
		origConfig = strings.ReplaceAll(origConfig, "\n", "\r\n")
	}

	cfg := NewConfig(false)
	err = cfg.ParseINIFile(pkgCfgFile, nil)

	require.NoErrorf(t, err, "parse ini without error")
	assert.Equalf(t, origConfig, strings.TrimSpace(cfg.ToString()), "default config should not change when opened and saved unchanged")
}

func TestConfigRelativeIncludes(t *testing.T) {
	testDir, _ := os.Getwd()
	pkgDir := filepath.Join(testDir, "t", "configs")
	pkgCfgFile := filepath.Join(pkgDir, "snclient_incl.ini")

	cfg := NewConfig(true)
	err := cfg.ParseINIFile(pkgCfgFile, nil)
	require.NoErrorf(t, err, "config parsed")

	section := cfg.Section("/settings/WEB/server")
	webPort, _ := section.GetString("port")
	assert.Equalf(t, "11122", webPort, "got web port")
	useSSL, _ := section.GetString("use ssl")
	assert.Equalf(t, "false", useSSL, "got use ssl")
	webPassword, _ := section.GetString("password")
	assert.Equalf(t, "INCL02PW", webPassword, "got password")
	modules := cfg.Section("/modules")
	ces, _ := modules.GetString("CheckExternalScripts")
	assert.Equalf(t, "enabled", ces, "got CheckExternalScripts")
}

func TestEmptyConfig(t *testing.T) {
	configText := `; INI
`
	cfg := NewConfig(true)
	err := cfg.ParseINI(configText, "testfile.ini", nil)

	require.NoErrorf(t, err, "empty ini parsed")
}

func TestConfigAppend(t *testing.T) {
	testDir, _ := os.Getwd()
	pkgDir := filepath.Join(testDir, "t", "configs")
	pkgCfgFile := filepath.Join(pkgDir, "snclient_append.ini")

	cfg := NewConfig(false)
	err := cfg.ParseINIFile(pkgCfgFile, nil)
	require.NoErrorf(t, err, "config parsed")

	section := cfg.Section("/settings/default")
	allowed, _ := section.GetString("allowed hosts")

	assert.Equalf(t, "127.0.0.1, ::1 , 192.168.0.1 , 192.168.0.2,192.168.0.3", allowed, "reading appended allowed hosts")

	nasty, _ := section.GetString("nasty characters")
	assert.Equalf(t, "123456", nasty, "reading appended string config")

	section = cfg.Section("/settings/check/logfile")
	allowed, _ = section.GetString("allowed pattern")
	assert.Equalf(t, "/var/log/** , **/*.log", allowed, "reading appended allowed pattern")
}

func TestConfigLongLines(t *testing.T) {
	configText := `
[/settings/default]
allowed hosts  = 127.0.0.1, ::1, 192.168.1.1`

	for range 10000 {
		configText += ", 192.168.100.123"
	}
	configText += "\n"

	iniFile, _ := os.CreateTemp(t.TempDir(), "snclient-*.ini")
	defer os.Remove(iniFile.Name())
	_, _ = iniFile.WriteString(configText)
	err := iniFile.Close()
	require.NoErrorf(t, err, "config written")
	cfg := NewConfig(false)
	err = cfg.ReadINI(iniFile.Name(), nil)
	require.NoErrorf(t, err, "config parsed")

	section := cfg.Section("/settings/default")
	allowed, _ := section.GetString("allowed hosts")

	assert.Containsf(t, allowed, "192.168.1.1", "reading appended config")
}

func TestConfigDefaults(t *testing.T) {
	configText := `
[/modules]
NodeExporterServer = enabled
`

	iniFile, _ := os.CreateTemp(t.TempDir(), "snclient-*.ini")
	defer os.Remove(iniFile.Name())
	_, _ = iniFile.WriteString(configText)
	err := iniFile.Close()
	require.NoErrorf(t, err, "config written")

	snc := &Agent{}
	initSet, err := snc.ReadConfiguration([]string{iniFile.Name()})
	require.NoErrorf(t, err, "config parsed")

	section := initSet.config.Section("/settings/NodeExporter/server")
	port, _ := section.GetString("port")

	assert.Containsf(t, port, "8443", "reading default config")
}

func TestConfigHTTPInclude(t *testing.T) {
	snc := StartTestAgent(t, "")
	httpConfig1 := `
[/settings/default]
allowed hosts  = 127.0.0.1, ::1, 192.168.1.1`
	httpConfig2 := `
[/settings/default]
allowed hosts  += 192.168.2.2`
	httpConfig3 := `
[/settings/default]
allowed hosts  += 192.168.3.3`
	httpConfig4 := `
[/settings/default]
allowed hosts  += 192.168.3.4
`

	server := httptest.NewServer(http.HandlerFunc(func(res http.ResponseWriter, req *http.Request) {
		res.Header().Set("Content-Type", "text/plain")
		switch req.URL.Path {
		case "/tmp/test1.ini":
			res.WriteHeader(http.StatusOK)
			LogError2(res.Write([]byte(httpConfig1)))
		case "/tmp/test2.ini":
			res.WriteHeader(http.StatusOK)
			LogError2(res.Write([]byte(httpConfig2)))
		case "/tmp/test3.ini":
			if verifyRequestPassword(snc, req, "pass", true) {
				res.WriteHeader(http.StatusOK)
				LogError2(res.Write([]byte(httpConfig3)))
			} else {
				http.Error(res, http.StatusText(http.StatusForbidden), http.StatusForbidden)
				LogError2(res.Write([]byte("not allowed")))
			}
		case "/tmp/test4.ini":
			if verifyRequestPassword(snc, req, "pass4", true) {
				res.WriteHeader(http.StatusOK)
				LogError2(res.Write([]byte(httpConfig4)))
			} else {
				http.Error(res, http.StatusText(http.StatusForbidden), http.StatusForbidden)
				LogError2(res.Write([]byte("not allowed")))
			}
		}
	}))
	defer server.Close()

	configText := fmt.Sprintf(`
[/includes]
remote = %[1]s/tmp/test1.ini

[/includes/another]
url = %[1]s/tmp/test2.ini

[/includes]
auth = http://user:pass@%[2]s/tmp/test3.ini

[/includes/test4]
user = user
password = pass4
url = %[1]s/tmp/test4.ini
`, server.URL, server.Listener.Addr())

	iniFile, _ := os.CreateTemp(t.TempDir(), "snclient-*.ini")
	defer os.Remove(iniFile.Name())
	_, _ = iniFile.WriteString(configText)
	err := iniFile.Close()
	require.NoErrorf(t, err, "config written")
	cfg := NewConfig(true)
	err = cfg.ReadINI(iniFile.Name(), snc)
	require.NoErrorf(t, err, "config parsed")

	section := cfg.Section("/settings/default")
	allowed, _ := section.GetString("allowed hosts")

	assert.Containsf(t, allowed, "192.168.1.1", "reading http config")
	assert.Containsf(t, allowed, "192.168.2.2", "reading http config")
	assert.Containsf(t, allowed, "192.168.3.3", "reading http config")
	assert.Containsf(t, allowed, "192.168.3.4", "reading http config")

	StopTestAgent(t, snc)
}

func TestConfigHTTPIncludeRedactsPassword(t *testing.T) {
	const (
		user     = "svcuser"
		password = "VERIFY-INCLUDE-PW-9f3c"
	)

	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	snc := StartTestAgent(t, "")
	defer StopTestAgent(t, snc)

	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler) // Close the connection without sending a response.
	}))
	defer server.Close()
	inclURL := fmt.Sprintf("http://%s:%s@%s/managed.ini", user, password, server.Listener.Addr())
	configText := fmt.Sprintf("[/includes]\nremote = %s\n", inclURL)

	var logBuffer testLogBuffer
	disableLogsTemporarilyToBuffer(&logBuffer)
	defer restoreLogTarget()

	prevLevel, _, err := SetLogLevelOverride("trace", 0)
	require.NoErrorf(t, err, "set log level")
	defer func() {
		_, _, _ = SetLogLevelOverride(prevLevel, 0)
	}()

	// no cache: the fetch fails and the error is returned
	cfg := NewConfig(true)
	err = cfg.ParseINI(configText, "test.ini", snc)
	require.Errorf(t, err, "include without cache fails")
	assert.NotContainsf(t, err.Error(), password, "config error does not contain password")
	assert.Containsf(t, err.Error(), user+":...@", "config error contains redacted url")
	assert.NotContainsf(t, logBuffer.String(), password, "debug log does not contain password")
	assert.Containsf(t, logBuffer.String(), user+":...@", "debug log contains redacted url")

	// expired cache: the fetch fails and a warning is logged at the default level
	sum, err := utils.Sha256Sum(inclURL)
	require.NoErrorf(t, err, "sha256 sum")
	cacheFile := filepath.Join(os.Getenv("CACHE_DIRECTORY"), fmt.Sprintf("snclient-%s.ini", sum))
	require.NoErrorf(t, os.WriteFile(cacheFile, []byte("# cached\n[/settings/default]\n"), 0o600), "cache file written")
	staleTime := time.Now().Add(-48 * time.Hour)
	require.NoErrorf(t, os.Chtimes(cacheFile, staleTime, staleTime), "cache file aged")

	_, _, err = SetLogLevelOverride("info", 0)
	require.NoErrorf(t, err, "set log level")
	logBuffer.Reset()

	cfg = NewConfig(true)
	err = cfg.ParseINI(configText, "test.ini", snc)
	require.NoErrorf(t, err, "cached include is used")
	assert.Containsf(t, logBuffer.String(), "cannot refresh http include", "warning is logged")
	assert.NotContainsf(t, logBuffer.String(), password, "warning does not contain password")
	assert.Containsf(t, logBuffer.String(), user+":...@", "warning contains redacted url")
}

func TestRedactURLPassword(t *testing.T) {
	tests := []struct {
		url      string
		expected string
	}{
		{"https://user:secret@example.com/path", "https://user:...@example.com/path"},
		{"https://user@example.com/path", "https://user@example.com/path"},
		{"https://example.com/path", "https://example.com/path"},
		// malformed url example, cannot be parsed by url.Parse
		{"https://user:sec%zzret@example.com/path", "https://user:...@example.com/path"},
	}

	for _, test := range tests {
		assert.Equalf(t, test.expected, redactURLPassword(test.url), "redact %s", test.url)
	}
}

func TestConfigQuotes(t *testing.T) {
	configText := `
[/settings/external scripts/alias]
alias_foo1=check_process process=postgres4.exe ok-syntax='Total processes = ${total}'
alias_foo2=check_service service="Eventlog" show-all "top-syntax=${list}" "detail-syntax=${name}:${state} " "crit=(state != 'running')"
`
	cfg := NewConfig(true)
	err := cfg.ParseINI(configText, "testfile.ini", nil)
	require.NoErrorf(t, err, "config parsed")
	snc := StartTestAgent(t, configText)
	StopTestAgent(t, snc)
}

func TestConfigMergeInstallerIni(t *testing.T) {
	testDir, _ := os.Getwd()
	pkgDir := filepath.Join(testDir, "..", "..", "packaging")
	pkgCfgFile := filepath.Join(pkgDir, "snclient.ini")

	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "tmp_installer.ini")
	tmpFile2 := filepath.Join(tmpDir, "test.ini")

	updateConfig := `[/settings/default]
allowed hosts = 127.0.0.1,::1,192.168.0.1
password = test
`
	err := os.WriteFile(tmpFile, []byte(updateConfig), 0o600)
	require.NoErrorf(t, err, "update ini written without error")

	snc := &Agent{}
	cfg := MergeIniFile(pkgCfgFile, tmpFile, snc)

	section := cfg.Section("/settings/default")
	hosts, ok := section.GetString("allowed hosts")
	assert.Truef(t, ok, "section has allowed hosts set")
	assert.Equalf(t, "127.0.0.1,::1,192.168.0.1", hosts, "allowed hosts as expected")

	pass, ok := section.GetString("password")
	assert.Truef(t, ok, "section has password set")
	assert.Containsf(t, pass, "SHA256:", "password as expected")

	err = cfg.WriteINI(tmpFile2)
	require.NoErrorf(t, err, "config file written without error")
	cfg = NewConfig(true)
	err = cfg.ReadINI(tmpFile2, snc)
	require.NoErrorf(t, err, "config parsed")

	section = cfg.Section("/settings/default")
	hosts, ok = section.GetString("allowed hosts")
	assert.Truef(t, ok, "section has allowed hosts set")
	assert.Equalf(t, "127.0.0.1,::1,192.168.0.1", hosts, "allowed hosts as expected")

	pass, ok = section.GetString("password")
	assert.Truef(t, ok, "section has password set")
	assert.Containsf(t, pass, "SHA256:", "password as expected")
}
