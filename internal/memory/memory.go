// Package memory contains model extraction and transcript helpers for Gomemory.
// Storage, indexing and record lifecycle belong to the Gomemory library.
package memory

import (
	gomemory "github.com/solosw/gomemory"
	"regexp"
	"strings"
)

type MemoryJudgement struct {
	ShouldStore   bool          `json:"should_store"`
	Kind          gomemory.Kind `json:"kind"`
	Confidence    float64       `json:"confidence"`
	CanonicalText string        `json:"canonical_text"`
	Tags          []string      `json:"tags"`
	Reason        string        `json:"reason"`
	UserEvidence  string        `json:"user_evidence,omitempty"`
}

type ExtractionInput struct {
	UserPrompt          string
	SourceSessionID     string
	WorkDir             string
	PreviousSummary     string
	NewSummary          string
	Transcript          string
	OriginalTranscript  string
	CompactedTranscript string
	RetainedTranscript  string
	DiscardedTranscript string
	TriggerReason       string
	EstimatedTokens     int
}

var longSecretPattern = regexp.MustCompile(`[A-Za-z0-9_\-]{32,}`)

func LooksSensitive(text string) bool {
	lower := strings.ToLower(text)
	for _, marker := range []string{"api_key", "apikey", "secret", "password", "passwd", "token", "bearer ", "sk-", "ghp_", "github_pat_", "anthropic_api_key", "openai_api_key"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return longSecretPattern.MatchString(text)
}
