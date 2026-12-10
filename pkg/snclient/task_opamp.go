package snclient

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/open-telemetry/opamp-go/client"
	"github.com/open-telemetry/opamp-go/client/types"
	"github.com/open-telemetry/opamp-go/protobufs"
	"github.com/shirou/gopsutil/v4/host"
	gopsutilnet "github.com/shirou/gopsutil/v4/net"
)

const (
	opampCapabilities = protobufs.AgentCapabilities_AgentCapabilities_ReportsStatus |
		protobufs.AgentCapabilities_AgentCapabilities_ReportsEffectiveConfig |
		protobufs.AgentCapabilities_AgentCapabilities_ReportsHealth |
		protobufs.AgentCapabilities_AgentCapabilities_ReportsRemoteConfig |
		protobufs.AgentCapabilities_AgentCapabilities_AcceptsRemoteConfig |
		protobufs.AgentCapabilities_AgentCapabilities_AcceptsRestartCommand |
		protobufs.AgentCapabilities_AgentCapabilities_ReportsHeartbeat

	opampMaxBody = 1 << 20

	// opampDetailLimit limits the error body read from a rejected request
	opampDetailLimit = 256

	// opampDefaultPoll is the default poll interval (and the config default).
	opampDefaultPoll = 30 * time.Second
)

func init() {
	RegisterModule(
		&AvailableTasks,
		"OpAMPClient",
		"/settings/OpAMP",
		NewOpAMPHandler,
		ConfigInit{
			TypedConfigData{
				"url":                TypedKey{"", TypeString},
				"registration url":   TypedKey{"", TypeString},
				"token":              TypedKey{"", TypeString},
				"request timeout":    TypedKey{"30", TypeInt},
				"retry delay":        TypedKey{"60", TypeDuration},
				"poll interval":      TypedKey{opampDefaultPoll.String(), TypeDuration},
				"tags":               TypedKey{"", TypeStringList},
				"transport":          TypedKey{"auto", TypeString},
				"state dir":          TypedKey{"", TypeString},
				"allowed file names": TypedKey{"", TypeString},
			},
			DefaultHTTPClientConfig,
		},
	)
}

type opampIdentity struct {
	InstanceUID string `json:"instance_uid"`
	Secret      string `json:"secret"`
	URL         string `json:"url"`
	HostName    string `json:"host_name"`
	Certificate string `json:"certificate,omitempty"`
}

type opampRemoteStatus struct {
	Hash   string `json:"hash"`
	Status int32  `json:"status"`
	Error  string `json:"error,omitempty"`
}

type OpAMPHandler struct {
	noCopy noCopy

	snc          *Agent
	runSet       *AgentRunSet
	section      *ConfigSection
	conf         *Config
	stateDir     string
	retry        time.Duration
	pollInterval time.Duration
	opts         *HTTPClientOptions
	started      time.Time

	mutex  sync.Mutex
	client client.OpAMPClient
	cancel context.CancelFunc
	done   chan struct{}
	useWS  bool
}

func NewOpAMPHandler() Module {
	return &OpAMPHandler{}
}

func opampStateDir(conf *Config) string {
	if dir, _ := conf.Section("/settings/OpAMP").GetString("state dir"); dir != "" {
		return filepath.Join(dir, "opamp")
	}
	dir := os.Getenv("CACHE_DIRECTORY")
	if dir == "" {
		dir, _ = conf.Section("/paths").GetString("cache-path")
	}
	if dir == "" {
		dir = os.TempDir()
	}

	return filepath.Join(dir, "opamp")
}

func opampConfigDir(conf *Config) string {
	return filepath.Join(opampStateDir(conf), "config")
}

