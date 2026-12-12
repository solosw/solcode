package acp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/session"
)

func TestACPSessionListIsolatesSharedStore(t *testing.T) {
	project, other, dir := t.TempDir(), t.TempDir(), t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(project, alias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	store := session.NewFileStore(dir)
	for id, cwd := range map[string]string{"local": project, "foreign": other, "unknown": "", "relative": "relative"} {
		saved := session.NewSession(session.SessionID(id), cwd, "test")
		saved.Append(sdk.NewUserMessage(sdk.NewTextBlock("saved " + id)))
		if err := store.Save(t.Context(), saved); err != nil {
			t.Fatal(err)
		}
	}
	client := newACPHarnessWithConfig(t, func(cfg config.Config) config.Config { cfg.WorkDir, cfg.Session.Dir = project, dir; return cfg }, nil)
	mustCall(t, client, MethodInitialize, InitializeParams{ProtocolVersion: 1})
	mustCall(t, client, MethodSessionNew, SessionNewParams{Cwd: project})
	for _, params := range []map[string]string{{}, {"cwd": project}, {"cwd": alias}} {
		var result struct {
			Sessions []struct {
				ID string `json:"sessionId"`
			} `json:"sessions"`
		}
		raw := mustCall(t, client, MethodSessionList, params)
		if err := json.Unmarshal(raw, &result); err != nil || len(result.Sessions) != 1 || result.Sessions[0].ID != "local" {
			t.Fatalf("list(%v)=%s error=%v", params, raw, err)
		}
	}
}

func TestACPSessionListRejectsUnknownProject(t *testing.T) {
	dir := t.TempDir()
	store := session.NewFileStore(dir)
	saved := session.NewSession("private", t.TempDir(), "test")
	saved.Append(sdk.NewUserMessage(sdk.NewTextBlock("private history")))
	if err := store.Save(t.Context(), saved); err != nil {
		t.Fatal(err)
	}
	client := newACPHarnessWithConfig(t, func(cfg config.Config) config.Config {
		cfg.WorkDir, cfg.Session.Dir = "", dir
		return cfg
	}, nil)
	mustCall(t, client, MethodInitialize, InitializeParams{ProtocolVersion: 1})
	requireRPCError(t, client.conn.Call(t.Context(), MethodSessionList, map[string]string{}, nil), JSONRPCInvalidParams)
}

func TestACPLoadAndResumeRejectOtherProject(t *testing.T) {
	for _, version := range []int{1, 2} {
		name, method := "load", MethodSessionLoad
		if version == 2 {
			name, method = "resume", "session/resume"
		}
		t.Run(name, func(t *testing.T) {
			project, other, dir := t.TempDir(), t.TempDir(), t.TempDir()
			store := session.NewFileStore(dir)
			for id, cwd := range map[string]string{"foreign": other, "local": project, "unknown": ""} {
				saved := session.NewSession(session.SessionID(id), cwd, "test")
				saved.Append(sdk.NewUserMessage(sdk.NewTextBlock("history " + id)))
				if err := store.Save(t.Context(), saved); err != nil {
					t.Fatal(err)
				}
			}
			client := newACPHarnessWithConfig(t, func(cfg config.Config) config.Config { cfg.WorkDir, cfg.Session.Dir = project, dir; return cfg }, nil)
			if version == 1 {
				mustCall(t, client, MethodInitialize, InitializeParams{ProtocolVersion: 1})
			} else {
				initializeV2Test(t, client, false)
			}
			for _, id := range []string{"foreign", "unknown"} {
				err := client.conn.Call(t.Context(), method, map[string]string{"sessionId": id, "cwd": project}, nil)
				if err == nil {
					t.Fatalf("%s accepted %s project history", method, id)
				}
				if client.server.getSession(id) != nil {
					t.Fatalf("rejected session %q remains open", id)
				}
			}
			for _, update := range client.snapshot() {
				if update.Update.SessionUpdate == "user_message_chunk" || update.Update.SessionUpdate == "agent_message_chunk" {
					t.Fatal("transcript emitted before rejection")
				}
			}
			mustCall(t, client, method, map[string]string{"sessionId": "local", "cwd": project})
		})
	}
}

func TestACPSlashSessionsFiltersAndRejectsForeignSelection(t *testing.T) {
	project, other, dir := t.TempDir(), t.TempDir(), t.TempDir()
	client := newACPHarnessWithConfig(t, func(cfg config.Config) config.Config { cfg.WorkDir, cfg.Session.Dir = project, dir; return cfg }, nil)
	mustCall(t, client, MethodInitialize, InitializeParams{ProtocolVersion: 1})
	var created SessionNewResult
	if err := json.Unmarshal(mustCall(t, client, MethodSessionNew, SessionNewParams{Cwd: project}), &created); err != nil {
		t.Fatal(err)
	}
	store := session.NewFileStore(dir)
	foreign := session.NewSession("foreign", other, "model")
	foreign.Append(sdk.NewUserMessage(sdk.NewTextBlock("private foreign history")))
	if err := store.Save(t.Context(), foreign); err != nil {
		t.Fatal(err)
	}
	client.mu.Lock()
	client.permissionRequests = make(chan jsonrpcMessage, 1)
	requests := client.permissionRequests
	client.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		done <- client.conn.Call(t.Context(), MethodSessionPrompt, SessionPromptParams{SessionID: created.SessionID, Prompt: []ContentBlock{{Type: "text", Text: "/sessions"}}}, nil)
	}()
	request := <-requests
	var params RequestPermissionParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		t.Fatal(err)
	}
	if len(params.Options) != 1 || params.Options[0].OptionID != created.SessionID {
		t.Fatalf("picker mixed projects: %+v", params.Options)
	}
	if err := client.conn.Reply(request.ID, RequestPermissionResult{Outcome: PermissionOutcome{Outcome: "selected", OptionID: "foreign"}}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	sess := client.server.getSession(created.SessionID)
	if got := sess.persistID(); got != created.SessionID {
		t.Fatalf("foreign selection switched to %q", got)
	}
	message, err := client.server.switchDiskSession(t.Context(), sess, "foreign", filepath.Join(t.TempDir(), "settings.json"))
	if err != nil || !strings.Contains(message, "does not belong to this project") || sess.persistID() != created.SessionID {
		t.Fatalf("direct foreign switch: %q, %v", message, err)
	}
}

