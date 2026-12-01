package memory

import (
	"strings"
	"testing"
)

func TestToolTraceFactsPreserveActionsWithoutRawCode(t *testing.T) {
	transcript := strings.Join([]string{
		`[tool use: Edit]`,
		`{"path":"internal/app/app.go","old_string":"old behavior","new_string":"new behavior"}`,
		`[tool use: Bash]`,
		`{"command":"go test ./internal/app ./internal/session"}`,
	}, "\n")
	facts := ToolTraceFacts(transcript)
	if len(facts) != 3 {
		t.Fatalf("facts = %#v", facts)
	}
	joined := strings.Join(facts, "\n")
	for _, want := range []string{"internal/app/app.go: edited", "targeted replacement", "go test ./internal/app ./internal/session", "Edit", "Bash"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in %s", want, joined)
		}
	}
	for _, unwanted := range []string{"old behavior", "new behavior"} {
		if strings.Contains(joined, unwanted) {
			t.Fatalf("raw replacement leaked: %s", joined)
		}
	}
}

func TestToolTraceFactsPrioritizePerFileModifications(t *testing.T) {
	transcript := strings.Join([]string{
		`[tool use: Write]`,
		`{"path":"internal/session/compactor.go","content":"new compactor implementation"}`,
		`[tool use: Patch]`,
		`{"path":"internal/memory/anthropic_extractor.go","patch_text":"+prompt requires per-file modification summaries"}`,
		`[tool use: Bash]`,
		`{"command":"gofmt -w internal/session/compactor.go internal/memory/anthropic_extractor.go"}`,
	}, "\n")
	facts := ToolTraceFacts(transcript)
	if len(facts) == 0 {
		t.Fatal("expected deterministic facts")
	}
	for _, want := range []string{"internal/session/compactor.go: wrote/overwrote file", "internal/memory/anthropic_extractor.go: applied patch", "formatted files via bash command"} {
		if !strings.Contains(facts[0], want) {
			t.Fatalf("missing %q in %s", want, facts[0])
		}
	}
	if got := ToolTraceFacts(" \n"); len(got) != 0 {
		t.Fatalf("blank transcript: %#v", got)
	}
}
