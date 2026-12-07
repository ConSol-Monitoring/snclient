package snclient

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

// certRenewInterval re-checks the client certificate validity.
const certRenewInterval = time.Hour

// clientCert returns the parsed outbound client certificate if installed.
func (o *OpAMPHandler) clientCert() *x509.Certificate {
	data, err := os.ReadFile(filepath.Join(o.stateDir, "client.crt"))
	if err != nil {
		return nil
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil
	}

	return cert
}

// certRenewalDue reports whether less than one third of the certificate
// validity remains.
func certRenewalDue(cert *x509.Certificate) bool {
	third := time.Now().After(cert.NotBefore.Add(cert.NotAfter.Sub(cert.NotBefore) / 3))

	return third
}

// renewCert asks the OPAMP server to re-sign the stored CSR and installs the
// answer. The endpoint is plain HTTPS, authenticated like registration.
func (o *OpAMPHandler) renewCert(ctx context.Context, ident *opampIdentity) error {
	serverURL := ident.URL
	if serverURL == "" {
		serverURL, _ = o.section.GetString("url")
	}
	if serverURL == "" {
		return fmt.Errorf("no opamp url configured")
	}
	renewURL, err := url.JoinPath(serverURL, "cert/renew")
	if err != nil {
		return fmt.Errorf("renew url: %w", err)
	}
	csr, err := o.pendingCSR(GlobalMacros["hostname"])
	if err != nil {
		return err
	}
	body, err := json.Marshal(map[string]string{"csr": csr})
	if err != nil {
		return fmt.Errorf("encoding csr: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, renewURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("renew request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	// instance_uid and secret identify the agent for the re-sign
	req.Header.Set("Authorization", "Bearer "+ident.Secret)
	httpClient := o.httpClient()
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("certificate renewal failed: %s", redactQuery(err.Error(), renewURL))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("certificate renewal failed: %s", resp.Status)
	}
	cert := &struct {
		Certificate string `json:"certificate"`
	}{}
	if err = json.NewDecoder(io.LimitReader(resp.Body, opampMaxBody)).Decode(cert); err != nil {
		return fmt.Errorf("certificate renewal response: %s", err.Error())
	}
	if cert.Certificate == "" {
		return fmt.Errorf("certificate renewal response has no certificate")
	}
	if err := writeFile(filepath.Join(o.stateDir, "client.crt"), []byte(cert.Certificate)); err != nil {
		return err
	}

	return nil
}

// renewLoop renews the outbound client certificate when less than one third
// of its validity remains, then reconnects to use the new certificate.
func (o *OpAMPHandler) renewLoop(ctx context.Context) {
	ticker := time.NewTicker(certRenewInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		cert := o.clientCert()
		if cert == nil || !certRenewalDue(cert) {
			continue
		}
		ident, err := o.identity(ctx)
		if err != nil {
			log.Warnf("[opamp] certificate renewal: %s", err.Error())

			continue
		}
		if err = o.renewCert(ctx, ident); err != nil {
			log.Warnf("[opamp] certificate renewal failed: %s", err.Error())

			continue
		}
		log.Infof("[opamp] client certificate renewed, reconnecting")
		o.mutex.Lock()
		useWS := o.useWS
		o.mutex.Unlock()
		o.stopClient(ctx)
		err = o.startClient(ctx, ident, useWS, false)
		if err != nil {
			log.Warnf("[opamp] reconnect after renewal: %s", err.Error())
		}
	}
}

// stopClient stops the running OPAMP client, if any.
func (o *OpAMPHandler) stopClient(ctx context.Context) {
	o.mutex.Lock()
	old := o.client
	o.client = nil
	o.mutex.Unlock()
	if old != nil {
		stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_ = old.Stop(stopCtx)
	}
}
