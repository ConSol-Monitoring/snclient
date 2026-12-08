package snclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/goccy/go-json"
	"go.yaml.in/yaml/v3"
)

func init() {
	RegisterModule(
		&AvailableListeners,
		"ExporterExporterServer",
		"/settings/ExporterExporter/server",
		NewHandlerExporterExporter,
		ConfigInit{
			TypedConfigData{
				"port":                TypedKey{"${/settings/WEB/server/port}", TypeString},
				"use ssl":             TypedKey{"${/settings/WEB/server/use ssl}", TypeBool},
				"url prefix":          TypedKey{"/", TypeString},
				"modules dir":         TypedKey{"${shared-path}/exporter_modules", TypeString},
				"modules dir watcher": TypedKey{"false", TypeBool},
				"default module":      TypedKey{"", TypeString},
				"allowed methods":     TypedKey{"", TypeString},
			},
			"/settings/default",
			DefaultListenHTTPConfig,
		},
	)
}

var ExporterExporterDebounceDuration = time.Second * 5

type HandlerExporterExporter struct {
	noCopy                  noCopy
	handler                 http.Handler
	listener                *Listener
	urlPrefix               string
	password                string
	requirePassword         bool
	defaultModule           string
	snc                     *Agent
	moduleDir               string
	moduleDirWatcherEnabled bool
	allowedMethods          []string
	modules                 map[string]*exporterModuleConfig
	modulesLock             sync.RWMutex
	allowedHosts            *AllowedHostConfig
	moduleDirWatcher        *fsnotify.Watcher
}

// ensure we fully implement the RequestHandlerHTTP type
var _ RequestHandlerHTTP = &HandlerExporterExporter{}

// ensure exported exporters is listed in the inventory exports
var _ ExporterListenerExposed = &HandlerExporterExporter{}

func NewHandlerExporterExporter() Module {
	l := &HandlerExporterExporter{}
	l.handler = &HandlerWebExporterExporter{Handler: l}

	return l
}

func (l *HandlerExporterExporter) Type() string {
	return "exporterexporter"
}

func (l *HandlerExporterExporter) BindString() string {
	return l.listener.BindString()
}

func (l *HandlerExporterExporter) Listener() *Listener {
	return l.listener
}

func (l *HandlerExporterExporter) Start() error {
	if l.moduleDir != "" {
		if l.moduleDirWatcherEnabled {
			l.WatchModulesConfigDirectory(l.moduleDir)
		}
	}

	return l.listener.Start()
}

func (l *HandlerExporterExporter) Stop() {
	if l.moduleDirWatcher != nil {
		LogError2(nil, l.moduleDirWatcher.Close())
	}
	l.listener.Stop()
}

func (l *HandlerExporterExporter) reloadModules() {
	log.Tracef("exporter_exporter reloading modules from %s", l.moduleDir)

	newModules, err := l.readModules(l.snc, l.moduleDir)
	if err != nil {
		log.Tracef("exporter_exporter reload failed: %s", err.Error())

		return
	}

	l.modulesLock.Lock()
	l.modules = newModules
	l.modulesLock.Unlock()

	log.Tracef("exporter_exporter reload complete, %d modules loaded", len(newModules))
}

func (l *HandlerExporterExporter) Init(snc *Agent, conf *ConfigSection, _ *Config, runSet *AgentRunSet) error {
	l.snc = snc

	err := setListenerAuthInit(&l.password, &l.requirePassword, conf)
	if err != nil {
		return err
	}

	listener, err := SharedWebListener(snc, conf, l, runSet)
	if err != nil {
		return err
	}
	l.listener = listener
	urlPrefix, _ := conf.GetString("url prefix")
	l.urlPrefix = strings.TrimSuffix(urlPrefix, "/")

	defaultModule, _ := conf.GetString("default module")
	l.defaultModule = defaultModule

	moduleDir, _ := conf.GetString("modules dir")
	l.moduleDir = moduleDir

	if moduleDirWatcherEnabled, present := conf.GetBool("modules dir watcher"); present {
		l.moduleDirWatcherEnabled = moduleDirWatcherEnabled
	}

	allowedMethods, allowedMethodsPresent := conf.GetStringList("allowed methods")
	if !allowedMethodsPresent {
		l.allowedMethods = []string{}
	} else {
		l.allowedMethods = allowedMethods
	}

	l.modules = map[string]*exporterModuleConfig{}
	if l.moduleDir != "" {
		modules, err2 := l.readModules(snc, l.moduleDir)
		if err2 != nil {
			return err2
		}
		l.modules = modules
	}

	allowedHosts, err2 := NewAllowedHostConfig(conf)
	if err2 != nil {
		return err2
	}
	l.allowedHosts = allowedHosts

	return nil
}