func (o *OpAMPHandler) Init(snc *Agent, section *ConfigSection, conf *Config, runSet *AgentRunSet) (err error) {
	o.snc, o.section, o.conf, o.runSet = snc, section, conf, runSet
	o.stateDir = opampStateDir(conf)
	o.retry, _ = section.GetDuration("retry delay")
	if o.retry <= 0 {
		o.retry = 60 * time.Second
	}
	o.pollInterval, _ = section.GetDuration("poll interval")
	if o.pollInterval <= 0 {
		o.pollInterval = opampDefaultPoll
	}
	if o.opts, err = snc.buildClientHTTPOptions(section); err != nil {
		return err
	}
	for _, key := range []string{"url", "registration url"} {
		if val, _ := section.GetString(key); val != "" {
			if httpsErr := requireHTTPS(val); httpsErr != nil {
				return fmt.Errorf("%s: %s", key, httpsErr.Error())
			}
		}
	}
	if mkErr := os.MkdirAll(o.stateDir, 0o700); mkErr != nil {
		return fmt.Errorf("state dir: %s", mkErr.Error())
	}

	return nil
}

func requireHTTPS(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid url: %s", redactURLPassword(raw))
	}
	if u.Scheme != "https" {
		return fmt.Errorf("https is required")
	}

	return nil
}

func (o *OpAMPHandler) Start() error {
	o.done = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	o.cancel = cancel
	o.started = time.Now()
	go func() {
		defer close(o.done)
		o.run(ctx)
	}()
	go o.renewLoop(ctx)

	return nil
}

func (o *OpAMPHandler) Stop() {
	if o.cancel == nil {
		return
	}
	o.cancel()
	<-o.done
	o.mutex.Lock()
	defer o.mutex.Unlock()
	if o.client != nil {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = o.client.Stop(stopCtx)
		o.client = nil
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func (o *OpAMPHandler) run(ctx context.Context) {
	for {
		ident, err := o.identity(ctx)
		if err == nil {
			err = o.connect(ctx, ident)
		}
		if err == nil {
			return
		}
		log.Warnf("[opamp] %s", err.Error())
		if !sleepCtx(ctx, o.retry) {
			return
		}
	}
}

// identity returns the stored identity or enrolls once if a registration url is set.
func (o *OpAMPHandler) identity(ctx context.Context) (*opampIdentity, error) {
	file := filepath.Join(o.stateDir, "agent.json")
	ident := &opampIdentity{}
	data, err := os.ReadFile(file)
	switch {
	case err == nil:
		if err = json.Unmarshal(data, ident); err != nil {
			return nil, fmt.Errorf("reading %s: %s", file, err.Error())
		}
		log.Debugf("[opamp] already registered, using stored identity %s (server %s)", file, redactURLPassword(ident.URL))

		return ident, nil
	case !errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("reading %s: %s", file, err.Error())
	}

	if regURL, _ := o.section.GetString("registration url"); regURL != "" {
		log.Debugf("[opamp] not registered yet, registering at %s", redactURLPassword(regURL))
		if ident, err = o.register(ctx, regURL); err != nil {
			return nil, err
		}
		log.Debugf("[opamp] registered, opamp server is %s", redactURLPassword(ident.URL))
	} else {
		// local settings: random uid, stored so it stays stable
		uid := make([]byte, 16)
		_, _ = rand.Read(uid)
		ident.InstanceUID = hex.EncodeToString(uid)
	}

	return ident, writeJSONFile(file, ident)
}

func writeFile(file string, data []byte) error {
	if err := os.WriteFile(file, data, 0o600); err != nil {
		return fmt.Errorf("writing %s: %s", filepath.Base(file), err.Error())
	}

	return nil
}

func writeJSONFile(file string, val any) error {
	data, err := json.Marshal(val)
	if err != nil {
		return fmt.Errorf("encoding %s: %s", filepath.Base(file), err.Error())
	}

	return writeFile(file, data)
}

// pendingCSR returns the CSR PEM, reusing the pending key so retries do not create a new identity.
func (o *OpAMPHandler) pendingCSR(hostName string) (string, error) {
	keyFile := filepath.Join(o.stateDir, "client.key")
	csrFile := filepath.Join(o.stateDir, "client.csr")
	if data, err := os.ReadFile(csrFile); err == nil {
		return string(data), nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", fmt.Errorf("key generation failed: %s", err.Error())
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return "", fmt.Errorf("key encoding failed: %s", err.Error())
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: hostName},
	}, key)
	if err != nil {
		return "", fmt.Errorf("csr creation failed: %s", err.Error())
	}
	csrPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := errors.Join(writeFile(keyFile, keyPEM), writeFile(csrFile, csrPEM)); err != nil {
		return "", err
	}

	return string(csrPEM), nil
}

