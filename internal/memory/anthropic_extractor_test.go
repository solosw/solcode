package memory

import (
	gomemory "github.com/solosw/gomemory"
	"strings"
	"testing"
)

func TestParseMemoryJudgements(t *testing.T) {
	got, err := parseMemoryJudgements(`<memory>[{"should_store":true,"kind":"preference","canonical_text":"Prefer Chinese responses.","confidence":0.9,"tags":["language"]}]</memory>`)
	if err != nil || len(got) != 1 {
		t.Fatalf("parsed = %#v, err = %v", got, err)
	}
	if got[0].Kind != gomemory.KindPreference || !got[0].ShouldStore || got[0].CanonicalText != "Prefer Chinese responses." {
		t.Fatalf("candidate = %#v", got[0])
	}
	if _, err := parseMemoryJudgements(`<memory>invalid</memory>`); err == nil {
		t.Fatal("invalid model response accepted")
	}
}

func TestExtractorPromptUsesGomemoryKinds(t *testing.T) {
	prompt := memoryExtractorPrompt()
	if !strings.Contains(prompt, "fact|preference|rule|habit|event") {
		t.Fatal("missing candidate kinds")
	}
	for _, old := range []string{"suggested_tier", "M1|", "M5", "scope (session|project|global)"} {
		if strings.Contains(prompt, old) {
			t.Fatalf("obsolete model contract %q", old)
		}
	}
}
