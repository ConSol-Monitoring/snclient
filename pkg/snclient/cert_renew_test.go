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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfigSchemaTypes(t *testing.T) {
	schema := newConfigSchema()

	// bool from DefaultConfig
	assert.Equal(t, TypeBool, schema.Sections["/settings/external scripts"]["allow arguments"].Type)
	// module switch from moduleConfigDefaults
	assert.Equal(t, TypeBool, schema.Sections["/settings/OpAMP"]["OpAMPClient"].Type)
	// suffixed duration from DefaultConfig
	assert.Equal(t, TypeDuration, schema.Sections["/settings/system/default"]["metrics interval"].Type)
	// plain numbers stay type-less (ambiguous seconds vs counts)
	assert.Equal(t, TypeString, schema.Sections["/settings/OpAMP"]["request timeout"].Type)
	// plain numbers stay type-less (ambiguous seconds vs counts)
	assert.Equal(t, TypeString, schema.Sections["/settings/check/files"]["max files limit"].Type)
	// tls min version must not be treated as a bool/duration
	assert.Equal(t, TypeString, schema.Sections["/settings/default"]["tls min version"].Type)
}

func TestConfigSchemaCheckTypes(t *testing.T) {
	conf := NewConfig(false)
	conf.Section("/settings/OpAMP").Set("request timeout", "30")
	conf.Section("/modules").Set("OpAMPClient", "enabled")
	// unknown key in a known section is a warning, not an error
	conf.Section("/settings/OpAMP").Set("future key", "x")
	// unknown section is allowed
	conf.Section("/settings/new feature").Set("anything", "goes")

	schema := newConfigSchema()
	warnings, err := schema.CheckTypes(conf)
	require.NoError(t, err)
	assert.NotEmpty(t, warnings)
	assert.Contains(t, warnings[0], "future key")

	// bool key with a non-bool value is an error
	conf.Section("/modules").Set("OpAMPClient", "maybe")
	_, err = schema.CheckTypes(conf)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "OpAMPClient")

	// duration key with a non-duration value is an error
	conf.Section("/modules").Set("OpAMPClient", "enabled")
	conf.Section("/settings/system/default").Set("metrics interval", "soon")
	_, err = schema.CheckTypes(conf)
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
