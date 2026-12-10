package config

import (
	"fmt"
	"net"
	"strconv"
	"strings"
)

// AgentServerConfig exposes the backend's tools over Streamable HTTP MCP.
// It is enabled by default and can be disabled in settings.
type AgentServerConfig struct {
	DestructiveHint bool   `json:"destructive_hint,omitempty"`
	Enabled         bool   `json:"enabled,omitempty"`
	Listen          string `json:"listen,omitempty"`
	TLSCertFile     string `json:"tls_cert_file,omitempty"`
	TLSKeyFile      string `json:"tls_key_file,omitempty"`
}

func (c *AgentServerConfig) Normalize() error {
	c.Listen = strings.TrimSpace(c.Listen)
	c.TLSCertFile = strings.TrimSpace(c.TLSCertFile)
	c.TLSKeyFile = strings.TrimSpace(c.TLSKeyFile)
	if c.Listen == "" {
		c.Listen = "127.0.0.1:10086"
	}
	if !c.Enabled {
		return nil
	}
	if (c.TLSCertFile == "") != (c.TLSKeyFile == "") {
		return fmt.Errorf("agent_server: tls_cert_file and tls_key_file must be configured together")
	}
	_, port, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return fmt.Errorf("agent_server.listen: %w", err)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 0 || n > 65535 {
		return fmt.Errorf("agent_server.listen: invalid port %q", port)
	}
	return nil
}
