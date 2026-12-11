package acp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/session"
)

func TestACPSwarmV2LinksExpandedUserMessage(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"reply","type":"message","role":"assistant","model":"test","stop_reason":"end_turn","content":[{"type":"text","text":"reviewed"}],"usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	defer upstream.Close()
	project, sessions := t.TempDir(), t.TempDir()
	client := newACPHarnessWithConfig(t, func(cfg config.Config) config.Config {
		cfg.WorkDir, cfg.Session.Dir = project, sessions
		cfg.BaseURL, cfg.APIFormat, cfg.Model, cfg.Stream = upstream.URL, "anthropic", "test", false
		disabled := false
		cfg.CodeGraph.Enabled = &disabled
		return cfg
	}, nil)
	initializeV2Test(t, client, false)
	created := createV2TestSession(t, client, project)
	v2TestPrompt(t, client, map[string]any{"sessionId": created.SessionID, "prompt": []ContentBlock{{Type: "text", Text: "/swarm Review this project"}}})
	sess := client.server.getSession(created.SessionID)
	waitFor(t, func() bool { sess.mu.Lock(); defer sess.mu.Unlock(); return !sess.prompting })
	current, err := sess.application.Sessions.Load(t.Context(), session.SessionID(sess.persistID()))
	if err != nil {
		t.Fatal(err)
	}
	sess.mu.Lock()
	records := append([]v2PromptRecord(nil), sess.v2Prompts...)
	sess.mu.Unlock()
	if len(records) != 1 {
		t.Fatalf("prompt records=%+v", records)
	}
	record := records[0]
	if record.TranscriptIndex >= len(current.Messages) || record.Fingerprint == "" || record.Fingerprint != v2Fingerprint(current.Messages[record.TranscriptIndex]) {
		t.Fatalf("expanded prompt not linked to durable user message: %+v (%d messages)", record, len(current.Messages))
	}
}