func TestACPConfigOnlySessionRejectsOtherProject(t *testing.T) {
	project, other, dir := t.TempDir(), t.TempDir(), t.TempDir()
	first := newACPHarnessWithConfig(t, func(cfg config.Config) config.Config {
		cfg.WorkDir, cfg.Session.Dir = project, dir
		return cfg
	}, nil)
	mustCall(t, first, MethodInitialize, InitializeParams{ProtocolVersion: 1})
	var created SessionNewResult
	if err := json.Unmarshal(mustCall(t, first, MethodSessionNew, SessionNewParams{Cwd: project}), &created); err != nil {
		t.Fatal(err)
	}
	first.server.Close()
	store := session.NewFileStore(dir)
	if err := store.Delete(t.Context(), session.SessionID(created.SessionID)); err != nil {
		t.Fatal(err)
	}
	second := newACPHarnessWithConfig(t, func(cfg config.Config) config.Config {
		cfg.WorkDir, cfg.Session.Dir = other, dir
		return cfg
	}, nil)
	mustCall(t, second, MethodInitialize, InitializeParams{ProtocolVersion: 1})
	if err := second.conn.Call(t.Context(), MethodSessionLoad, SessionLoadParams{SessionID: created.SessionID, Cwd: other}, nil); err == nil {
		t.Fatal("restored foreign config-only session")
	}
	if _, err := store.Load(t.Context(), session.SessionID(created.SessionID)); !session.IsNotFound(err) {
		t.Fatalf("foreign configuration was assigned to another project: %v", err)
	}
}

