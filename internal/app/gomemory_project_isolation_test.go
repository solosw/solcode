package app

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/solosw/solcode/internal/session"
	"github.com/solosw/solcode/internal/tool"
)

func TestMemoryConsentCannotCrossProjects(t *testing.T) {
	a := newMemoryWriterApp(t)
	a.Sessions = session.NewManager(session.NewFileStore(t.TempDir()), "main")
	projectA, projectB := a.Config.WorkDir, t.TempDir()
	current, err := a.Sessions.LoadOrCreate(t.Context(), "shared-id", projectA, a.Config.Model)
	if err != nil {
		t.Fatal(err)
	}
	allowed := true
	current.Metadata.CrossSessionMemory = &allowed
	if err := a.Sessions.Save(t.Context(), current); err != nil {
		t.Fatal(err)
	}
	for _, project := range []string{projectA, projectB} {
		if _, err := a.WriteMemory(t.Context(), tool.MemoryWriteRequest{Text: "CONSENT_NEEDS_PROJECT_MATCH", Kind: "fact", SessionID: "other-session", WorkDir: project}); err != nil {
			t.Fatal(err)
		}
	}
	same, err := a.ReadMemory(t.Context(), tool.MemoryReadRequest{Query: "CONSENT_NEEDS_PROJECT_MATCH", SessionID: "shared-id", WorkDir: projectA})
	if err != nil || !same.CrossSessionAllowed || len(same.Entries) != 1 {
		t.Fatalf("same project consent = %+v, %v", same, err)
	}
	foreign, err := a.ReadMemory(t.Context(), tool.MemoryReadRequest{Query: "CONSENT_NEEDS_PROJECT_MATCH", SessionID: "shared-id", WorkDir: projectB})
	if err != nil {
		t.Fatal(err)
	}
	if foreign.CrossSessionAllowed || len(foreign.Entries) != 0 {
		t.Fatalf("another project inherited consent: %+v", foreign)
	}
}

func TestUnifiedMemorySearchIsolatesProjectsInSharedBackend(t *testing.T) {
	a := newMemoryWriterApp(t)
	a.Sessions = session.NewManager(session.NewFileStore(t.TempDir()), "main")
	projects := []string{a.Config.WorkDir, t.TempDir()}
	markers := []string{"PROJECT_ALPHA_ISOLATION", "PROJECT_BETA_ISOLATION"}
	sessions := []*session.Session{}
	facts := make([]tool.MemoryWriteResult, 2)
	for i, project := range projects {
		id := markers[i] + "_session"
		current, err := a.Sessions.LoadOrCreate(t.Context(), session.SessionID(id), project, a.Config.Model)
		if err != nil {
			t.Fatal(err)
		}
		allowed := true
		current.Metadata.CrossSessionMemory = &allowed
		if err := a.Sessions.Save(t.Context(), current); err != nil {
			t.Fatal(err)
		}
		sessions = append(sessions, current)
		// Both projects use this same App and SQLite runtime, opened for project A.
		for _, entry := range []struct{ kind, scope, suffix string }{{"fact", "project", "fact"}, {"rule", "project", "rule"}, {"fact", "session", "working"}} {
			result, err := a.WriteMemory(t.Context(), tool.MemoryWriteRequest{Text: markers[i] + " " + entry.suffix, Kind: entry.kind, Scope: entry.scope, SessionID: id, WorkDir: project})
			if err != nil {
				t.Fatal(err)
			}
			if entry.suffix == "fact" {
				facts[i] = result
			}
		}
	}
	search := tool.NewSearchContextTool(a)
	for i, project := range projects {
		other := 1 - i
		u := &tool.UseContext{SessionID: string(sessions[i].Metadata.ID), WorkDir: project}
		for _, input := range []string{`{"source":"memory","query":"ISOLATION"}`, `{"source":"memory"}`} {
			result, err := search.Invoke(t.Context(), u, json.RawMessage(input))
			if err != nil || result.IsError {
				t.Fatalf("search: %+v, %v", result, err)
			}
			if !strings.Contains(result.Text, markers[i]) || strings.Contains(result.Text, markers[other]) {
				t.Fatalf("project search isolation: %s", result.Text)
			}
		}
		for _, own := range []bool{true, false} {
			index := other
			if own {
				index = i
			}
			input, _ := json.Marshal(map[string]string{"source": "memory", "id": facts[index].ID})
			result, err := search.Invoke(t.Context(), u, input)
			if err != nil || result.IsError {
				t.Fatalf("ID search: %+v, %v", result, err)
			}
			if strings.Contains(result.Text, markers[other]) || strings.Contains(result.Text, markers[i]) != own {
				t.Fatalf("project ID isolation: %s", result.Text)
			}
		}
		hints, err := a.retrieveGomemoryContext(t.Context(), "ISOLATION", sessions[i])
		if err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(hints)
		if !strings.Contains(string(encoded), facts[i].ID) || strings.Contains(string(encoded), facts[other].ID) || strings.Contains(string(encoded), markers[other]) || strings.Contains(string(encoded), markers[i]) {
			t.Fatalf("project hints isolation: %s", encoded)
		}
		rules, err := a.projectMemoryContext(t.Context(), project)
		if err != nil || !strings.Contains(rules, markers[i]) || strings.Contains(rules, markers[other]) {
			t.Fatalf("project rules isolation: %s, %v", rules, err)
		}
	}
}
