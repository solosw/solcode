package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/solosw/solcode/internal/app"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/mcpserver"
)

func startAgentHTTP(ctx context.Context, cfg config.Config, stopBackend context.CancelFunc, log io.Writer) (func(), error) {
	if !cfg.AgentServer.Enabled {
		return func() {}, nil
	}
	if err := cfg.AgentServer.Normalize(); err != nil {
		return nil, err
	}
	scheme := "http"
	var tlsConfig *tls.Config
	if cfg.AgentServer.TLSCertFile != "" {
		certificate, err := tls.LoadX509KeyPair(cfg.AgentServer.TLSCertFile, cfg.AgentServer.TLSKeyFile)
		if err != nil {
			return nil, fmt.Errorf("load agent MCP TLS certificate: %w", err)
		}
		tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate}}
		scheme = "https"
	}
	handler, err := mcpserver.NewHandler(func(ctx context.Context) (mcpserver.Backend, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return app.NewExternalToolSession(cfg)
	}, mcpserver.Options{Version: version, DestructiveHint: cfg.AgentServer.DestructiveHint})
	if err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp", cfg.AgentServer.Listen)
	if err != nil {
		_ = handler.Close()
		return nil, fmt.Errorf("listen for agent MCP: %w", err)
	}
	mux := http.NewServeMux()
	mux.Handle("/mcp", handler)
	server := &http.Server{
		Handler: mux, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
		BaseContext: func(net.Listener) context.Context { return ctx },
		TLSConfig:   tlsConfig,
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		var err error
		if tlsConfig != nil {
			err = server.ServeTLS(listener, "", "")
		} else {
			err = server.Serve(listener)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(log, "agent MCP server: %v\n", err)
			stopBackend()
		}
	}()
	fmt.Fprintf(log, "agent MCP: %s://%s/mcp (no authentication; any web origin)\n", scheme, listener.Addr())
	return func() {
		_ = handler.Close()
		_ = server.Close()
		<-done
	}, nil
}
