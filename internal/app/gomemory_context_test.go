package app

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	gomemory "github.com/solosw/gomemory"
	"github.com/solosw/solcode/internal/engine"
	"github.com/solosw/solcode/internal/session"
)

func memoryContextTestSession(a *App, budget, limit int) *session.Session {
	a.Config.MaxContextTokens = int64(budget * 10)
	a.Config.Memory.RetrievalContextPercent = 10
	a.Config.Memory.RetrievalMinTokens = budget
	a.Config.Memory.RetrievalMaxTokens = budget
	a.Config.Memory.RetrievalLimit = limit
	return &session.Session{Metadata: session.Metadata{ID: "current", WorkDir: a.Config.WorkDir}}
}

func storeMemoryContextTestItem(t *testing.T, a *App, workDir, sessionID, layer, text string) gomemory.Memory {
	t.Helper()
	kind := gomemory.KindFact
	if layer == workingLayer {
		kind = gomemory.KindRaw
	}
	if layer == proceduralLayer {
		kind = gomemory.KindProcedure
	}
	item, err := a.memory.remember(t.Context(), layer, a.memory.scope(workDir, sessionID, layer), kind, text, nil, []gomemory.SourceRef{{ID: sessionID, Role: "session"}})
	if err != nil {
		t.Fatal(err)
	}
	return item
}

func checkMemoryContextBounds(t *testing.T, items []engine.ContextItem, budget, limit int) {
	t.Helper()
	if len(items) > min(limit, 4) {
		t.Fatalf("%d entries exceed limit %d", len(items), limit)
	}
	cost := 0
	for _, item := range items {
		cost += len([]rune(item.Content)) + len([]rune(item.Source)) + len([]rune(item.Title)) + 10
		if len([]rune(item.Content)) > 80 || item.Source == "" {
			t.Fatalf("invalid candidate index: %+v", item)
		}
	}
	if cost > budget || engine.MemoryContextTokens(items) > min(512, budget) {
		t.Fatalf("context cost %d exceeds budget %d: %+v", cost, budget, items)
	}
}

func TestGomemoryContextFullWorkingSetDoesNotStarveOtherLayers(t *testing.T) {
	a := newMemoryWriterApp(t)
	current := memoryContextTestSession(a, 2000, 8)
	for i := 0; i < 8; i++ {
		storeMemoryContextTestItem(t, a, a.Config.WorkDir, "current", workingLayer, fmt.Sprintf("working %d", i))
	}
	for _, layer := range []string{semanticLayer, proceduralLayer, episodicLayer} {
		storeMemoryContextTestItem(t, a, a.Config.WorkDir, "current", layer, "release "+layer)
	}
	items, err := a.retrieveGomemoryContext(t.Context(), "release", current)
	if err != nil {
		t.Fatal(err)
	}
	checkMemoryContextBounds(t, items, 2000, 8)
	if len(items) != 4 {
		t.Fatalf("unused result slots: %+v", items)
	}
	seen := map[string]bool{}
	for _, item := range items {
		seen[item.Title] = true
	}
	for _, layer := range []string{workingLayer, semanticLayer, proceduralLayer, episodicLayer} {
		if !seen[layer] {
			t.Fatalf("%s was starved: %+v", layer, items)
		}
	}
}

func TestGomemoryContextInjectsSummaryNotFullWorkingText(t *testing.T) {
	a := newMemoryWriterApp(t)
	current := memoryContextTestSession(a, 800, 8)
	original := strings.Repeat("工作内容", 1000)
	working := storeMemoryContextTestItem(t, a, a.Config.WorkDir, "current", workingLayer, original)
	storeMemoryContextTestItem(t, a, a.Config.WorkDir, "current", semanticLayer, "release fact")
	storeMemoryContextTestItem(t, a, a.Config.WorkDir, "current", proceduralLayer, "release procedure")
	items, err := a.retrieveGomemoryContext(t.Context(), "release", current)
	if err != nil {
		t.Fatal(err)
	}
	checkMemoryContextBounds(t, items, 800, 8)
	seen := map[string]bool{}
	for _, item := range items {
		seen[item.Title] = true
		if item.Title == workingLayer && (strings.Contains(item.Content, "工作内容") || item.Source != working.Ref.ID || item.Content == "") {
			t.Fatalf("working injection not shortened: %+v", item)
		}
	}
	if !seen[workingLayer] || !seen[semanticLayer] || !seen[proceduralLayer] {
		t.Fatalf("missing layer after shortening: %+v", items)
	}
	persisted, err := a.memory.store.Get(t.Context(), working.Ref)
	if err != nil || persisted.Content != original {
		t.Fatalf("authoritative text changed: %q, %v", persisted.Content, err)
	}
}

