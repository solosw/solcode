package app

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	gomemory "github.com/solosw/gomemory"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/tool"
)

func newMemoryWriterApp(t *testing.T) *App {
	t.Helper()
	cfg := config.Default()
	cfg.Memory.Enabled = true
	cfg.WorkDir = t.TempDir()
	runtime, err := openMemoryRuntimeAt(t.Context(), cfg.WorkDir, filepath.Join(t.TempDir(), "memory.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.close() })
	return &App{Config: cfg, memory: runtime}
}

func TestAppWriteMemoryStoresProjectFactAndDeduplicatesExactRepeat(t *testing.T) {
	application := newMemoryWriterApp(t)
	req := tool.MemoryWriteRequest{Text: "Solcode tests live under internal package directories.", Kind: "fact", Scope: "project", SessionID: "s1"}
	first, err := application.WriteMemory(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	second, err := application.WriteMemory(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !first.Stored || !second.Stored || first.ID != second.ID {
		t.Fatalf("writes = %#v / %#v, want same deduplicated record", first, second)
	}
	items, err := application.memory.store.List(t.Context(), gomemory.Partition{Scope: application.memory.scope(application.Config.WorkDir, "s1", semanticLayer), Layer: semanticLayer})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Content != req.Text {
		t.Fatalf("semantic records = %#v", items)
	}
}

func TestAppWriteMemoryRejectsSensitiveText(t *testing.T) {
	application := newMemoryWriterApp(t)
	result, err := application.WriteMemory(t.Context(), tool.MemoryWriteRequest{Text: "API key sk-ant-api03-secretvalue-do-not-store", SessionID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Stored || result.Reason == "" {
		t.Fatalf("result = %#v, want sensitive text rejected", result)
	}
}

func TestAppWorkingMemoryIsSessionScoped(t *testing.T) {
	application := newMemoryWriterApp(t)
	if _, err := application.memory.remember(t.Context(), workingLayer, application.memory.scope(application.Config.WorkDir, "s1", workingLayer), "raw", "only session one", nil, nil); err != nil {
		t.Fatal(err)
	}
	result, err := application.memory.recall(t.Context(), workingLayer, application.memory.scope(application.Config.WorkDir, "s2", workingLayer), "", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(result) != 0 {
		t.Fatalf("working memory leaked across sessions: %#v", result)
	}
}

func TestAppProcedureNeedsExplicitConfirmation(t *testing.T) {
	application := newMemoryWriterApp(t)
	if _, err := application.WriteMemory(t.Context(), tool.MemoryWriteRequest{Kind: "procedure", Text: "Use this release checklist", SessionID: "s1"}); err == nil {
		t.Fatal("model-authored procedure was saved")
	}
	result, err := application.saveProcedure(t.Context(), application.Config.WorkDir, "s1", "Use this release checklist")
	if err != nil {
		t.Fatal(err)
	}
	if !result.Stored || result.Kind != "procedure" {
		t.Fatalf("result = %#v", result)
	}
}

func TestMemorySourceIsolation(t *testing.T) {
	for _, tc := range []struct {
		name, role, id, session string
		foreign                 bool
	}{
		{"direct", "session", "s1", "s1", false},
		{"prefix collision", "session", "s1:other", "s1", true},
		{"turn", "completed_turn", "s1:2", "s1", false},
		{"colon session", "completed_turn", "s1:child:2", "s1:child", false},
		{"nested prefix", "completed_turn", "s1:child:2", "s1", true},
		{"malformed turn", "completed_turn", "s1:garbage", "s1", true},
		{"compaction own", "compaction", "s1", "s1", false},
		{"compaction foreign", "compaction", "s2", "s1", true},
		{"unknown", "unknown", "s1", "s1", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := gomemory.Memory{Sources: []gomemory.SourceRef{{ID: tc.id, Role: tc.role}}}
			if got := itemHasForeignSource(record, tc.session); got != tc.foreign {
				t.Fatalf("foreign=%v, want %v", got, tc.foreign)
			}
		})
	}
	if !itemHasForeignSource(gomemory.Memory{}, "s1") {
		t.Fatal("unknown provenance was treated as own")
	}
}

func TestAppMemoryValidationAndTags(t *testing.T) {
	application := newMemoryWriterApp(t)
	for _, kind := range []string{"constraint", "task", "workflow", "procedure", "unknown"} {
		if _, err := application.WriteMemory(t.Context(), tool.MemoryWriteRequest{Kind: kind, Text: "A fact", SessionID: "s1"}); err == nil {
			t.Fatalf("accepted kind %q", kind)
		}
	}
	if _, err := application.WriteMemory(t.Context(), tool.MemoryWriteRequest{Scope: "global", Text: "A fact", SessionID: "s1"}); err == nil {
		t.Fatal("accepted global write")
	}
	if _, err := application.ReadMemory(t.Context(), tool.MemoryReadRequest{Scope: "global", SessionID: "s1"}); err == nil {
		t.Fatal("accepted global read")
	}
	_, err := application.WriteMemory(t.Context(), tool.MemoryWriteRequest{Text: "仓库构建使用 Go", Kind: "fact", Tags: []string{"build"}, SessionID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	result, err := application.ReadMemory(t.Context(), tool.MemoryReadRequest{Query: "仓库构建", SessionID: "s1"})
	if err != nil || len(result.Entries) != 1 {
		t.Fatalf("read=%+v error=%v", result, err)
	}
	if result.Entries[0].OtherSession || len(result.Entries[0].Tags) != 1 || result.Entries[0].Tags[0] != "build" {
		t.Fatalf("entry=%+v", result.Entries[0])
	}
	records, err := application.memory.store.List(t.Context(), gomemory.Partition{Scope: application.memory.scope(application.Config.WorkDir, "s1", semanticLayer), Layer: semanticLayer})
	if err != nil || len(records) != 1 {
		t.Fatalf("records=%+v error=%v", records, err)
	}
	var tags []string
	if err := json.Unmarshal(records[0].Attributes["tags"], &tags); err != nil || len(tags) != 1 {
		t.Fatalf("top level tags=%v error=%v", tags, err)
	}
}

func TestAppReadMemoryCapsLimit(t *testing.T) {
	application := newMemoryWriterApp(t)
	for i := 0; i < 30; i++ {
		if _, err := application.WriteMemory(t.Context(), tool.MemoryWriteRequest{Text: fmt.Sprintf("limit fact %d", i), SessionID: "s1"}); err != nil {
			t.Fatal(err)
		}
	}
	result, err := application.ReadMemory(t.Context(), tool.MemoryReadRequest{SessionID: "s1", Limit: 1000})
	if err != nil || len(result.Entries) != 25 {
		t.Fatalf("entries=%d error=%v", len(result.Entries), err)
	}
}

func TestMemoryCommandSavesChineseProcedure(t *testing.T) {
	application := newMemoryWriterApp(t)
	for _, args := range []string{"", "save-procedure", "save-procedure  ", "unknown test"} {
		got, err := application.HandleMemoryCommand(t.Context(), "s1", application.Config.WorkDir, args)
		if err != nil || !strings.Contains(got, "Usage:") {
			t.Fatalf("args=%q result=%q error=%v", args, got, err)
		}
	}
	got, err := application.HandleMemoryCommand(t.Context(), "s1", application.Config.WorkDir, "save-procedure 发布前先运行完整测试，再检查版本号。")
	if err != nil || !strings.Contains(got, "Procedure saved") {
		t.Fatalf("command=%q error=%v", got, err)
	}
	result, err := application.ReadMemory(t.Context(), tool.MemoryReadRequest{SessionID: "s1", Query: "发布前"})
	if err != nil || len(result.Entries) != 1 || result.Entries[0].Kind != "procedure" {
		t.Fatalf("procedure read=%+v error=%v", result, err)
	}
	got, err = application.HandleMemoryCommand(t.Context(), "s1", application.Config.WorkDir, "save-procedure API key sk-ant-api03-secretvalue-do-not-store")
	if err != nil || !strings.Contains(got, "not stored") {
		t.Fatalf("sensitive procedure=%q error=%v", got, err)
	}
}

func TestAppReadMemoryHidesOtherSessionEntriesByDefault(t *testing.T) {
	application := newMemoryWriterApp(t)
	for _, sessionID := range []string{"s1", "s2"} {
		if _, err := application.WriteMemory(t.Context(), tool.MemoryWriteRequest{Text: "shared project convention from " + sessionID, Kind: "fact", SessionID: sessionID}); err != nil {
			t.Fatal(err)
		}
	}
	result, err := application.ReadMemory(t.Context(), tool.MemoryReadRequest{Query: "shared project convention", Limit: 5, SessionID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Entries) != 1 || result.Entries[0].Text != "shared project convention from s1" {
		t.Fatalf("entries = %#v", result.Entries)
	}
}
