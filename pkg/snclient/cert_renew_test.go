package snclient

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaultTypes(t *testing.T) {
	// type declared on the section's own defaults
	assert.Equal(t, TypeBool, mustType(t, "/settings/external scripts", "allow arguments"))
	// module switch type from the /modules defaults
	assert.Equal(t, TypeBool, mustType(t, "/modules", "OpAMPClient"))
	// inherited from the sibling default section
	assert.Equal(t, TypeDuration, mustType(t, "/settings/system/unix", "metrics interval"))
	// inherited from /settings/default (merged listener defaults)
	assert.Equal(t, TypeDuration, mustType(t, "/settings/NRPE/server", "timeout"))
	assert.Equal(t, TypeBool, mustType(t, "/settings/WEB/server", "use ssl"))
	// a key with no declared type anywhere has no declared type
	typ, typed := defaultType("/settings/log", "verbose")
	assert.False(t, typed)
	assert.Equal(t, TypeString, typ)
}

func mustType(t *testing.T, section, key string) ConfigType {
	t.Helper()
	typ, typed := defaultType(section, key)
	require.True(t, typed)

	return typ
}

func TestValidateConfigTypes(t *testing.T) {
	conf := NewConfig(false)
	conf.Section("/settings/OpAMP").Set("request timeout", "30")
	conf.Section("/modules").Set("OpAMPClient", "enabled")
	// unknown key in a known section is a warning
	conf.Section("/settings/OpAMP").Set("future key", "x")
	// unknown section is allowed (forward compatibility)
	conf.Section("/settings/new feature").Set("anything", "goes")
	// the updates channel section holds user-defined channel names; they are
	// not unknown keys, but their values are validated as urls
	conf.Section("/settings/updates/channel").Set("local", "file://./snclient")
	warnings, err := validateConfigTypes(conf)
	require.NoError(t, err)
	assert.Contains(t, warnings, "/settings/OpAMP: unknown key future key")
	assert.NotContains(t, warnings, "local")

	// a channel value that is not a url is an error
	urlConf := NewConfig(false)
	urlConf.Section("/settings/updates/channel").Set("local", "not a url")
	_, urlErr := validateConfigTypes(urlConf)
	require.Error(t, urlErr)
	assert.Contains(t, urlErr.Error(), "local")
	assert.Contains(t, urlErr.Error(), "not a url")

	// bool key with a non-bool value is an error (set via defaults has no
	// file location, so the message carries only section and key)
	conf.Section("/modules").Set("OpAMPClient", "maybe")
	_, err = validateConfigTypes(conf)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "/modules: OpAMPClient: not a bool")

	// a value set from a file reports the file and line
	file := filepath.Join(t.TempDir(), "snclient.ini")
	require.NoError(t, writeFile(file, []byte("[/modules]\nUpdates = maybe\n")))
	fileConf := NewConfig(false)
	require.NoError(t, fileConf.ParseINIFile(file, nil))
	_, err = validateConfigTypes(fileConf)
	require.Error(t, err)
	// the value is on line 2 (the section header is line 1)
	assert.Contains(t, err.Error(), "Updates: not a bool")
	assert.Contains(t, err.Error(), ":2: /modules")

	// duration key with a non-duration value is an error
	conf.Section("/modules").Set("OpAMPClient", "enabled")
	conf.Section("/settings/system/default").Set("metrics interval", "soon")
	_, err = validateConfigTypes(conf)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "metrics interval")
}

func writeTestCert(t *testing.T, dir string, notBefore, notAfter time.Time) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test"},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	require.NoError(t, writeFile(filepath.Join(dir, "client.crt"), certPEM))
	require.NoError(t, writeFile(filepath.Join(dir, "client.key"), keyPEM))

	return x509utilParseCert(t, der)
}

func x509utilParseCert(t *testing.T, der []byte) *x509.Certificate {
	t.Helper()
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return cert
}

