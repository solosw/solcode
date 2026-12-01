package memory

import (
	"strings"
	"testing"
)

func TestSanitizeStoredMemoryTextDropsToolUsageNoise(t *testing.T) {
	if got := sanitizeStoredMemoryText("Compacted session tools used: Edit, Bash.", []string{"tool-usage"}); got != "" {
		t.Fatalf("tool usage survived: %q", got)
	}
}

func TestSanitizeStoredMemoryTextCompactsVerboseModificationDetails(t *testing.T) {
	text := "Compacted session file modifications: internal/app/app.go: edited (replaced old behavior -> new behavior); internal/engine/engine.go: edited (replaced foo -> bar)."
	got := sanitizeStoredMemoryText(text, []string{"code-change"})
	for _, want := range []string{"internal/app/app.go: edited (targeted replacement)", "internal/engine/engine.go: edited (targeted replacement)"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %q", want, got)
		}
	}
	for _, unwanted := range []string{"old behavior", "new behavior", "foo", "bar"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("raw replacement %q in %q", unwanted, got)
		}
	}
}

func TestLooksSensitive(t *testing.T) {
	for _, text := range []string{"api_key=abc", "bearer abcdef", "ghp_123456789", "abcdefghijklmnopqrstuvwxyz0123456789"} {
		if !LooksSensitive(text) {
			t.Fatalf("sensitive candidate accepted: %q", text)
		}
	}
	if LooksSensitive("Run go test ./internal/app before committing.") {
		t.Fatal("ordinary verified command rejected")
	}
}