func (l *HandlerExporterExporter) GetAllowedHosts() *AllowedHostConfig {
	return l.allowedHosts
}

func (l *HandlerExporterExporter) CheckPassword(req *http.Request, _ URLMapping) bool {
	return verifyRequestPassword(l.snc, req, l.password, l.requirePassword)
}

func (l *HandlerExporterExporter) GetMappings(*Agent) []URLMapping {
	return []URLMapping{
		{URL: l.urlPrefix + "/list", Handler: l.handler},
		{URL: l.urlPrefix + "/proxy", Handler: l.handler},
	}
}

// adds ExporterExporter module config files found in the module directory
// does not return errors if config files could not be correctly added
func (l *HandlerExporterExporter) readModules(snc *Agent, moduleDir string) (map[string]*exporterModuleConfig, error) {
	modules := map[string]*exporterModuleConfig{}

	mfs, err := os.ReadDir(moduleDir)
	if os.IsNotExist(err) {
		log.Warnf("cannot open exporter_exporter modules dir %s: no such directory", moduleDir)

		return modules, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed reading directory: %s, %s", moduleDir, err.Error())
	}

	yamlSuffixes := map[string]bool{
		".yml":  true,
		".yaml": true,
	}
	mfsWithoutErrorsCount := 0
	mfsWithErrorsCount := 0
	for _, entry := range mfs {
		fullpath := filepath.Join(moduleDir, entry.Name())
		if entry.IsDir() || !yamlSuffixes[filepath.Ext(entry.Name())] {
			log.Warnf("skipping non-yaml file %v", fullpath)

			continue
		}

		if err := l.modulesAdd(snc, modules, entry, fullpath); err != nil {
			mfsWithErrorsCount++

			continue
		}

		mfsWithoutErrorsCount++
	}

	log.Tracef("In the ExporterExporter config directory: '%s' , %d config files were added without errors, %d config files had errors",
		moduleDir, mfsWithoutErrorsCount, mfsWithErrorsCount)

	return modules, nil
}

func (l *HandlerExporterExporter) JSON() []map[string]string {
	l.modulesLock.RLock()
	defer l.modulesLock.RUnlock()

	list := make([]map[string]string, 0, len(l.modules))
	ssl := "0"
	if l.listener.tlsConfig != nil {
		ssl = "1"
	}
	for _, mod := range l.modules {
		list = append(list, map[string]string{
			"bind":    l.BindString(),
			"ssl":     ssl,
			"type":    l.Type(),
			"name":    mod.name,
			"url":     l.urlPrefix + "/proxy?module=" + mod.name,
			"managed": "0",
		})
	}

	return list
}

// tries adding a module from a given a filesystem entry and path
func (l *HandlerExporterExporter) modulesAdd(snc *Agent, modules map[string]*exporterModuleConfig, entry fs.DirEntry, fullpath string) error {
	moduleName := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
	if _, ok := modules[moduleName]; ok {
		return fmt.Errorf("module %s is already defined", moduleName)
	}
	file, err := os.Open(fullpath)
	if err != nil {
		return fmt.Errorf("failed to open config file %s, %w", fullpath, err)
	}
	defer file.Close()

	mcfg, err := l.readModuleConfig(moduleName, file)
	if err != nil {
		log.Errorf("failed reading configs %s, %s", fullpath, err.Error())

		return fmt.Errorf("failed reading configs %s, %w", fullpath, err)
	}
	mcfg.snc = snc

	if mcfg.Timeout == 0 {
		mcfg.Timeout = DefaultSocketTimeout
	}

	log.Debugf("read exporter module config '%s' from: %s", moduleName, fullpath)
	modules[moduleName] = mcfg

	return nil
}

type HandlerWebExporterExporter struct {
	noCopy  noCopy
	Handler *HandlerExporterExporter
}

func (l *HandlerWebExporterExporter) ServeHTTP(res http.ResponseWriter, req *http.Request) {
	if !strings.HasPrefix(req.URL.Path, l.Handler.urlPrefix) {
		res.WriteHeader(http.StatusBadRequest)
		LogError2(res.Write([]byte("400 - missing url prefix\n")))

		return
	}
	path := strings.TrimPrefix(req.URL.Path, l.Handler.urlPrefix)
	switch path {
	case "/list":
		l.Handler.listModules(res, req)
	case "/proxy":
		l.Handler.doProxy(res, req)
	default:
		res.WriteHeader(http.StatusNotFound)
		LogError2(res.Write([]byte("404 - nothing here\n")))
	}
}