func TestGomemoryContextReusesUnusedLayerBudgetsAndSlots(t *testing.T) {
	t.Run("large indivisible fact uses unused first shares", func(t *testing.T) {
		a := newMemoryWriterApp(t)
		current := memoryContextTestSession(a, 550, 8)
		storeMemoryContextTestItem(t, a, a.Config.WorkDir, "current", workingLayer, "w")
		fact := "release " + strings.Repeat("x", 140)
		record := storeMemoryContextTestItem(t, a, a.Config.WorkDir, "current", semanticLayer, fact)
		storeMemoryContextTestItem(t, a, a.Config.WorkDir, "current", proceduralLayer, "release")
		items, err := a.retrieveGomemoryContext(t.Context(), "release", current)
		if err != nil {
			t.Fatal(err)
		}
		checkMemoryContextBounds(t, items, 550, 8)
		found := false
		for _, item := range items {
			if item.Source == record.Ref.ID && !strings.Contains(item.Content, "release") {
				found = true
			}
		}
		if !found || len(items) != 3 {
			t.Fatalf("unused budget was not reused: %+v", items)
		}
	})
	t.Run("one populated layer can fill all slots", func(t *testing.T) {
		a := newMemoryWriterApp(t)
		current := memoryContextTestSession(a, 1000, 5)
		for i := 0; i < 8; i++ {
			storeMemoryContextTestItem(t, a, a.Config.WorkDir, "current", workingLayer, fmt.Sprintf("work %d", i))
		}
		items, err := a.retrieveGomemoryContext(t.Context(), "no-match", current)
		if err != nil {
			t.Fatal(err)
		}
		checkMemoryContextBounds(t, items, 1000, 5)
		if len(items) != 4 {
			t.Fatalf("unused slots were not reused: %+v", items)
		}
	})
}

func TestGomemoryContextSmallBudgetsAndLimits(t *testing.T) {
	for _, budget := range []int{1, 32, 33, 64, 100} {
		for _, limit := range []int{1, 2, 8} {
			t.Run(fmt.Sprintf("budget%d-limit%d", budget, limit), func(t *testing.T) {
				a := newMemoryWriterApp(t)
				current := memoryContextTestSession(a, budget, limit)
				for _, layer := range []string{workingLayer, semanticLayer, proceduralLayer, episodicLayer} {
					storeMemoryContextTestItem(t, a, a.Config.WorkDir, "current", layer, "release "+strings.Repeat("内容", 20))
				}
				items, err := a.retrieveGomemoryContext(t.Context(), "release", current)
				if err != nil {
					t.Fatal(err)
				}
				checkMemoryContextBounds(t, items, budget, limit)
				if budget <= 32 && len(items) != 0 {
					t.Fatalf("framing alone exceeds budget: %+v", items)
				}
			})
		}
	}
}

func TestProjectMemoryStableCompleteScopedSnapshot(t *testing.T) {
	a := newMemoryWriterApp(t)
	a.Config.Memory.RetrievalLimit = 1
	memoryContextTestSession(a, 1, 1)
	texts := []string{"Always use Go", "Use Chinese responses", "Keep project habits"}
	for _, text := range texts {
		storeMemoryContextTestItem(t, a, a.Config.WorkDir, "another-session", projectLayer, text)
	}
	storeMemoryContextTestItem(t, a, a.Config.WorkDir, "other", projectLayer, texts[0])
	storeMemoryContextTestItem(t, a, t.TempDir(), "current", projectLayer, "WRONG_PROJECT")
	storeMemoryContextTestItem(t, a, a.Config.WorkDir, "current", semanticLayer, "NOT_A_RULE")
	past := time.Now().Add(-time.Hour)
	_, err := a.memory.rememberWithExpiry(t.Context(), projectLayer, a.memory.scope(a.Config.WorkDir, "", projectLayer), gomemory.KindFact, "EXPIRED_RULE", nil, nil, &past)
	if err != nil {
		t.Fatal(err)
	}
	// Deduplication uses the first stable ID, not write order or session identity.
	all, err := a.memory.store.List(t.Context(), gomemory.Partition{Scope: a.memory.scope(a.Config.WorkDir, "", projectLayer), Layer: projectLayer})
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Ref.ID < all[j].Ref.ID })
	seen := map[string]bool{}
	var want []string
	for _, item := range all {
		if !item.VisibleAt(time.Now()) || seen[item.Content] {
			continue
		}
		seen[item.Content] = true
		want = append(want, "- "+item.Content)
	}
	for i := 0; i < 3; i++ {
		got, err := a.projectMemoryContext(t.Context(), a.Config.WorkDir)
		if err != nil {
			t.Fatal(err)
		}
		if got != strings.Join(want, "\n") {
			t.Fatalf("snapshot = %q, want %q", got, want)
		}
		for _, text := range texts {
			if strings.Count(got, text) != 1 {
				t.Fatalf("missing or duplicated rule: %q", got)
			}
		}
	}
	got, err := a.projectMemoryContext(t.Context(), t.TempDir())
	if err != nil || got != "" {
		t.Fatalf("other project snapshot = %q, %v", got, err)
	}
	a.Config.Memory.Enabled = false
	got, err = a.projectMemoryContext(t.Context(), a.Config.WorkDir)
	if err != nil || got != "" {
		t.Fatalf("disabled snapshot = %q, %v", got, err)
	}
	var missing *App
	got, err = missing.projectMemoryContext(t.Context(), "")
	if err != nil || got != "" {
		t.Fatalf("nil app snapshot = %q, %v", got, err)
	}
}

