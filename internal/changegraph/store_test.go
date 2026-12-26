package changegraph

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestOpenMigratesLegacyEventSymbolSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "knowledge.db")
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open legacy database: %v", err)
	}
	_, err = legacy.Exec(`
CREATE TABLE graph_files (id INTEGER PRIMARY KEY, path TEXT NOT NULL UNIQUE, language TEXT, updated_at INTEGER NOT NULL);
CREATE TABLE graph_symbols (id INTEGER PRIMARY KEY, file_id INTEGER NOT NULL, symbol_key TEXT NOT NULL UNIQUE, kind TEXT NOT NULL, name TEXT NOT NULL, full_name TEXT, start_line INTEGER, end_line INTEGER, active INTEGER NOT NULL DEFAULT 1, first_seen_at INTEGER NOT NULL, last_seen_at INTEGER NOT NULL);
CREATE TABLE change_events (id INTEGER PRIMARY KEY, session_id TEXT, tool_name TEXT NOT NULL, file_id INTEGER NOT NULL, description TEXT NOT NULL, changed_lines TEXT, occurred_at INTEGER NOT NULL);
CREATE TABLE change_event_symbols (event_id INTEGER NOT NULL, symbol_id INTEGER NOT NULL, PRIMARY KEY(event_id, symbol_id));
INSERT INTO graph_files(id, path, updated_at) VALUES(1, 'legacy.go', 1);
INSERT INTO graph_symbols(id, file_id, symbol_key, kind, name, start_line, end_line, first_seen_at, last_seen_at) VALUES(1, 1, 'legacy.go:function:legacy', 'function', 'legacy', 2, 4, 1, 1);
INSERT INTO change_events(id, session_id, tool_name, file_id, description, occurred_at) VALUES(1, 'main', 'Edit', 1, 'legacy change', 1);
INSERT INTO change_event_symbols(event_id, symbol_id) VALUES(1, 1);
`)
	if err != nil {
		_ = legacy.Close()
		t.Fatalf("create legacy schema: %v", err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatalf("close legacy database: %v", err)
	}

	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open() = %v", err)
	}
	defer func() { _ = store.Close() }()
	var changeKindColumn int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('change_event_symbols') WHERE name='change_kind'`).Scan(&changeKindColumn); err != nil {
		t.Fatalf("inspect migrated schema: %v", err)
	}
	if changeKindColumn != 1 {
		t.Fatalf("change_kind columns = %d, want 1", changeKindColumn)
	}
	events, err := store.Recent(context.Background(), "main", 1)
	if err != nil {
		t.Fatalf("read migrated event: %v", err)
	}
	if len(events) != 1 || len(events[0].Symbols) != 1 || events[0].Symbols[0].ChangeKind != SymbolModified {
		t.Fatalf("migrated events = %#v", events)
	}
	if err := store.RecordFileChange(t.Context(), FileChange{
		SessionID: "main", ToolName: "Edit", Path: "legacy.go", Description: "new edit",
		Before: "func legacy() {}", After: "func renamed() {}",
	}); err != nil {
		t.Fatal(err)
	}
	events, err = store.Recent(t.Context(), "main", 2)
	if err != nil || len(events) != 2 || len(events[0].Symbols) != 0 || len(events[1].Symbols) != 1 {
		t.Fatalf("mixed history = %#v, %v", events, err)
	}
	text, err := store.BuildContext(t.Context(), "main", 4000)
	if err != nil || !strings.Contains(text, "modified function legacy") || !strings.Contains(text, "new edit") {
		t.Fatalf("mixed context = %q, %v", text, err)
	}
}

func TestStoreRecordsTimestampedChanges(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "knowledge.db"))
	if err != nil {
		t.Fatalf("Open() = %v", err)
	}
	defer func() { _ = store.Close() }()
	occurredAt := time.Date(2026, 3, 20, 12, 0, 0, 0, time.UTC)
	if err := store.Record(context.Background(), Change{
		SessionID: "main", ToolName: "Edit", Path: "internal/app/app.go",
		Description: "record changes", OccurredAt: occurredAt,
	}); err != nil {
		t.Fatalf("Record() = %v", err)
	}
	events, err := store.Recent(context.Background(), "main", 10)
	if err != nil {
		t.Fatalf("Recent() = %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("events = %#v", events)
	}
	if events[0].Path != "internal/app/app.go" || events[0].Description != "record changes" {
		t.Fatalf("event = %#v", events[0])
	}
	if !events[0].OccurredAt.Equal(occurredAt) {
		t.Fatalf("OccurredAt = %s, want %s", events[0].OccurredAt, occurredAt)
	}
	if events[0].ToolName != "Edit" {
		t.Fatalf("ToolName = %q, want Edit", events[0].ToolName)
	}
}

func TestStorePrunesOldestEventsAtConfiguredLimit(t *testing.T) {
	store, err := OpenWithOptions(filepath.Join(t.TempDir(), "knowledge.db"), Options{MaxEvents: 2})
	if err != nil {
		t.Fatalf("OpenWithOptions() = %v", err)
	}
	defer func() { _ = store.Close() }()

	for i, description := range []string{"first", "second", "third"} {
		if err := store.Record(context.Background(), Change{
			SessionID: "main", ToolName: "Write", Path: "file.go", Description: description,
			OccurredAt: time.Date(2026, 3, 20, 12, 0, i, 0, time.UTC),
		}); err != nil {
			t.Fatalf("Record(%q) = %v", description, err)
		}
	}
	events, err := store.Recent(context.Background(), "main", 10)
	if err != nil {
		t.Fatalf("Recent() = %v", err)
	}
	if len(events) != 2 || events[0].Description != "third" || events[1].Description != "second" {
		t.Fatalf("events = %#v", events)
	}
}

func TestBuildContextIncludesRecentProjectChangesFromOtherSessions(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "knowledge.db"))
	if err != nil {
		t.Fatalf("Open() = %v", err)
	}
	defer func() { _ = store.Close() }()
	for _, change := range []Change{
		{SessionID: "main", ToolName: "Edit", Path: "main.go", Description: "update main", OccurredAt: time.Date(2026, 3, 20, 12, 0, 0, 0, time.UTC)},
		{SessionID: "review", ToolName: "Edit", Path: "review.go", Description: "update review", OccurredAt: time.Date(2026, 3, 20, 12, 1, 0, 0, time.UTC)},
	} {
		if err := store.Record(context.Background(), change); err != nil {
			t.Fatalf("Record(%q) = %v", change.Description, err)
		}
	}
	contextText, err := store.BuildContext(context.Background(), "main", 4_000)
	if err != nil {
		t.Fatalf("BuildContext() = %v", err)
	}
	for _, want := range []string{"main.go", "update main", "review.go", "update review"} {
		if !strings.Contains(contextText, want) {
			t.Fatalf("BuildContext() = %q, missing %q", contextText, want)
		}
	}
}

func TestBuildRelevantContextPrioritizesPromptMatchedCrossSessionChange(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "knowledge.db"))
	if err != nil {
		t.Fatalf("Open() = %v", err)
	}
	defer func() { _ = store.Close() }()
	for _, change := range []Change{
		{
			SessionID: "main", ToolName: "Edit", Path: "ui.go", Description: "adjust color", OccurredAt: time.Date(2026, 3, 20, 12, 2, 0, 0, time.UTC),
		},
		{
			SessionID: "review", ToolName: "Edit", Path: "auth.go", Description: "fix token validation", OccurredAt: time.Date(2026, 3, 20, 12, 1, 0, 0, time.UTC),
		},
	} {
		if err := store.Record(context.Background(), change); err != nil {
			t.Fatalf("Record(%q) = %v", change.Description, err)
		}
	}
	contextText, err := store.BuildRelevantContext(context.Background(), "main", "please update token validation", 4_000, true)
	if err != nil {
		t.Fatalf("BuildRelevantContext() = %v", err)
	}
	targeted := strings.Index(contextText, "auth.go")
	generic := strings.Index(contextText, "ui.go")
	if targeted < 0 || generic < 0 || targeted > generic {
		t.Fatalf("matched cross-session event should rank first: %q", contextText)
	}
	if !strings.Contains(contextText, "session review") {
		t.Fatalf("expected cross-session label: %q", contextText)
	}

	// Opting out of cross-session memory must not surface other sessions' work.
	isolated, err := store.BuildRelevantContext(context.Background(), "main", "please update token validation", 4_000, false)
	if err != nil {
		t.Fatalf("BuildRelevantContext(allowCrossSession=false) = %v", err)
	}
	if strings.Contains(isolated, "auth.go") || strings.Contains(isolated, "session review") {
		t.Fatalf("did not expect cross-session events when allowCrossSession=false: %q", isolated)
	}
	if !strings.Contains(isolated, "ui.go") {
		t.Fatalf("expected current-session event when allowCrossSession=false: %q", isolated)
	}
}

func TestBuildContextHonorsCharacterBudget(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "knowledge.db"))
	if err != nil {
		t.Fatalf("Open() = %v", err)
	}
	defer func() { _ = store.Close() }()
	if err := store.Record(context.Background(), Change{
		SessionID: "main", ToolName: "Write", Path: "长文件名.go", Description: "更新描述用于预算测试",
	}); err != nil {
		t.Fatalf("Record() = %v", err)
	}
	const budget = 32
	contextText, err := store.BuildContext(context.Background(), "main", budget)
	if err != nil {
		t.Fatalf("BuildContext() = %v", err)
	}
	if got := len([]rune(contextText)); got > budget {
		t.Fatalf("context length = %d, want <= %d: %q", got, budget, contextText)
	}
}

func TestRecordFileChangeBuildsFileContext(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "knowledge.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	padding := strings.Repeat("// unchanged\n", 12000)
	for _, tc := range []struct {
		path, language, before, after, lines string
	}{
		{"demo.go", "go", padding + "func old() {}\n", padding + "func added() {}\n", "12001"},
		{"ui.TSX", "typescript", "", "one\ntwo", "1-2"},
		{"notes.md", "markdown", "a\n旧内容\n3\n4\n", "a\n4\n", "2-3"},
		{"example.py", "python", "a\nb\nc", "新\nb\n改", "1,3"},
		{"unknown.xyz", "", "old", "new", "1"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			if err := store.RecordFileChange(t.Context(), FileChange{
				SessionID: tc.path, ToolName: "Edit", Path: tc.path, Description: "update example",
				Before: tc.before, After: tc.after,
			}); err != nil {
				t.Fatal(err)
			}
			events, err := store.Recent(t.Context(), tc.path, 1)
			if err != nil || len(events) != 1 || events[0].Language != tc.language || events[0].ChangedLines != tc.lines || len(events[0].Symbols) != 0 {
				t.Fatalf("event = %#v, %v", events, err)
			}
			text, err := store.BuildRelevantContext(t.Context(), tc.path, "", 4000, false)
			if err != nil || strings.Contains(text, "symbols:") {
				t.Fatalf("file context = %q, %v", text, err)
			}
			for _, want := range []string{tc.path, "update example", "Edit", "lines " + tc.lines} {
				if !strings.Contains(text, want) {
					t.Fatalf("context = %q, missing %q", text, want)
				}
			}
		})
	}
}

func TestRecordFileChangeRequiresShortDescription(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "knowledge.db"))
	if err != nil {
		t.Fatalf("Open() = %v", err)
	}
	defer func() { _ = store.Close() }()
	if err := store.RecordFileChange(context.Background(), FileChange{Path: "a.go", Description: strings.Repeat("汉", MaxDescriptionRunes+1), Before: "a", After: "b"}); err == nil {
		t.Fatal("expected description exceeding 30 Chinese characters to fail")
	}
}