func (o *OpAMPHandler) register(ctx context.Context, regURL string) (*opampIdentity, error) {
	hostName := GlobalMacros["hostname"]
	csr, err := o.pendingCSR(hostName)
	if err != nil {
		return nil, fmt.Errorf("creating csr failed: %s", err.Error())
	}
	tags, _ := o.section.GetStringList("tags")
	body, err := json.Marshal(map[string]string{
		"csr": csr, "host_name": hostName, "agent": "snclient", "version": o.snc.Version(),
		"os": runtime.GOOS, "arch": runtime.GOARCH, "web_admin_url": o.webAdminURL(),
		"ip_addresses": strings.Join(hostIPs(), ","), "tags": strings.Join(tags, ","),
	})
	if err != nil {
		return nil, fmt.Errorf("encoding registration failed: %s", err.Error())
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, regURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("registration failed: %s", redactURLPassword(err.Error()))
	}
	req.Header.Set("Content-Type", "application/json")
	httpClient := o.httpClient()
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("registration failed at %s: %s", redactURLPassword(regURL), redactQuery(err.Error(), regURL))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("registration failed at %s: %s%s", redactURLPassword(regURL), resp.Status, rejectedDetail(resp.Body))
	}
	ident := &opampIdentity{}
	if err = json.NewDecoder(io.LimitReader(resp.Body, opampMaxBody)).Decode(ident); err != nil {
		return nil, fmt.Errorf("registration response of %s: %s", redactURLPassword(regURL), err.Error())
	}
	if _, err = parseInstanceUID(ident.InstanceUID); err != nil {
		return nil, fmt.Errorf("registration response of %s: %s", redactURLPassword(regURL), err.Error())
	}
	if err = requireHTTPS(ident.URL); err != nil {
		return nil, fmt.Errorf("registration response url of %s: %s", redactURLPassword(regURL), err.Error())
	}
	if ident.Certificate != "" {
		if err := writeFile(filepath.Join(o.stateDir, "client.crt"), []byte(ident.Certificate)); err != nil {
			return nil, err
		}
	}

	return ident, nil
}

// rejectedDetail reads a short error body from a rejected request so it can
// be appended to the client side error message.
func rejectedDetail(body io.ReadCloser) string {
	data, err := io.ReadAll(io.LimitReader(body, opampDetailLimit))
	if err != nil || len(data) == 0 {
		return ""
	}

	return fmt.Sprintf(" (server says: %s)", strings.TrimSpace(string(data)))
}

func redactQuery(msg, rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil && u.RawQuery != "" {
		msg = strings.ReplaceAll(msg, u.RawQuery, "REDACTED")
	}

	return redactURLPassword(msg)
}

// httpClient does not follow redirects, enrollment must not leave its origin.
func (o *OpAMPHandler) httpClient() *http.Client {
	httpClient := o.snc.httpClient(o.opts)
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	return httpClient
}

func parseInstanceUID(val string) (uid types.InstanceUid, err error) {
	raw, err := hex.DecodeString(strings.ReplaceAll(val, "-", ""))
	if err != nil || len(raw) != len(uid) {
		return uid, fmt.Errorf("instance_uid must be 16 bytes in hex or uuid notation")
	}
	copy(uid[:], raw)

	return uid, nil
}

func (o *OpAMPHandler) tlsConfig() (*tls.Config, error) {
	conf := o.opts.tlsConfig.Clone()
	crt, key := filepath.Join(o.stateDir, "client.crt"), filepath.Join(o.stateDir, "client.key")
	if _, err := os.Stat(crt); err == nil {
		pair, err := tls.LoadX509KeyPair(crt, key)
		if err != nil {
			return nil, fmt.Errorf("loading client certificate: %s", err.Error())
		}
		conf.Certificates = []tls.Certificate{pair}
	}

	return conf, nil
}

