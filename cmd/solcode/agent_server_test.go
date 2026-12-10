package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/singleton"
)

type agentOriginTransport struct {
	base http.RoundTripper
}

func (t agentOriginTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Origin", "https://any-origin.example")
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(r)
}

func TestAgentHTTPRunsWithSingletonAndStops(t *testing.T) {
	for _, scheme := range []string{"http", "https"} {
		t.Run(scheme, func(t *testing.T) {
			// Keep the Unix socket short enough for macOS.
			dir, err := os.MkdirTemp("/tmp", "sc-mcp-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			path := filepath.Join(dir, "s.sock")
			cfg := config.Default()
			cfg.AgentServer = config.AgentServerConfig{Enabled: true, Listen: "127.0.0.1:0"}
			transport := http.DefaultTransport.(*http.Transport).Clone()
			defer transport.CloseIdleConnections()
			if scheme == "https" {
				certFile, keyFile, roots := agentTestCertificate(t)
				cfg.AgentServer.TLSCertFile = certFile
				cfg.AgentServer.TLSKeyFile = keyFile
				transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
			}
			httpClient := &http.Client{Transport: agentOriginTransport{base: transport}, Timeout: 5 * time.Second}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var logs bytes.Buffer
			ready := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				done <- singleton.Serve(ctx, path, 0, func(context.Context, net.Conn) {}, func(ctx context.Context) (func(), error) {
					cleanup, err := startAgentHTTP(ctx, cfg, cancel, &logs)
					close(ready)
					return cleanup, err
				})
			}()
			select {
			case <-ready:
			case <-time.After(5 * time.Second):
				t.Fatal("HTTP startup blocked")
			}
			endpoint := strings.Fields(strings.TrimPrefix(strings.Split(logs.String(), "\n")[0], "agent MCP: "))[0]
			if !strings.HasPrefix(endpoint, scheme+"://127.0.0.1:") {
				t.Fatalf("startup logs: %s", logs.String())
			}
			if !strings.Contains(logs.String(), "no authentication; any web origin") {
				t.Fatalf("startup log should describe anonymous access: %s", logs.String())
			}
			client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
			deadline, stop := context.WithTimeout(ctx, 5*time.Second)
			defer stop()
			sess, err := client.Connect(deadline, &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: httpClient, MaxRetries: -1}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Close()
			resp, err := httpClient.Post(endpoint, "application/json", strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusUnauthorized {
				t.Fatal("anonymous MCP endpoint unexpectedly requires authentication")
			}
			if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
				t.Fatalf("wildcard CORS header = %q", got)
			}
			if scheme == "https" {
				if resp.TLS == nil || resp.TLS.Version < tls.VersionTLS12 {
					t.Fatal("MCP response did not use TLS 1.2 or later")
				}
				if resp, err := http.Get(endpoint); err == nil {
					_ = resp.Body.Close()
					t.Fatal("untrusted certificate was accepted")
				}
				plain, err := httpClient.Get(strings.Replace(endpoint, "https://", "http://", 1))
				if err != nil {
					t.Fatal(err)
				}
				_ = plain.Body.Close()
				if plain.StatusCode != http.StatusBadRequest {
					t.Fatalf("plaintext request to TLS port = %d", plain.StatusCode)
				}
			}
			if !singleton.Status(deadline, path) {
				t.Fatal("ACP socket is unavailable while MCP runs")
			}
			if err := singleton.Stop(deadline, path); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("MCP prevented backend shutdown")
			}
			if resp, err := httpClient.Get(endpoint); err == nil {
				_ = resp.Body.Close()
				t.Fatal("HTTP listener remains after backend stop")
			}
		})
	}
}

func agentTestCertificate(t *testing.T) (string, string, *x509.CertPool) {
	t.Helper()
	server := httptest.NewTLSServer(nil)
	certificate := server.TLS.Certificates[0]
	server.Close()
	key, err := x509.MarshalPKCS8PrivateKey(certificate.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Certificate[0]})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certFile, certPEM, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, keyPEM, 0600); err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(certPEM) {
		t.Fatal("could not trust test certificate")
	}
	return certFile, keyFile, roots
}

func TestAgentHTTPSRejectsInvalidCertificateBeforeListening(t *testing.T) {
	certFile, keyFile, _ := agentTestCertificate(t)
	for _, tc := range []struct {
		name, cert, key string
	}{
		{"missing", certFile + ".missing", keyFile},
		{"invalid", keyFile, certFile},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.AgentServer = config.AgentServerConfig{Enabled: true, Listen: "127.0.0.1:0", TLSCertFile: tc.cert, TLSKeyFile: tc.key}
			var logs bytes.Buffer
			cleanup, err := startAgentHTTP(t.Context(), cfg, func() { t.Error("unexpected backend stop") }, &logs)
			if cleanup != nil {
				cleanup()
			}
			if err == nil || !strings.Contains(err.Error(), "load agent MCP TLS certificate") {
				t.Fatalf("TLS startup error = %v", err)
			}
			if logs.Len() != 0 {
				t.Fatalf("invalid TLS settings announced an endpoint: %s", logs.String())
			}
		})
	}
}