func (l *HandlerExporterExporter) listModules(res http.ResponseWriter, req *http.Request) {
	l.modulesLock.RLock()
	defer l.modulesLock.RUnlock()

	switch req.Header.Get("Accept") {
	case "application/json":
		log.Debugf("Listing modules in json")
		modulesWithPrefix := make(map[string]*exporterModuleConfig, len(l.modules))
		for name, mcfg := range l.modules {
			cp := *mcfg
			cp.HTTP.Path = l.urlPrefix + "/proxy?module=" + name
			modulesWithPrefix[name] = &cp
		}
		moduleJSON, err := json.Marshal(modulesWithPrefix)
		if err != nil {
			log.Error(err)
			http.Error(res, "Failed to produce JSON", http.StatusInternalServerError)

			return
		}
		res.Header().Set("Content-Type", "application/json")
		res.WriteHeader(http.StatusOK)
		LogError2(res.Write(moduleJSON))
	default:
		log.Debugf("Listing modules in html")
		res.Header().Set("Content-Type", "text/html; charset=utf-8")
		res.WriteHeader(http.StatusOK)
		LogError2(res.Write([]byte("<h2>Exporters:</h2>\n")))
		LogError2(res.Write([]byte("<ul>\n")))
		for name := range l.modules {
			LogError2(fmt.Fprintf(res, "<li><a href=\"%s/proxy?module=%s\">%s</a></li>\n", l.urlPrefix, name, name))
		}
		LogError2(res.Write([]byte("</ul>\n")))
	}
}

func (l *HandlerExporterExporter) doProxy(res http.ResponseWriter, req *http.Request) {
	mod, ok := req.URL.Query()["module"]
	if !ok && l.defaultModule == "" {
		log.Errorf("no module given")
		http.Error(res, fmt.Sprintf("require parameter module is missing%v\n", mod), http.StatusBadRequest)

		return
	}

	if len(mod) == 0 {
		mod = append(mod, l.defaultModule)
	}

	log.Debugf("running module %v\n", mod[0])

	l.modulesLock.RLock()
	mcfg, ok := l.modules[mod[0]]
	l.modulesLock.RUnlock()
	if !ok {
		log.Warnf("unknown module requested  %v\n", mod)
		http.Error(res, fmt.Sprintf("unknown module %v\n", mod), http.StatusNotFound)

		return
	}

	mcfg.ServeHTTP(res, req)
}

type exporterModuleConfig struct {
	Method  string         `json:"method"  yaml:"method"`
	Timeout time.Duration  `json:"timeout" yaml:"timeout"`
	XXX     map[string]any `json:",inline" yaml:",inline"`

	Exec exporterExecConfig `json:"exec" yaml:"exec"`
	HTTP exporterHTTPConfig `json:"http" yaml:"http"`
	File exporterFileConfig `json:"file" yaml:"file"`

	snc  *Agent
	name string
}

type exporterHTTPConfig struct {
	Verify                bool    `yaml:"verify"`                   // false, not implemented
	TLSInsecureSkipVerify bool    `yaml:"tls_insecure_skip_verify"` // false
	TLSCertFile           *string `yaml:"tls_cert_file"`            // no default
	TLSKeyFile            *string `yaml:"tls_key_file"`             // no default
	TLSCACertFile         *string `yaml:"tls_ca_cert_file"`         // no default
	Port                  int     `yaml:"port"`                     // no default
	Path                  string  `yaml:"path"`                     // /metrics
	Scheme                string  `yaml:"scheme"`                   // http
	Address               string  `yaml:"address"`                  // localhost
	// json:"-" keeps backend credentials out of the /list JSON output.
	Headers                map[string]string `json:"-"       yaml:"headers"`             // no default
	BasicAuthUsername      string            `json:"-"       yaml:"basic_auth_username"` // no default
	BasicAuthPassword      string            `json:"-"       yaml:"basic_auth_password"` // no default
	XXX                    map[string]any    `yaml:",inline"`
	tlsConfig              *tls.Config
	mcfg                   *exporterModuleConfig
	*httputil.ReverseProxy `json:"-"`
}