// opampLogger is the SDK logger. In quiet mode (the auto websocket probe)
// errors are expected, so they log at debug instead of warn.
type opampLogger struct {
	quiet    bool
	pollURL  string // redacted opamp server url, used in the 401 hint
	identity string // stored identity file, used in the 401 hint
}

func (l opampLogger) Debugf(_ context.Context, format string, v ...any) {
	log.Tracef("[opamp] "+format, v...)
}

func (l opampLogger) Errorf(_ context.Context, format string, v ...any) {
	msg := fmt.Sprintf(format, v...)
	if l.quiet {
		log.Debugf("[opamp] %s", msg)
	} else {
		log.Warnf("[opamp] %s", msg)
	}
	// a rejected opamp poll is silent on the server side, so explain what
	// happened: the stored identity is not valid for the server. This is
	// not a registration failure, the poll url comes from a past registration.
	if strings.Contains(msg, "401") {
		log.Warnf("[opamp] %s", pollRejectedHint(l.pollURL, l.identity))
	}
}

// pollRejectedHint explains a 401 from the opamp poll endpoint: the stored
// identity is rejected, so the agent must re-register. Registration errors
// carry their own messages and do not use this hint.
func pollRejectedHint(pollURL, identity string) string {
	return fmt.Sprintf(
		"the server rejected the opamp poll credentials for %s. Delete the stored identity %s to re-register (a rotated registration token or recreated server state causes this)",
		pollURL, identity,
	)
}

// connect starts the OpAMP client and returns nil once started.
func (o *OpAMPHandler) connect(ctx context.Context, ident *opampIdentity) error {
	transport, _ := o.section.GetString("transport")
	transport = strings.ToLower(transport)
	switch transport {
	case "http", "websocket", "auto":
	default:
		return fmt.Errorf("transport must be http, websocket or auto")
	}

	o.mutex.Lock()
	o.useWS = transport != "http"
	o.mutex.Unlock()

	return o.startClient(ctx, ident, o.useWS, transport == "auto")
}

func (o *OpAMPHandler) startClient(ctx context.Context, ident *opampIdentity, useWS, autoFallback bool) error {
	serverURL := ident.URL
	if serverURL == "" {
		serverURL, _ = o.section.GetString("url")
	}
	if serverURL == "" {
		return fmt.Errorf("no opamp url configured")
	}
	if err := requireHTTPS(serverURL); err != nil {
		return err
	}
	uid, err := parseInstanceUID(ident.InstanceUID)
	if err != nil {
		return err
	}
	tlsConf, err := o.tlsConfig()
	if err != nil {
		return err
	}

	header := http.Header{}
	token := ident.Secret
	if token == "" {
		token, _ = o.section.GetString("token")
	}
	if token != "" {
		header.Set("Authorization", "Bearer "+token)
	}

	interval := o.pollInterval
	settings := types.StartSettings{
		Header:             header,
		TLSConfig:          tlsConf,
		InstanceUid:        uid,
		Callbacks:          o.callbacks(ctx, ident, useWS && autoFallback),
		RemoteConfigStatus: o.loadRemoteStatus(),
		HeartbeatInterval:  &interval,
	}
	// auto mode probes websocket first, so a failure is expected and quiet.
	quiet := useWS && autoFallback
	logger := opampLogger{
		quiet:    quiet,
		pollURL:  redactURLPassword(serverURL),
		identity: filepath.Join(o.stateDir, "agent.json"),
	}
	var opampClient client.OpAMPClient
	if useWS {
		settings.OpAMPServerURL = "wss" + strings.TrimPrefix(serverURL, "https")
		opampClient = client.NewWebSocket(logger)
	} else {
		settings.OpAMPServerURL = serverURL
		settings.Client = o.httpClient()
		opampClient = client.NewHTTP(logger)
	}
	caps := opampCapabilities
	if err = errors.Join(opampClient.SetCapabilities(&caps), opampClient.SetAgentDescription(o.description(ident)), opampClient.SetHealth(o.health(true, ""))); err != nil {
		return fmt.Errorf("setting agent state failed: %w", err)
	}
	// swap atomically and stop the replaced client so a retry or renewal can
	// never orphan a still-running client
	o.mutex.Lock()
	oldClient := o.client
	o.client = opampClient
	o.mutex.Unlock()
	stopOpampClient(ctx, oldClient)

	if err = opampClient.Start(ctx, settings); err != nil {
		return fmt.Errorf("starting opamp client failed: %w", err)
	}

	return nil
}