func TestGomemoryContextPrefersSummaryAndNeverIncludesProjectRules(t *testing.T) {
	a := newMemoryWriterApp(t)
	current := memoryContextTestSession(a, 2000, 8)
	body := "release " + strings.Repeat("private full transcript ", 200)
	summary, _ := json.Marshal("release summary only")
	item, err := a.memory.remember(t.Context(), semanticLayer, a.memory.scope(a.Config.WorkDir, "current", semanticLayer), gomemory.KindFact, body, map[string]json.RawMessage{"summary": summary}, []gomemory.SourceRef{{ID: "current", Role: "session"}})
	if err != nil {
		t.Fatal(err)
	}
	storeMemoryContextTestItem(t, a, a.Config.WorkDir, "current", projectLayer, "release PROJECT_RULE")
	items, err := a.retrieveGomemoryContext(t.Context(), "release", current)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Source != item.Ref.ID || items[0].Content != "release summary only" {
		t.Fatalf("candidate index = %+v", items)
	}
	checkMemoryContextBounds(t, items, 2000, 8)
	stored, err := a.memory.store.Get(t.Context(), item.Ref)
	if err != nil || stored.Content != strings.TrimSpace(body) {
		t.Fatalf("body changed: %v", err)
	}
}

func TestMemoryIndexNoBodyOrGraphFallback(t *testing.T) {
	for _, body := range []string{"short private fact", `{"prompt":"private request","response":"short answer"}`} {
		encoded, _ := json.Marshal(body)
		record := gomemory.Memory{Content: body, Kind: gomemory.KindRaw, Attributes: map[string]json.RawMessage{"summary": encoded, "graph_path": json.RawMessage(`"hidden graph path"`), "turn": json.RawMessage("23")}}
		if got := memoryIndexSummary(record); got != "Completed turn 23" {
			t.Fatalf("body exposed %q", got)
		}
		record.Attributes["summary"], _ = json.Marshal(strings.Repeat("索引", 100))
		got := memoryIndexSummary(record)
		if len([]rune(got)) != 80 || !strings.HasSuffix(got, "…") {
			t.Fatalf("summary not bounded: %s", got)
		}
	}
}

func TestGomemoryContextInvalidSummaryFallsBackToMetadata(t *testing.T) {
	a := newMemoryWriterApp(t)
	current := memoryContextTestSession(a, 2000, 8)
	body := "release " + strings.Repeat("正文\n", 200)
	item, err := a.memory.remember(t.Context(), semanticLayer, a.memory.scope(a.Config.WorkDir, "current", semanticLayer), gomemory.KindFact, body, map[string]json.RawMessage{"summary": json.RawMessage(`{"not":"a string"}`)}, []gomemory.SourceRef{{ID: "current", Role: "session"}})
	if err != nil {
		t.Fatal(err)
	}
	items, err := a.retrieveGomemoryContext(t.Context(), "release", current)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Source != item.Ref.ID || items[0].Content != string(item.Kind) {
		t.Fatalf("invalid bounded preview: %+v", items)
	}
}

func TestGomemoryContextPreservesAuthorizationAndWorkspaceScope(t *testing.T) {
	a := newMemoryWriterApp(t)
	current := memoryContextTestSession(a, 2000, 8)
	workspace := t.TempDir()
	allowed := map[string]bool{}
	current.Metadata.WorkDir = workspace
	for _, layer := range []string{workingLayer, semanticLayer, proceduralLayer, episodicLayer} {
		own := storeMemoryContextTestItem(t, a, workspace, "current", layer, "release own "+layer)
		allowed[own.Ref.ID] = false
		storeMemoryContextTestItem(t, a, a.Config.WorkDir, "current", layer, "release WRONG_WORKSPACE "+layer)
		foreign := storeMemoryContextTestItem(t, a, workspace, "other", layer, "release OTHER_SESSION "+layer)
		if layer != workingLayer {
			allowed[foreign.Ref.ID] = true
		}
	}
	for _, cross := range []bool{false, true} {
		current.Metadata.CrossSessionMemory = &cross
		items, err := a.retrieveGomemoryContext(t.Context(), "release", current)
		if err != nil {
			t.Fatal(err)
		}
		checkMemoryContextBounds(t, items, 2000, 8)
		for _, item := range items {
			foreign, ok := allowed[item.Source]
			if !ok || foreign && !cross || strings.Contains(item.Content, "release") {
				t.Fatalf("unauthorized candidate: %+v", item)
			}
		}
		if len(items) != 4 {
			t.Fatalf("missing authorized layers: %+v", items)
		}
		foreignMatches, err := a.retrieveGomemoryContext(t.Context(), "OTHER_SESSION", current)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, item := range foreignMatches {
			if allowed[item.Source] {
				found = true
			}
		}
		if found != cross {
			t.Fatalf("foreign search cross=%v results=%+v", cross, foreignMatches)
		}
	}
}