func TestHostIPs(t *testing.T) {
	ips := hostIPs()
	// sorted and deduplicated, no loopback
	for i := 1; i < len(ips); i++ {
		assert.LessOrEqual(t, ips[i-1], ips[i], "sorted")
		assert.NotEqual(t, ips[i], ips[i-1], "deduplicated")
	}
	for _, ip := range ips {
		assert.NotEqual(t, "127.0.0.1", ip, "no loopback")
		assert.NotEqual(t, "::1", ip, "no loopback")
	}
}

func TestWebAdminURL(t *testing.T) {
	oldHost := GlobalMacros["hostname"]
	GlobalMacros["hostname"] = "agent.example"
	defer func() { GlobalMacros["hostname"] = oldHost }()

	// enabled admin listener with ssl
	conf := NewConfig(false)
	conf.Section("/modules").Set("WEBAdminServer", "enabled")
	conf.Section("/settings/WEBAdmin/server").Set("port", "8443")
	conf.Section("/settings/WEBAdmin/server").Set("use ssl", "enabled")
	assert.Equal(t, "https://agent.example:8443/api/v1", (&OpAMPHandler{conf: conf}).webAdminURL())

	// http when ssl is off
	conf.Section("/settings/WEBAdmin/server").Set("use ssl", "disabled")
	assert.Equal(t, "http://agent.example:8443/api/v1", (&OpAMPHandler{conf: conf}).webAdminURL())

	// disabled listener yields no url
	conf.Section("/modules").Set("WEBAdminServer", "disabled")
	assert.Empty(t, (&OpAMPHandler{conf: conf}).webAdminURL())
}

func TestCertRenewalDue(t *testing.T) {
	assert.True(t, certRenewalDue(writeTestCert(t, t.TempDir(), time.Now().Add(-2*time.Hour), time.Now().Add(2*time.Hour))),
		"half used is due")
	assert.True(t, certRenewalDue(writeTestCert(t, t.TempDir(), time.Now().Add(-2*time.Hour), time.Now().Add(1*time.Hour))),
		"at expiry it is due")
	assert.False(t, certRenewalDue(writeTestCert(t, t.TempDir(), time.Now().Add(-1*time.Hour), time.Now().Add(10*time.Hour))),
		"one third used is not due")
}

func renewTestHandler(t *testing.T, dir string) *OpAMPHandler {
	t.Helper()
	handler := &OpAMPHandler{
		snc:      NewAgentSimple(&AgentFlags{Mode: ModeServer, ConfigFiles: []string{}}),
		stateDir: dir,
		section:  NewConfigSection(nil, "/settings/OpAMP"),
		conf:     NewConfig(false),
	}
	opts, err := handler.snc.buildClientHTTPOptions(handler.section)
	require.NoError(t, err)
	handler.opts = opts

	return handler
}

func TestCertRenew(t *testing.T) {
	var csr, auth atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(res http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		var payload struct {
			CSR string `json:"csr"`
		}
		_ = json.Unmarshal(body, &payload)
		csr.Store(payload.CSR)
		auth.Store(req.Header.Get("Authorization"))
		//nolint:errchkjson // test server writes a constant payload, encoding cannot fail
		_ = json.NewEncoder(res).Encode(map[string]string{
			"certificate": "-----BEGIN CERTIFICATE-----\nrenewed\n-----END CERTIFICATE-----",
		})
	}))
	defer server.Close()

	dir := t.TempDir()
	handler := renewTestHandler(t, dir)
	ident := &opampIdentity{InstanceUID: "0102030405060708090a0b0c0d0e0f10", Secret: "agent-secret", URL: server.URL}

	require.NoError(t, handler.renewCert(context.Background(), ident))
	assert.NotEmpty(t, csr.Load(), "server received a CSR")
	assert.Equal(t, "Bearer agent-secret", auth.Load())
	data, err := os.ReadFile(filepath.Join(dir, "client.crt"))
	require.NoError(t, err)
	assert.Equal(t, "-----BEGIN CERTIFICATE-----\nrenewed\n-----END CERTIFICATE-----", string(data))
}