// stopOpampClient stops a given client instance, if it is not nil.
func stopOpampClient(ctx context.Context, opampClient client.OpAMPClient) {
	if opampClient == nil {
		return
	}
	stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_ = opampClient.Stop(stopCtx)
}

// fallback switches to HTTP polling when the websocket connection fails.
func (o *OpAMPHandler) fallback(ctx context.Context, ident *opampIdentity) {
	o.stopClient(ctx)
	o.mutex.Lock()
	o.useWS = false
	o.mutex.Unlock()
	log.Infof("[opamp] websocket failed, using http polling")
	if err := o.startClient(ctx, ident, false, false); err != nil {
		log.Warnf("[opamp] %s", err.Error())
	}
}

func (o *OpAMPHandler) callbacks(ctx context.Context, ident *opampIdentity, autoFallback bool) types.Callbacks {
	var once sync.Once
	callbacks := types.Callbacks{
		OnConnectFailed: func(_ context.Context, err error) {
			if autoFallback {
				// websocket is being probed before the http fallback, a failure is expected
				log.Debugf("[opamp] %s, trying http polling", redactURLPassword(err.Error()))
			} else {
				log.Warnf("[opamp] connect failed: %s", redactURLPassword(err.Error()))
			}
			if autoFallback {
				once.Do(func() { go o.fallback(ctx, ident) })
			}
		},
		OnCommand: func(_ context.Context, cmd *protobufs.ServerToAgentCommand) error {
			if cmd.GetType() == protobufs.CommandType_CommandType_Restart {
				log.Infof("[opamp] restart command received, reloading configuration")
				o.snc.osSignalChannel <- syscall.SIGHUP

				return nil
			}
			log.Warnf("[opamp] ignoring unknown command type: %d", cmd.GetType())

			return nil
		},
		OnMessage: func(_ context.Context, msg *types.MessageData) {
			o.onMessage(msg) //nolint:contextcheck // parser does not fetch for remote files
		},
		GetEffectiveConfig: func(context.Context) (*protobufs.EffectiveConfig, error) { return o.effectiveConfig(), nil },
		CheckRedirect: func(*http.Request, []*http.Request, []*http.Response) error {
			return errors.New("opamp redirects are not accepted")
		},
	}

	return callbacks
}

func (o *OpAMPHandler) effectiveConfig() *protobufs.EffectiveConfig {
	sources, _ := json.Marshal(o.runSet.configSources) //nolint:errchkjson // plain strings

	return &protobufs.EffectiveConfig{ConfigMap: &protobufs.AgentConfigMap{ConfigMap: map[string]*protobufs.AgentConfigObject{
		"effective.ini":       {Body: o.runSet.effectiveINI, ContentType: "text/plain"},
		"file-checksums.json": {Body: sources, ContentType: "application/json"},
	}}}
}

func (o *OpAMPHandler) health(healthy bool, lastErr string) *protobufs.ComponentHealth {
	status := "running"
	if !healthy {
		status = "unhealthy"
	}

	return &protobufs.ComponentHealth{
		Healthy:            healthy,
		StartTimeUnixNano:  uint64(o.started.UnixNano()),
		StatusTimeUnixNano: uint64(time.Now().UnixNano()),
		Status:             status,
		LastError:          lastErr,
	}
}