type exporterExecConfig struct {
	Command string   `yaml:"command"`
	Args    []string `yaml:"args"`
	// json:"-" keeps env secrets out of the /list JSON output.
	Env  map[string]string `json:"-"       yaml:"env"`
	XXX  map[string]any    `yaml:",inline"`
	mcfg *exporterModuleConfig
}

type exporterFileConfig struct {
	Path string         `yaml:"path"`
	XXX  map[string]any `yaml:",inline"`
	mcfg *exporterModuleConfig
}

// reads, parses and verifies an individual ExporterExporter config file
func (l *HandlerExporterExporter) readModuleConfig(name string, r io.Reader) (*exporterModuleConfig, error) {
	buf := bytes.Buffer{}
	if _, err := io.Copy(&buf, r); err != nil {
		return nil, fmt.Errorf("io.Copy: %s", err.Error())
	}
	cfg := exporterModuleConfig{}

	if err := yaml.Unmarshal(buf.Bytes(), &cfg); err != nil {
		return nil, fmt.Errorf("yaml.Unmarshal: %s", err.Error())
	}

	if err := l.checkModuleConfig(name, &cfg); err != nil {
		return nil, err
	}

	return &cfg, nil
}

// verifies a module config to see if it is correct.
func (l *HandlerExporterExporter) checkModuleConfig(name string, cfg *exporterModuleConfig) error {
	if len(cfg.XXX) != 0 {
		return fmt.Errorf("unknown module configuration fields: %v", cfg.XXX)
	}

	if len(l.allowedMethods) > 0 && !slices.Contains(l.allowedMethods, cfg.Method) {
		return fmt.Errorf("allowed methods: '%s' does not contain the module config method: '%s'", strings.Join(l.allowedMethods, ","), cfg.Method)
	}

	cfg.name = name

	switch cfg.Method {
	case "http":
		if len(cfg.HTTP.XXX) != 0 {
			return fmt.Errorf("unknown http module configuration fields: %v", cfg.HTTP.XXX)
		}

		if cfg.HTTP.Port == 0 {
			return fmt.Errorf("module %v must have a non-zero port set", name)
		}
		if cfg.HTTP.Verify {
			log.Warnf("module %v uses verify=true which is not implemented", name)
		}
		if cfg.HTTP.Scheme == "" {
			cfg.HTTP.Scheme = "http"
		}
		if cfg.HTTP.Path == "" {
			cfg.HTTP.Path = "/metrics"
		}
		if cfg.HTTP.Address == "" {
			cfg.HTTP.Address = "localhost"
		}

		tlsConfig, err := cfg.HTTP.getTLSConfig()
		if err != nil {
			return fmt.Errorf("could not create tls config, %w", err)
		}

		rewriteFunc, err := cfg.getReverseProxyRewriteFunc()
		if err != nil {
			return err
		}

		cfg.HTTP.tlsConfig = tlsConfig
		cfg.HTTP.ReverseProxy = &httputil.ReverseProxy{
			Transport:    &http.Transport{TLSClientConfig: tlsConfig},
			Rewrite:      rewriteFunc,
			ErrorHandler: getReverseProxyErrorHandlerFunc(cfg.name),
		}
	case "exec":
		if len(cfg.Exec.XXX) != 0 {
			return fmt.Errorf("unknown exec module configuration fields: %v", cfg.Exec.XXX)
		}
	case "file":
		if cfg.File.Path == "" {
			return fmt.Errorf("path argument for file module is mandatory")
		}
	default:
		return fmt.Errorf("unknown module method: %v", cfg.Method)
	}

	return nil
}

func (cfg *exporterHTTPConfig) getTLSConfig() (*tls.Config, error) {
	config := &tls.Config{
		InsecureSkipVerify: cfg.TLSInsecureSkipVerify, //nolint:gosec // set by config but default is false
		MinVersion:         tls.VersionTLS12,
	}
	if cfg.TLSCACertFile != nil {
		caCert, err := os.ReadFile(*cfg.TLSCACertFile)
		if err != nil {
			return nil, fmt.Errorf("could not read ca from %v, %w", *cfg.TLSCACertFile, err)
		}

		config.ClientCAs = x509.NewCertPool()
		config.ClientCAs.AppendCertsFromPEM(caCert)
	}
	if cfg.TLSCertFile != nil && cfg.TLSKeyFile != nil {
		cert, err := tls.LoadX509KeyPair(*cfg.TLSCertFile, *cfg.TLSKeyFile)
		if err != nil {
			return nil, fmt.Errorf("failed reading TLS credentials, %w", err)
		}
		config.Certificates = []tls.Certificate{cert}
	}

	return config, nil
}

