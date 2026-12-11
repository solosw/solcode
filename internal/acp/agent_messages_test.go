package acp

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/agentsession"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/session"
)

func messageACPClient(t *testing.T, version int, handle http.HandlerFunc) (*harnessClient, *acpSession) {
	t.Helper()
	endpoint := httptest.NewServer(handle)
	t.Cleanup(endpoint.Close)
	client := newACPHarnessWithConfig(t, func(cfg config.Config) config.Config {
		cfg.BaseURL, cfg.APIFormat, cfg.Model, cfg.Stream = endpoint.URL, "anthropic", "test", false
		cfg.Memory.Enabled = false
		cfg.Checkpoint.Enabled = false
		disabled := false
		cfg.CodeGraph.Enabled = &disabled
		return cfg
	}, nil)
	var id string
	if version == 2 {
		initializeV2Test(t, client, false)
		id = createV2TestSession(t, client, t.TempDir()).SessionID
	} else {
		mustCall(t, client, MethodInitialize, map[string]any{"protocolVersion": 1})
		var created SessionNewResult
		if err := json.Unmarshal(mustCall(t, client, MethodSessionNew, SessionNewParams{Cwd: t.TempDir()}), &created); err != nil {
			t.Fatal(err)
		}
		id = created.SessionID
	}
	sess := client.server.getSession(id)
	waitFor(t, func() bool {
		sess.mu.Lock()
		defer sess.mu.Unlock()
		return sess.triggerID == sess.persistID()
	})
	return client, sess
}