func TestCertRenewRejects(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(res http.ResponseWriter, _ *http.Request) {
		res.WriteHeader(http.StatusForbidden)
		_, _ = res.Write([]byte("nope"))
	}))
	defer server.Close()

	handler := renewTestHandler(t, t.TempDir())
	ident := &opampIdentity{InstanceUID: "0102030405060708090a0b0c0d0e0f10", Secret: "agent-secret", URL: server.URL}
	err := handler.renewCert(context.Background(), ident)
	require.Error(t, err, "non-200 must fail")
	assert.Contains(t, err.Error(), "certificate renewal failed")
}

func TestRegisterRejected(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(res http.ResponseWriter, _ *http.Request) {
		res.WriteHeader(http.StatusUnauthorized)
		_, _ = res.Write([]byte("Unauthorized: registration token does not match"))
	}))
	defer server.Close()

	// the test server certificate is not trusted, like the dev setup with insecure = true
	section := NewConfigSection(nil, "/settings/OpAMP")
	section.Set("insecure", "enabled")
	handler := &OpAMPHandler{
		snc:      NewAgentSimple(&AgentFlags{Mode: ModeServer, ConfigFiles: []string{}}),
		stateDir: t.TempDir(),
		section:  section,
		conf:     NewConfig(false),
	}
	opts, err := handler.snc.buildClientHTTPOptions(handler.section)
	require.NoError(t, err)
	handler.opts = opts
	// the url embeds a credential that must never leak into the error
	regURL := "https://user:secretpw@" + strings.TrimPrefix(server.URL, "https://") + "/register"
	_, err = handler.register(context.Background(), regURL)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "registration failed at", "must say it is a registration")
	assert.Contains(t, err.Error(), "401")
	assert.Contains(t, err.Error(), "registration token does not match", "server body surfaces the reason")
	assert.Contains(t, err.Error(), "user:...@", "credential is redacted")
	assert.NotContains(t, err.Error(), "secretpw", "credential must not leak")
}

func TestRegisterTags(t *testing.T) {
	var gotTags string
	server := httptest.NewTLSServer(http.HandlerFunc(func(res http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		var data map[string]string
		_ = json.Unmarshal(body, &data)
		gotTags = data["tags"]
		_, _ = res.Write([]byte(`{"instance_uid":"abcdef0123456789abcdef0123456789","host_name":"host","url":"https://host/opamp","secret":"s"}`))
	}))
	defer server.Close()

	section := NewConfigSection(nil, "/settings/OpAMP")
	section.Set("insecure", "enabled")
	section.Set("tags", "dmz,role=linux")
	handler := &OpAMPHandler{
		snc:      NewAgentSimple(&AgentFlags{Mode: ModeServer, ConfigFiles: []string{}}),
		stateDir: t.TempDir(),
		section:  section,
		conf:     NewConfig(false),
	}
	opts, err := handler.snc.buildClientHTTPOptions(handler.section)
	require.NoError(t, err)
	handler.opts = opts
	regURL := "https://" + strings.TrimPrefix(server.URL, "https://") + "/register"
	ident, err := handler.register(context.Background(), regURL)
	require.NoError(t, err)
	assert.Equal(t, "dmz,role=linux", gotTags, "tags reach the registration body verbatim")
	assert.Equal(t, "abcdef0123456789abcdef0123456789", ident.InstanceUID)
}

func TestPollIntervalConfig(t *testing.T) {
	for raw, want := range map[string]time.Duration{
		"":          opampDefaultPoll,
		"45s":       45 * time.Second,
		"-10s":      opampDefaultPoll,
		"60":        60 * time.Second,
		"5m":        5 * time.Minute,
		"not a dur": opampDefaultPoll,
	} {
		section := NewConfigSection(nil, "/settings/OpAMP")
		section.Set("poll interval", raw)
		poll, _ := section.GetDuration("poll interval")
		if poll <= 0 {
			poll = opampDefaultPoll
		}
		assert.Equal(t, want, poll, "poll interval %q", raw)
	}
}

func TestPollRejectedHint(t *testing.T) {
	hint := pollRejectedHint("https://192.168.99.99/dev/opamp", "/tmp/opamp/agent.json")
	assert.Contains(t, hint, "poll credentials")
	assert.Contains(t, hint, "/tmp/opamp/agent.json")
	assert.NotContains(t, hint, "registration failed")
}