// stripProxyAuthHeaders removes the scraper's own credentials from a proxied
// request so they are never forwarded to the backend, where they could be replayed.
func stripProxyAuthHeaders(req *http.Request) {
	req.Header.Del("Authorization")
	req.Header.Del("Password")
}

func (cfg *exporterModuleConfig) getReverseProxyRewriteFunc() (func(*httputil.ProxyRequest), error) {
	base, err := url.Parse(cfg.HTTP.Path)
	if err != nil {
		return nil, fmt.Errorf("http configuration path should be a valid URL path with options, %w", err)
	}

	cvs := base.Query()

	return func(proxyReq *httputil.ProxyRequest) {
		req := proxyReq.Out
		// never forward the scraper's credentials to the backend
		stripProxyAuthHeaders(req)

		qvs := req.URL.Query()
		for k, vs := range cvs {
			for _, v := range vs {
				qvs.Add(k, v)
			}
		}

		// original query might not have a "module" query values, if default exporter is to be used
		// only take out the first value of "module" query values, the exporter might use the rest
		if moduleValues := qvs["module"]; len(moduleValues) > 0 {
			qvs["module"] = moduleValues[1:]
		}

		req.URL.RawQuery = qvs.Encode()

		for k, v := range cfg.HTTP.Headers {
			req.Header.Add(k, v)
		}

		req.URL.Scheme = cfg.HTTP.Scheme
		req.URL.Host = net.JoinHostPort(cfg.HTTP.Address, strconv.Itoa(cfg.HTTP.Port))
		if _, ok := cfg.HTTP.Headers["host"]; ok {
			req.Host = cfg.HTTP.Headers["host"]
		}
		req.URL.Path = base.Path
		if cfg.HTTP.BasicAuthUsername != "" && cfg.HTTP.BasicAuthPassword != "" {
			req.SetBasicAuth(cfg.HTTP.BasicAuthUsername, cfg.HTTP.BasicAuthPassword)
		}
	}, nil
}

func getReverseProxyErrorHandlerFunc(name string) func(http.ResponseWriter, *http.Request, error) {
	return func(res http.ResponseWriter, req *http.Request, err error) {
		if errors.Is(err, context.DeadlineExceeded) {
			log.Errorf("proxy request time out for module '%s'", name)
			logHTTPRequest(req)
			http.Error(res, http.StatusText(http.StatusGatewayTimeout), http.StatusGatewayTimeout)

			return
		}

		log.Errorf("proxy error for module '%s': %s", name, err.Error())
		logHTTPRequest(req)
		http.Error(res, http.StatusText(http.StatusBadGateway), http.StatusBadGateway)
	}
}

func (cfg *exporterModuleConfig) ServeHTTP(res http.ResponseWriter, req *http.Request) {
	wrapReq := req
	cancel := func() {}
	if cfg.Timeout != 0 {
		log.Debugf("setting module %v timeout to %v", cfg.name, cfg.Timeout)

		var ctx context.Context
		ctx, cancel = context.WithTimeout(req.Context(), cfg.Timeout)
		wrapReq = req.WithContext(ctx)
	}
	defer cancel()

	switch cfg.Method {
	case "exec":
		cfg.Exec.mcfg = cfg
		cfg.Exec.ServeHTTP(res, wrapReq)
	case "http":
		cfg.HTTP.mcfg = cfg
		cfg.HTTP.ServeHTTP(res, wrapReq)
	case "file":
		cfg.File.mcfg = cfg
		cfg.File.ServeHTTP(res, wrapReq)
	default:
		log.Errorf("unknown module method  %v\n", cfg.Method)
		http.Error(res, fmt.Sprintf("unknown module method %v\n", cfg.Method), http.StatusNotFound)

		return
	}
}

func (m exporterFileConfig) ServeHTTP(res http.ResponseWriter, req *http.Request) {
	ctx := req.Context()
	deadline, _ := ctx.Deadline()
	data, mtime, err := readFileWithDeadline(m.Path, deadline)
	if err != nil {
		http.Error(res, fmt.Sprintf("file module error: %s\n", err.Error()), http.StatusInternalServerError)

		return
	}

	data = bytes.TrimSpace(data)
	res.WriteHeader(http.StatusOK)
	LogError2(res.Write(data))
	LogError2(res.Write([]byte("\n")))

	// add mtime metric
	if !mtime.IsZero() {
		LogError2(res.Write([]byte("# HELP expexp_file_mtime_timestamp Time of modification of parsed file\n")))
		LogError2(res.Write([]byte("# TYPE expexp_file_mtime_timestamp gauge\n")))
		LogError2(fmt.Fprintf(res, "expexp_file_mtime_timestamp{module=\"%s\",path=\"%s\"} %d\n", m.mcfg.name, m.Path, mtime.Unix()))
	}
}

