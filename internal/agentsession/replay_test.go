package agentsession_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/agentsession"
)

func TestReplayRecordsProjectMetadataAndOnlyTopLevelHistory(t *testing.T) {
	dir := t.TempDir()
	store := agentsession.NewFileStore(dir)
	cfg := config()
	cfg.Prompt = "not needed for replay"
	now := time.Now().UTC()
	r := &agent.Record{Config: cfg, Status: agent.AgentStatus{ID: cfg.ID, RunID: "current", State: agent.AgentIdle}, Result: agent.AgentResult{Output: "last result"}, Runs: []agent.RunRecord{{ID: "old", ParentSessionID: "first-root", StartedAt: now}, {ID: "current", ParentSessionID: cfg.ParentSessionID, StartedAt: now.Add(time.Second)}}, Events: []agent.SessionEvent{{RunID: "old", MessageCount: 1}, {RunID: "current", MessageCount: 2}}, Messages: []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock("first")), sdk.NewAssistantMessage(sdk.NewTextBlock("last"))}, UpdatedAt: now}
	r.Runs[0].Result.Output = strings.Repeat("old output ", 1<<18)
	if err := store.Save(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "subagents", string(cfg.ID)+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]json.RawMessage
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	var meta map[string]json.RawMessage
	if err := json.Unmarshal(saved["subagent"], &meta); err != nil {
		t.Fatal(err)
	}
	// Valid JSON with deliberately invalid SDK/context field types: these fields
	// are irrelevant to replay and must not reach either domain decoder.
	meta["Messages"] = json.RawMessage(`{"legacy":"` + strings.Repeat("large transcript ", 1<<18) + `"}`)
	meta["compression"] = json.RawMessage(`{"sources":"` + strings.Repeat("archive ", 1<<18) + `"}`)
	saved["compression"] = meta["compression"]
	saved["subagent"], _ = json.Marshal(meta)
	write := func() {
		t.Helper()
		wire, err := json.Marshal(saved)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, wire, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	records, err := store.ListReplayRecords(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 {
		t.Fatalf("records=%d", len(records))
	}
	got := records[0]
	wantRuns := append([]agent.RunRecord(nil), r.Runs...)
	wantRuns[0].Result = agent.AgentResult{}
	if got.Config.ID != cfg.ID || got.Config.WorkDir != cfg.WorkDir || got.Config.ParentSessionID != cfg.ParentSessionID || got.Config.ParentID != cfg.ParentID || got.Config.Prompt != "" || !reflect.DeepEqual(got.Runs, wantRuns) || got.Status != r.Status || got.Result != (agent.AgentResult{}) || !got.UpdatedAt.Equal(now) {
		t.Fatalf("metadata mismatch: %+v", got)
	}
	if len(got.Messages) != 0 || got.Compression != nil || len(got.Events) != 0 {
		t.Fatal("discovery materialized history")
	}
	replay, err := store.LoadReplayRecord(t.Context(), cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantWire, _ := json.Marshal(r.Messages)
	gotWire, _ := json.Marshal(replay.Messages)
	if string(wantWire) != string(gotWire) || !reflect.DeepEqual(replay.Events, r.Events) || !reflect.DeepEqual(replay.Runs, r.Runs) || replay.Result != r.Result || replay.Compression != nil {
		t.Fatal("replay lost top-level history/events or decoded compression")
	}
	for _, tc := range []string{"missing", "null"} {
		t.Run(tc, func(t *testing.T) {
			if tc == "missing" {
				delete(saved, "messages")
			} else {
				saved["messages"] = json.RawMessage("null")
			}
			write()
			replay, err := store.LoadReplayRecord(t.Context(), cfg.ID)
			if err != nil || len(replay.Messages) != 0 {
				t.Fatalf("legacy history must not replace absent top-level messages: %+v %v", replay, err)
			}
		})
	}
}

func TestReplayRecordsValidateIgnoredJSONAndMetadata(t *testing.T) {
	for _, suffix := range []string{`,"ignored":{"bad":01}}`, `,"ignored":"bad\uNOPE"}`, `,"ignored":[true,]}`, ` } trailing`} {
		t.Run(suffix, func(t *testing.T) {
			dir := t.TempDir()
			os.MkdirAll(filepath.Join(dir, "subagents"), 0700)
			raw := `{"subagent":{"Config":{"ID":"child"},"Status":{"agent_id":"child"}}` + suffix
			if err := os.WriteFile(filepath.Join(dir, "subagents", "child.json"), []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			store := agentsession.NewFileStore(dir)
			if _, err := store.ListReplayRecords(t.Context()); err == nil {
				t.Fatal("ignored invalid JSON accepted")
			}
			if _, err := store.LoadReplayRecord(t.Context(), "child"); err == nil {
				t.Fatal("ignored invalid JSON accepted")
			}
		})
	}
	dir := t.TempDir()
	store := agentsession.NewFileStore(dir)
	r := &agent.Record{Config: agent.AgentConfig{ID: "child"}, Status: agent.AgentStatus{ID: "child"}}
	if err := store.Save(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "subagents", "child.json")
	raw := `{"subagent":{"Config":{"ID":"other"},"Status":{"agent_id":"child"}}}`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ListReplayRecords(t.Context()); err == nil {
		t.Fatal("mismatched id accepted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := store.ListReplayRecords(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled discovery: %v", err)
	}
	if _, err := store.LoadReplayRecord(ctx, "child"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled load: %v", err)
	}
}

func TestReplayRecordsDuplicateSubagentUsesLastObject(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "subagents"), 0700); err != nil {
		t.Fatal(err)
	}
	// session.Load stores subagent as RawMessage: a later object replaces,
	// rather than merges with, earlier metadata. Preserve that ownership rule.
	raw := `{"subagent":{"Config":{"ID":"child","ParentSessionID":"old-root","WorkDir":"/project"},"Status":{"agent_id":"child"}},"subagent":{"Config":{"ID":"child","WorkDir":"/project"},"Status":{"agent_id":"child"}}}`
	if err := os.WriteFile(filepath.Join(dir, "subagents", "child.json"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	store := agentsession.NewFileStore(dir)
	records, err := store.ListReplayRecords(t.Context())
	if err != nil || len(records) != 1 || records[0].Config.ParentSessionID != "" {
		t.Fatalf("duplicate metadata merged ownership: %+v %v", records, err)
	}
	r, err := store.LoadReplayRecord(t.Context(), "child")
	if err != nil || r.Config.ParentSessionID != "" {
		t.Fatalf("duplicate metadata merged ownership: %+v %v", r, err)
	}
}

func BenchmarkReplayRecordDiscovery(b *testing.B) {
	for _, size := range []int{1024, 16 << 20} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			dir := b.TempDir()
			os.MkdirAll(filepath.Join(dir, "subagents"), 0700)
			raw := `{"messages":[{"content":"` + strings.Repeat("x", size) + `"}],"compression":{"sources":"` + strings.Repeat("x", size) + `"},"subagent":{"Config":{"ID":"child","WorkDir":"/project"},"Status":{"agent_id":"child"},"Messages":"` + strings.Repeat("x", size) + `"}}`
			if err := os.WriteFile(filepath.Join(dir, "subagents", "child.json"), []byte(raw), 0600); err != nil {
				b.Fatal(err)
			}
			store := agentsession.NewFileStore(dir)
			b.ReportAllocs()
			b.SetBytes(int64(len(raw)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := store.ListReplayRecords(b.Context()); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
