package contextcompression

import (
	"encoding/json"
	"testing"
)

func TestNudgePressureAndSuppression(t *testing.T) {
	useful := Overview{TotalCompressibleRanges: 1, EstimatedSavings: 30_000}
	for _, tc := range []struct {
		name     string
		tokens   int
		overview Overview
		want     string
	}{
		{"below threshold", 84_999, useful, ""},
		{"at threshold", 85_000, useful, "pressure"},
		{"before emergency low benefit", 94_999, Overview{TotalCompressibleRanges: 1, EstimatedSavings: 1}, ""},
		{"emergency low benefit", 95_000, Overview{TotalCompressibleRanges: 1, EstimatedSavings: 1}, "emergency"},
		{"no eligible history", 99_000, Overview{}, ""},
		{"no possible savings", 99_000, Overview{TotalCompressibleRanges: 1}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var n NudgeState
			if got := n.Decide(NudgeConfig{}, tc.tokens, 100_000, tc.overview); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
	var n NudgeState
	n.Decide(NudgeConfig{}, 10_000, 100_000, useful)
	for range 20 {
		if got := n.Decide(NudgeConfig{}, 84_999, 100_000, useful); got != "" {
			t.Fatal("growth triggered below 85%", got)
		}
	}
	if got := n.Decide(NudgeConfig{}, 85_000, 100_000, useful); got != "pressure" {
		t.Fatal(got)
	}
	// Growth alone cannot bypass the frequency gate.
	if got := n.Decide(NudgeConfig{}, 94_999, 100_000, useful); got != "" {
		t.Fatal(got)
	}
	for range 4 {
		if got := n.Decide(NudgeConfig{}, 85_000, 100_000, useful); got != "" {
			t.Fatal("unchanged context reminded", got)
		}
	}
	if got := n.Decide(NudgeConfig{}, 94_999, 100_000, useful); got != "" {
		t.Fatal("insufficient growth", got)
	}
	// Emergency escalation bypasses a recent pressure reminder.
	if got := n.Decide(NudgeConfig{}, 95_000, 100_000, useful); got != "emergency" {
		t.Fatal(got)
	}
	if got := n.Decide(NudgeConfig{}, 95_000, 100_000, useful); got != "" {
		t.Fatal("repeated emergency", got)
	}
}

func TestNudgeGrowthPersistenceAndCompression(t *testing.T) {
	useful := Overview{TotalCompressibleRanges: 1, EstimatedSavings: 60_000}
	cfg := NudgeConfig{MinPressure: .45, MaxPressure: .75}
	var n NudgeState
	n.Decide(cfg, 80_000, 300_000, useful)
	for range 14 {
		if got := n.Decide(cfg, 135_000, 300_000, useful); got != "" {
			t.Fatal("iteration suppression", got)
		}
	}
	if got := n.Decide(cfg, 135_000, 300_000, useful); got != "growth" {
		t.Fatal(got)
	}
	s := New()
	s.Nudge = n
	raw, _ := json.Marshal(s)
	var loaded State
	if err := json.Unmarshal(raw, &loaded); err != nil {
		t.Fatal(err)
	}
	if got := loaded.Nudge.Decide(cfg, 225_000, 300_000, useful); got != "" {
		t.Fatal("lost cooldown", got)
	}
	for range 4 {
		loaded.Nudge.Decide(cfg, 135_000, 300_000, useful)
	}
	if got := loaded.Nudge.Decide(cfg, 225_000, 300_000, useful); got != "pressure" {
		t.Fatal(got)
	}
	loaded.Nudge.Compressed(100_000)
	if got := loaded.Nudge.Decide(cfg, 225_000, 300_000, useful); got != "" {
		t.Fatal("compression should reset cooldown", got)
	}
	child := loaded.Fork(nil)
	if child.Nudge.Initialized || loaded.Nudge.Requests == 0 {
		t.Fatal("fork inherited or mutated scheduling")
	}
}

func TestNudgeResetsForChangedBudget(t *testing.T) {
	var n NudgeState
	useful := Overview{TotalCompressibleRanges: 1, EstimatedSavings: 30000}
	if got := n.Decide(NudgeConfig{}, 170000, 200000, useful); got != "pressure" {
		t.Fatal(got)
	}
	if got := n.Decide(NudgeConfig{}, 170000, 190000, useful); got != "pressure" {
		t.Fatal("new budget inherited old cooldown", got)
	}
}

func TestNudgeConfiguration(t *testing.T) {
	if c := (NudgeConfig{MaxPressure: .7}).Defaults(); c.MinPressure != .7 || c.MaxPressure != .7 {
		t.Fatalf("custom pressure ignored: %+v", c)
	}
	c := NudgeConfig{MinPressure: .2, MaxPressure: .4, EmergencyPressure: .6, Frequency: 2, IterationThreshold: 3, GrowthTokens: 100, MinGrowthTokens: 50, MinBenefitTokens: 10}
	var n NudgeState
	useful := Overview{TotalCompressibleRanges: 1, EstimatedSavings: 10}
	if got := n.Decide(c, 400, 1000, useful); got != "pressure" {
		t.Fatal(got)
	}
	if got := n.Decide(c, 500, 1000, useful); got != "" {
		t.Fatal(got)
	}
	if got := n.Decide(c, 500, 1000, useful); got != "pressure" {
		t.Fatal(got)
	}
	if got := n.Decide(c, 600, 1000, useful); got != "emergency" {
		t.Fatal(got)
	}
}