func readFileWithDeadline(path string, deadline time.Time) ([]byte, time.Time, error) {
	file, err := os.Open(path)
	mtime := time.Time{}
	if err != nil {
		return nil, mtime, fmt.Errorf("open %s: %s", path, err.Error())
	}
	defer file.Close()

	if !deadline.IsZero() {
		if err2 := file.SetDeadline(deadline); err2 != nil {
			return nil, mtime, fmt.Errorf("file.SetDeadline %s: %s", path, err2.Error())
		}
	}

	if info, err2 := file.Stat(); err2 == nil {
		if info.Mode().IsRegular() {
			mtime = info.ModTime()
		}
	}
	data, err := io.ReadAll(file)

	return data, mtime, fmt.Errorf("io.read %s: %s", path, err.Error())
}

func (m exporterExecConfig) ServeHTTP(res http.ResponseWriter, req *http.Request) {
	ctx := req.Context()
	cmd, err := m.mcfg.snc.MakeCmd(ctx, m.Command)
	if err != nil {
		http.Error(res, fmt.Sprintf("exec module error: %s\n", err.Error()), http.StatusInternalServerError)

		return
	}
	cmd.Path = m.Command
	cmd.Args = m.Args
	for k, v := range m.Env {
		cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%s", k, v))
	}

	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(DefaultSocketTimeout)
	}
	stdout, stderr, _, _, err := m.mcfg.snc.runExternalCommand(ctx, cmd, time.Until(deadline))
	if err != nil {
		http.Error(res, fmt.Sprintf("exec module error: %s\n", err.Error()), http.StatusInternalServerError)

		return
	}
	if stderr != "" {
		log.Warnf("expexp module %s stderr: %s", m.mcfg.name, stderr)
	}

	res.WriteHeader(http.StatusOK)
	LogError2(res.Write([]byte(stdout)))
	LogError2(res.Write([]byte("\n")))
}

func (l *HandlerExporterExporter) WatchModulesConfigDirectory(moduleDir string) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		log.Errorf("error creating file watcher: %s", err)

		return
	}
	l.moduleDirWatcher = watcher

	absDir, err := filepath.Abs(moduleDir)
	if err != nil {
		log.Errorf("error resolving absolute path for file watcher: %s", err)

		return
	}

	err = watcher.Add(absDir)
	if err != nil {
		log.Errorf("error adding path to the file watcher: %s", err)

		return
	}

	log.Debugf("Starting file watcher on path: %s", absDir)
	go l.ModulesConfigDirectoryWatcherFunc(watcher)
}

func (l *HandlerExporterExporter) ModulesConfigDirectoryWatcherFunc(watcher *fsnotify.Watcher) {
	var lastSignificantEvent *fsnotify.Event

	timer := time.NewTimer(ExporterExporterDebounceDuration)
	timer.Stop()

	for {
		select {
		case <-timer.C:
			timer.Stop()
			if lastSignificantEvent != nil {
				log.Tracef("file watcher event, reinitializing due to operation: %s , %s", lastSignificantEvent.Op.String(), lastSignificantEvent.Name)
				lastSignificantEvent = nil
				l.reloadModules()
			}

		case event, ok := <-watcher.Events:
			if !ok {
				return
			}

			if event.Has(fsnotify.Create) || event.Has(fsnotify.Remove) ||
				event.Has(fsnotify.Rename) || event.Has(fsnotify.Write) {
				ext := filepath.Ext(event.Name)
				if ext != ".yml" && ext != ".yaml" {
					continue
				}

				// there had been a timer running already
				if timer.Reset(ExporterExporterDebounceDuration) {
					// set event, so the time can do a final reload after debouncing
					lastSignificantEvent = &event
				} else {
					// no time running, reload immediately
					log.Tracef("file watcher event, reinitializing due to operation: %s , %s", event.Op.String(), event.Name)
					lastSignificantEvent = nil
					l.reloadModules()
				}
			}
		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			log.Tracef("file watcher error: %s", err.Error())
		}
	}
}
