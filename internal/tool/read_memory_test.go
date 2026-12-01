package tool

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestReadMemoryByIDSchemaAndOutput(t *testing.T) {
	reader := &searchMemoryReader{result: MemoryReadResult{Entries: []MemoryEntry{{ID: "memory-42", Text: "full body, not only a summary", Tier: "semantic", Kind: "fact"}}, CrossSessionAllowed: true}}
	lookup := NewReadMemoryTool(reader)
	props := lookup.InputSchema()["properties"].(map[string]any)
	if _, ok := props["id"]; !ok {
		t.Fatal("missing id schema")
	}
	block, err := lookup.Invoke(t.Context(), &UseContext{SessionID: "s1", WorkDir: "/project"}, json.RawMessage(`{"id":" memory-42 "}`))
	if err != nil || block.IsError {
		t.Fatalf("result=%+v err=%v", block, err)
	}
	if reader.req.ID != "memory-42" || reader.req.SessionID != "s1" || reader.req.WorkDir != "/project" {
		t.Fatalf("request=%+v", reader.req)
	}
	if !strings.Contains(block.Text, "memory-42") || !strings.Contains(block.Text, "full body, not only a summary") {
		t.Fatalf("output=%q", block.Text)
	}
}

func TestSearchContextByIDOnlyReadsMemory(t *testing.T) {
	reader := &searchMemoryReader{result: MemoryReadResult{Entries: []MemoryEntry{{ID: "memory-42", Text: "exact body"}}}}
	lookup := NewSearchContextTool(reader)
	props := lookup.InputSchema()["properties"].(map[string]any)
	if _, ok := props["id"]; !ok {
		t.Fatal("missing id schema")
	}
	u := &UseContext{SessionID: "s1", WorkDir: "/project"}
	out := invokeSearch(t, lookup, u, `{"id":"memory-42"}`)
	if len(out) != 1 || out["memory"].Status != "ok" || reader.req.ID != "memory-42" {
		t.Fatalf("out=%+v req=%+v", out, reader.req)
	}
	if !strings.Contains(string(out["memory"].Data), "memory-42") {
		t.Fatalf("missing ID: %+v", out)
	}
	for _, input := range []string{`{"id":"memory-42","source":"context","query":"q"}`, `{"id":"memory-42","offset":1}`} {
		block, err := lookup.Invoke(t.Context(), u, json.RawMessage(input))
		if err != nil || !block.IsError {
			t.Fatalf("input=%s result=%+v err=%v", input, block, err)
		}
	}
}