func TestACPSessionListInfersConnectionProject(t *testing.T) {
	for _, method := range []string{MethodSessionNew, MethodSessionLoad, "session/resume"} {
		t.Run(method, func(t *testing.T) {
			backend, project, dir := t.TempDir(), t.TempDir(), t.TempDir()
			store := session.NewFileStore(dir)
			for id, cwd := range map[string]string{"backend": backend, "connection": project} {
				saved := session.NewSession(session.SessionID(id), cwd, "test")
				saved.Append(sdk.NewUserMessage(sdk.NewTextBlock(id + " history")))
				if err := store.Save(t.Context(), saved); err != nil {
					t.Fatal(err)
				}
			}
			client := newACPHarnessWithConfig(t, func(cfg config.Config) config.Config {
				cfg.WorkDir, cfg.Session.Dir = backend, dir
				return cfg
			}, nil)
			if method == "session/resume" {
				initializeV2Test(t, client, false)
			} else {
				mustCall(t, client, MethodInitialize, InitializeParams{ProtocolVersion: 1})
			}
			// A known backend cwd is not evidence of a connection project.
			requireRPCError(t, client.conn.Call(t.Context(), MethodSessionList, map[string]string{}, nil), JSONRPCInvalidParams)
			params := map[string]string{"cwd": project}
			if method != MethodSessionNew {
				params["sessionId"] = "connection"
			}
			mustCall(t, client, method, params)
			check := func(params map[string]string, want string) {
				t.Helper()
				var result struct {
					Sessions []struct {
						ID string `json:"sessionId"`
					} `json:"sessions"`
				}
				raw := mustCall(t, client, MethodSessionList, params)
				if err := json.Unmarshal(raw, &result); err != nil || len(result.Sessions) != 1 || result.Sessions[0].ID != want {
					t.Fatalf("list(%v) = %s, %v; want %s", params, raw, err, want)
				}
			}
			check(map[string]string{}, "connection")
			// Multiple conversations in the same project remain unambiguous.
			mustCall(t, client, MethodSessionNew, SessionNewParams{Cwd: project})
			check(map[string]string{}, "connection")
			mustCall(t, client, MethodSessionNew, SessionNewParams{Cwd: backend})
			requireRPCError(t, client.conn.Call(t.Context(), MethodSessionList, map[string]string{}, nil), JSONRPCInvalidParams)
			check(map[string]string{"cwd": project}, "connection")
			check(map[string]string{"cwd": backend}, "backend")
		})
	}
}

func TestACPTranscriptConfigurationRequiresProjectOwnership(t *testing.T) {
	for _, ownership := range []string{"foreign", "legacy"} {
		t.Run(ownership, func(t *testing.T) {
			project, dir := t.TempDir(), t.TempDir()
			store := session.NewFileStore(dir)
			saved := session.NewSession("owned", project, "test")
			saved.Append(sdk.NewUserMessage(sdk.NewTextBlock("owned transcript")))
			if err := store.Save(t.Context(), saved); err != nil {
				t.Fatal(err)
			}
			client := newACPHarnessWithConfig(t, func(cfg config.Config) config.Config {
				cfg = configuredACPModels(t, cfg)
				cfg.WorkDir, cfg.Session.Dir = project, dir
				return cfg
			}, nil)
			path := (&acpSession{id: "owned", workDir: project, cfg: client.server.cfg}).configStatePath()
			values := map[string]any{"model": "gpt/shared", "mode": permission.ModeUltra, "effort": "max"}
			if ownership == "foreign" {
				values["workDir"] = t.TempDir()
			}
			if err := config.SaveLocalOverrides(path, values); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			mustCall(t, client, MethodInitialize, InitializeParams{ProtocolVersion: 1})
			err = client.conn.Call(t.Context(), MethodSessionLoad, SessionLoadParams{SessionID: "owned", Cwd: project}, nil)
			if ownership == "foreign" {
				if err == nil || client.server.getSession("owned") != nil {
					t.Fatalf("foreign config restored: %v", err)
				}
				for _, update := range client.snapshot() {
					if update.Update.SessionUpdate == "user_message_chunk" {
						t.Fatal("transcript replayed before config ownership rejection")
					}
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				loaded := client.server.getSession("owned")
				if loaded.cfg.Provider != client.server.cfg.Provider || loaded.application.Permissions.Mode() != permission.NormalizeMode(client.server.cfg.PermissionMode) {
					t.Fatal("legacy config changed model or permissions without project ownership")
				}
			}
			after, err := os.ReadFile(path)
			if err != nil || string(after) != string(before) {
				t.Fatalf("untrusted config was rewritten: %v", err)
			}
		})
	}
}