func kv(key, val string) *protobufs.KeyValue {
	return &protobufs.KeyValue{Key: key, Value: &protobufs.AnyValue{Value: &protobufs.AnyValue_StringValue{StringValue: val}}}
}

// hostIPs returns the IP addresses of all network interfaces, sorted and
// deduplicated. The loopback address is excluded. It is used to tell the
// server where the agent can be reached.
func hostIPs() []string {
	ips := []string{}
	ifaces, err := gopsutilnet.Interfaces()
	if err != nil {
		return ips
	}
	for _, iface := range ifaces {
		for _, addr := range iface.Addrs {
			ip, _, err := net.ParseCIDR(addr.Addr)
			if err != nil || ip.IsLoopback() {
				continue
			}
			if !slices.Contains(ips, ip.String()) {
				ips = append(ips, ip.String())
			}
		}
	}
	slices.Sort(ips)

	return ips
}

// webAdminURL returns the URL of the admin API the server can use to fetch
// inventory and logs on demand. It is empty if the admin listener is
// disabled, so the server never gets a dead endpoint.
func (o *OpAMPHandler) webAdminURL() string {
	for _, module := range AvailableListeners {
		if module.ModuleKey != "WEBAdminServer" {
			continue
		}
		enabled, _ := module.IsEnabled(o.conf)
		if !enabled {
			return ""
		}
		sec := o.conf.Section(module.ConfigKey)
		port, _ := sec.GetString("port")
		if port == "" {
			return ""
		}

		scheme := "http"
		if ssl, _ := sec.GetBool("use ssl"); ssl {
			scheme = "https"
		}

		return fmt.Sprintf("%s://%s:%s/api/v1", scheme, GlobalMacros["hostname"], port)
	}

	return ""
}

func (o *OpAMPHandler) description(ident *opampIdentity) *protobufs.AgentDescription {
	hostName := GlobalMacros["hostname"]
	nonIdent := []*protobufs.KeyValue{
		kv("os", runtime.GOOS), kv("arch", runtime.GOARCH),
		kv("config_date", o.runSet.configDate.Format(time.RFC3339)),
	}
	if webAdmin := o.webAdminURL(); webAdmin != "" {
		nonIdent = append(nonIdent, kv("host.admin_url", webAdmin))
	}
	for _, ip := range hostIPs() {
		nonIdent = append(nonIdent, kv("host.ip", ip))
	}
	if u, err := user.Current(); err == nil {
		nonIdent = append(nonIdent, kv("local_user", u.Username))
	}
	if info, err := host.Info(); err == nil {
		boot := time.Unix(int64(info.BootTime), 0) //nolint:gosec // fits
		nonIdent = append(nonIdent, kv("os_version", info.PlatformVersion), kv("system_boot_time", boot.UTC().Format(time.RFC3339)))
	}
	if cert := o.certExpiry(); cert != "" {
		nonIdent = append(nonIdent, kv("cert_expires", cert))
	}

	return &protobufs.AgentDescription{
		IdentifyingAttributes: []*protobufs.KeyValue{
			kv("host_name", hostName), kv("agent_name", "snclient"), kv("agent_version", o.snc.Version()),
			kv("service.instance.id", ident.InstanceUID),
		},
		NonIdentifyingAttributes: nonIdent,
	}
}

func (o *OpAMPHandler) certExpiry() string {
	cert := o.clientCert()
	if cert == nil {
		return ""
	}

	return cert.NotAfter.UTC().Format(time.RFC3339)
}

func (o *OpAMPHandler) statusFile() string {
	return filepath.Join(o.stateDir, "remote_config_status.json")
}

func (o *OpAMPHandler) loadRemoteStatus() *protobufs.RemoteConfigStatus {
	data, err := os.ReadFile(o.statusFile())
	if err != nil {
		return nil
	}
	saved := &opampRemoteStatus{}
	if json.Unmarshal(data, saved) != nil {
		return nil
	}
	hash, _ := hex.DecodeString(saved.Hash)

	return &protobufs.RemoteConfigStatus{LastRemoteConfigHash: hash, Status: protobufs.RemoteConfigStatuses(saved.Status), ErrorMessage: saved.Error}
}

