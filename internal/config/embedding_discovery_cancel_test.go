package config

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestEmbeddingStartupProbeHonorsDeadline(t *testing.T) {
	var probes atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"data":[{"id":"text-embedding-a"},{"id":"text-embedding-b"}]}`))
			return
		}
		probes.Add(1)
		close(started)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer func() {
		close(release)
		server.Close()
	}()
	path := embeddingStartupFile(t, server.URL, `{}`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-started
		cancel()
	}()
	before := time.Now()
	cfg, err := LoadForStartup(ctx, path)
	<-done
	if err != nil {
		t.Fatal(err)
	}
	if probes.Load() != 1 || cfg.EmbeddingEnabled() || time.Since(before) > time.Second {
		t.Fatalf("cancellation failed: probes=%d enabled=%v elapsed=%s", probes.Load(), cfg.EmbeddingEnabled(), time.Since(before))
	}
}
