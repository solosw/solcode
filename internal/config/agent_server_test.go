package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAgentServerConfig(t *testing.T) {
	var cfg AgentServerConfig
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:10086" {
		t.Fatalf("default listen = %q", cfg.Listen)
	}
	for _, addr := range []string{"127.0.0.1", "127.0.0.1:-1", "127.0.0.1:65536", "127.0.0.1:http"} {
		c := AgentServerConfig{Enabled: true, Listen: addr}
		if err := c.Normalize(); err == nil {
			t.Errorf("accepted invalid listen address %q", addr)
		}
	}
	if Default().AgentServer.Enabled != true || Default().AgentServer.Listen != "127.0.0.1:10086" {
		t.Fatalf("agent server is not enabled by default: %+v", Default().AgentServer)
	}
}

func TestAgentServerDestructiveHintConfig(t *testing.T) {
	cfg := Default()
	if cfg.AgentServer.DestructiveHint {
		t.Fatal("destructive hints enabled by default")
	}
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(path, []byte(`{"agent_server":{"destructive_hint":true}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := loadFile(&cfg, path); err != nil {
		t.Fatal(err)
	}
	if !cfg.AgentServer.DestructiveHint {
		t.Fatal("destructive_hint was not loaded")
	}
	if err := applyJSONConfig(&cfg, []byte(`{"agent_server":{"listen":"127.0.0.1:0"}}`)); err != nil {
		t.Fatal(err)
	}
	if !cfg.AgentServer.DestructiveHint {
		t.Fatal("partial overlay reset destructive_hint")
	}
	if err := applyJSONConfig(&cfg, []byte(`{"agent_server":{"destructive_hint":false}}`)); err != nil {
		t.Fatal(err)
	}
	if cfg.AgentServer.DestructiveHint {
		t.Fatal("destructive_hint was not disabled")
	}
	if err := applyJSONConfig(&cfg, []byte(`{"agent_server":{"destructive_hint":"true"}}`)); err == nil {
		t.Fatal("accepted invalid destructive_hint field type")
	}
}

func TestAgentServerTLSConfig(t *testing.T) {
	for _, tc := range []struct {
		name, cert, key    string
		enabled, wantError bool
	}{
		{"http", "", "", true, false},
		{"https", "cert.pem", "key.pem", true, false},
		{"cert only", "cert.pem", "", true, true},
		{"key only", "", "key.pem", true, true},
		{"blank key", "cert.pem", " ", true, true},
		{"disabled", "cert.pem", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := AgentServerConfig{Enabled: tc.enabled, TLSCertFile: tc.cert, TLSKeyFile: tc.key}
			if err := c.Normalize(); (err != nil) != tc.wantError {
				t.Fatalf("Normalize() = %v, want error %v", err, tc.wantError)
			}
		})
	}
	cfg := Default()
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(path, []byte(`{"agent_server":{"listen":"127.0.0.1:0","tls_cert_file":" /cert.pem ","tls_key_file":" /key.pem "}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := loadFile(&cfg, path); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if !cfg.AgentServer.Enabled || cfg.AgentServer.Listen != "127.0.0.1:0" || cfg.AgentServer.TLSCertFile != "/cert.pem" || cfg.AgentServer.TLSKeyFile != "/key.pem" {
		t.Fatalf("TLS settings were not loaded and normalized: %+v", cfg.AgentServer)
	}
	if err := applyJSONConfig(&cfg, []byte(`{"agent_server":{"enabled":false}}`)); err != nil {
		t.Fatal(err)
	}
	if cfg.AgentServer.Enabled || cfg.AgentServer.TLSCertFile != "/cert.pem" || cfg.AgentServer.TLSKeyFile != "/key.pem" {
		t.Fatalf("partial overlay lost previous TLS settings: %+v", cfg.AgentServer)
	}
	if err := applyJSONConfig(&cfg, []byte(`{"agent_server":{"tls_cert_file":true}}`)); err == nil {
		t.Fatal("accepted invalid TLS file field type")
	}
}