func (o *OpAMPHandler) reportRemoteStatus(hash []byte, status protobufs.RemoteConfigStatuses, errMsg string) {
	if err := writeJSONFile(o.statusFile(), opampRemoteStatus{Hash: hex.EncodeToString(hash), Status: int32(status), Error: errMsg}); err != nil {
		log.Warnf("[opamp] %s", err.Error())
	}
	o.mutex.Lock()
	opampClient := o.client
	o.mutex.Unlock()
	if opampClient != nil {
		_ = opampClient.SetRemoteConfigStatus(&protobufs.RemoteConfigStatus{LastRemoteConfigHash: hash, Status: status, ErrorMessage: errMsg})
	}
}

func (o *OpAMPHandler) onMessage(msg *types.MessageData) {
	if msg.RemoteConfig == nil {
		return
	}
	hash := msg.RemoteConfig.GetConfigHash()
	// the server resends the set after every restart, do not reload for an unchanged set
	if saved := o.loadRemoteStatus(); saved != nil && bytes.Equal(saved.GetLastRemoteConfigHash(), hash) &&
		saved.GetStatus() == protobufs.RemoteConfigStatuses_RemoteConfigStatuses_APPLIED {
		o.reportRemoteStatus(hash, saved.GetStatus(), "")

		return
	}
	if err := o.applyRemoteConfig(msg.RemoteConfig); err != nil {
		log.Warnf("[opamp] remote config rejected: %s", err.Error())
		o.reportRemoteStatus(hash, protobufs.RemoteConfigStatuses_RemoteConfigStatuses_FAILED, err.Error())

		return
	}
	// the reload replaces this module, so record the result first
	o.reportRemoteStatus(hash, protobufs.RemoteConfigStatuses_RemoteConfigStatuses_APPLIED, "")
	o.snc.osSignalChannel <- syscall.SIGHUP
}

func stageRemoteFile(policy *remotePolicy, dir, name string, body []byte) error {
	if err := policy.checkINI(name, string(body)); err != nil {
		return err
	}

	return writeFile(filepath.Join(dir, name), body)
}

func (o *OpAMPHandler) applyRemoteConfig(remote *protobufs.AgentRemoteConfig) error {
	policy, ok, err := newRemotePolicy(o.conf)
	switch {
	case err != nil:
		return err
	case !ok:
		return fmt.Errorf("no local [%s] policy", remotePolicySection)
	}

	newDir, oldDir, curDir := o.stateDir+"/config.new", o.stateDir+"/config.old", o.stateDir+"/config"
	_ = os.RemoveAll(newDir)
	if mkErr := os.MkdirAll(newDir, 0o700); mkErr != nil {
		return fmt.Errorf("creating %s: %s", newDir, mkErr.Error())
	}
	defer os.RemoveAll(newDir)

	for name, file := range remote.GetConfig().GetConfigMap() {
		if name != filepath.Base(name) || !strings.HasSuffix(name, ".ini") || strings.HasPrefix(name, ".") {
			return fmt.Errorf("%s: only plain .ini file names are accepted", name)
		}
		if stageErr := stageRemoteFile(policy, newDir, name, file.GetBody()); stageErr != nil {
			return stageErr
		}
	}

	// switch the whole set at once, restore the last working set if the reload fails
	_ = os.RemoveAll(oldDir)
	hadOld := os.Rename(curDir, oldDir) == nil
	restore := func() {
		_ = os.RemoveAll(curDir)
		if hadOld {
			_ = os.Rename(oldDir, curDir)
		}
	}
	if err = os.Rename(newDir, curDir); err != nil {
		restore()

		return fmt.Errorf("activating config failed: %s", err.Error())
	}
	if _, err = o.snc.ReadConfiguration(o.runSet.files); err != nil {
		restore()

		return err
	}
	_ = os.RemoveAll(oldDir)

	return nil
}
