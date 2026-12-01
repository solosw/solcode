package unit_tests

import (
	"encoding/json"
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/engine"
	"github.com/solosw/solcode/internal/tool"
)

// The default system prompt must tell the model that the memory tools exist and
// when to reach for them; otherwise the tools are registered but never used.
func TestDefaultSystemPromptDocumentsMemoryTools(t *testing.T) {
	builder := engine.ContextBuilder{}
	req := builder.Build(engine.BuildRequest{
		Messages: []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock("hello"))},
	})
	for _, want := range []string{
		"# Memory",
		"WriteMemory",
		"search_context",
		"two distinct paths",
		"Project memory:",
		"Retrieval memory:",
		"memory ID and a short summary",
		`search_context(source="memory", id="<ID>")`,
		"kind=rule, habit or preference",
		"kind=fact or event remains retrieval-only",
		"explicitly confirms",
		"Never treat prior memory files as migrated or compatible",
		"cross-session access",
		"local organizer",
	} {
		if !strings.Contains(req.System, want) {
			t.Fatalf("expected system prompt to document memory tools with %q, got %q", want, req.System)
		}
	}
}

func TestMemoryToolsDescribeTwoPaths(t *testing.T) {
	desc := tool.NewWriteMemoryTool(nil).Description()
	for _, want := range []string{"durable semantic", "scope=project", "kind=rule, habit, or preference", "always-on project instructions", "Kind=fact or event remains searchable", "explicit user confirmation"} {
		if !strings.Contains(desc, want) {
			t.Fatalf("WriteMemory description omits %q: %s", want, desc)
		}
	}
	data, err := json.Marshal(tool.NewSearchContextTool(nil).InputSchema())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "session_memory") {
		t.Fatalf("legacy source is still advertised: %s", data)
	}
	if !strings.Contains(string(data), `"id"`) {
		t.Fatalf("memory ID lookup is missing: %s", data)
	}
}

func TestWriteMemoryDescriptionCoversWhenAndWhatToSave(t *testing.T) {
	desc := tool.NewWriteMemoryTool(nil).Description()
	for _, want := range []string{
		"durable",
		"semantic",
		"secrets",
		"search_context",
	} {
		if !strings.Contains(desc, want) {
			t.Fatalf("WriteMemory description missing %q: %s", want, desc)
		}
	}
}

func TestSearchContextDescriptionCoversWhenToLookUp(t *testing.T) {
	desc := tool.NewSearchContextTool(nil).Description()
	for _, want := range []string{
		"WriteMemory",    // pairing
		"cross-session",  // visibility rule
		"other-session",  // result labeling
		"trust the code", // conflict resolution
	} {
		if !strings.Contains(strings.ToLower(desc), strings.ToLower(want)) {
			t.Fatalf("search_context description missing %q: %s", want, desc)
		}
	}
}