func messageResponse(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"id":"response","type":"message","role":"assistant","model":"test","stop_reason":"end_turn","content":[{"type":"text","text":"handled"}],"usage":{"input_tokens":1,"output_tokens":1}}`)
}

func queueACPMessage(t *testing.T, sess *acpSession) agent.Message {
	t.Helper()
	message := agent.Message{ID: agent.NewID("message"), SenderID: "worker", RecipientID: agent.AgentID(sess.persistID()), RecipientMain: true, RecipientSessionID: sess.persistID(), ProjectDir: sess.workDir, Text: "Review the child result", CreatedAt: time.Now().UTC()}
	if err := agentsession.NewFileStore(sess.cfg.Session.Dir).SaveMessage(t.Context(), message); err != nil {
		t.Fatal(err)
	}
	select {
	case sess.triggerWake <- struct{}{}:
	default:
	}
	return message
}

func waitACPIdle(t *testing.T, sess *acpSession) {
	t.Helper()
	waitFor(t, func() bool { sess.mu.Lock(); defer sess.mu.Unlock(); return !sess.prompting })
}

func TestACPAgentMessagesIdleWakeAndV2DurableLink(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run(string(rune('0'+version)), func(t *testing.T) {
			bodies := make(chan string, 4)
			client, sess := messageACPClient(t, version, func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				bodies <- string(body)
				messageResponse(w)
			})
			mustCall(t, client, MethodSessionPrompt, SessionPromptParams{SessionID: sess.id, Prompt: []ContentBlock{{Type: "text", Text: "Original request"}}})
			<-bodies
			waitACPIdle(t, sess)
			message := queueACPMessage(t, sess)
			select {
			case <-bodies:
			case <-time.After(4 * time.Second):
				t.Fatal("idle mailbox did not wake main")
			}
			waitACPIdle(t, sess)
			current, err := sess.application.Sessions.Load(t.Context(), session.SessionID(sess.persistID()))
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, m := range current.Messages {
				for _, b := range m.Content {
					if b.OfText != nil && b.OfText.Text == message.ContextText() {
						count++
					}
				}
			}
			if count != 1 {
				t.Fatalf("mail prompt appears %d times", count)
			}
			pending, err := sess.application.Coordinator.ParentMessages(t.Context(), agent.Scope{ParentID: message.RecipientID, ParentSessionID: sess.persistID(), WorkDir: sess.workDir})
			if err != nil || len(pending) != 0 {
				t.Fatalf("mail not acknowledged: %+v %v", pending, err)
			}
			if version == 2 {
				sess.mu.Lock()
				records := append([]v2PromptRecord(nil), sess.v2Prompts...)
				sess.mu.Unlock()
				if len(records) != 2 || records[1].MessageID != "agent-message-"+message.ID || records[1].Fingerprint == "" {
					t.Fatalf("wake not durably linked: %+v", records)
				}
			}
		})
	}
}

func TestACPAgentMessagesNewSessionReceivesBeforeFirstUserPrompt(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run(string(rune('0'+version)), func(t *testing.T) {
			var calls atomic.Int32
			_, sess := messageACPClient(t, version, func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				messageResponse(w)
			})
			message := queueACPMessage(t, sess)
			waitFor(t, func() bool { return calls.Load() == 1 })
			waitACPIdle(t, sess)
			pending, err := sess.application.Coordinator.ParentMessages(t.Context(), agent.Scope{ParentID: message.RecipientID, ParentSessionID: sess.persistID(), WorkDir: sess.workDir})
			if err != nil || len(pending) != 0 {
				t.Fatalf("new session did not consume mail: %+v %v", pending, err)
			}
		})
	}
}

func TestACPAgentMessagesBusyRunsAtNormalBoundary(t *testing.T) {
	var calls atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	client, sess := messageACPClient(t, 2, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		messageResponse(w)
	})
	mustCall(t, client, MethodSessionPrompt, SessionPromptParams{SessionID: sess.id, Prompt: []ContentBlock{{Type: "text", Text: "Busy request"}}})
	<-entered
	queueACPMessage(t, sess)
	if calls.Load() != 1 {
		t.Fatal("busy main started a second model loop")
	}
	close(release)
	waitFor(t, func() bool { return calls.Load() == 2 })
	waitACPIdle(t, sess)
	sess.mu.Lock()
	records := len(sess.v2Prompts)
	sess.mu.Unlock()
	if records != 1 {
		t.Fatalf("busy message created an extra idle prompt: %d", records)
	}
}

func TestACPAgentMessagesCancelRetainsPendingMail(t *testing.T) {
	var calls atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	client, sess := messageACPClient(t, 2, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		calls.Add(1)
		close(entered)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	})
	mustCall(t, client, MethodSessionPrompt, SessionPromptParams{SessionID: sess.id, Prompt: []ContentBlock{{Type: "text", Text: "Cancel request"}}})
	<-entered
	message := queueACPMessage(t, sess)
	mustCall(t, client, MethodSessionCancel, SessionCancelParams{SessionID: sess.id})
	waitACPIdle(t, sess)
	pending, err := sess.application.Coordinator.ParentMessages(t.Context(), agent.Scope{ParentID: message.RecipientID, ParentSessionID: sess.persistID(), WorkDir: sess.workDir})
	if err != nil || len(pending) != 1 || calls.Load() != 1 {
		t.Fatalf("cancel lost mail or restarted: %+v %v calls=%d", pending, err, calls.Load())
	}
	if _, ok := sess.application.NextSessionTrigger(sess.persistID(), sess.workDir); ok {
		t.Fatal("cancelled mailbox immediately restarted")
	}
}

func TestACPAgentMessagesV2AcceptanceFailureLeavesMailPending(t *testing.T) {
	var calls atomic.Int32
	client, sess := messageACPClient(t, 2, func(w http.ResponseWriter, r *http.Request) { calls.Add(1); messageResponse(w) })
	mustCall(t, client, MethodSessionPrompt, SessionPromptParams{SessionID: sess.id, Prompt: []ContentBlock{{Type: "text", Text: "Initialize"}}})
	waitACPIdle(t, sess)
	path := v2PromptPath(sess.cfg.Session.Dir, sess.id)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	message := queueACPMessage(t, sess)
	waitFor(t, func() bool {
		for _, update := range client.v2Snapshot() {
			if update.Update.Error != nil {
				return true
			}
		}
		return false
	})
	waitACPIdle(t, sess)
	pending, err := sess.application.Coordinator.ParentMessages(t.Context(), agent.Scope{ParentID: message.RecipientID, ParentSessionID: sess.persistID(), WorkDir: sess.workDir})
	if err != nil || len(pending) != 1 || calls.Load() != 1 {
		t.Fatalf("acceptance failure ran model or lost mail: %+v %v calls=%d", pending, err, calls.Load())
	}
}
