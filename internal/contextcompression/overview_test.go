package contextcompression

import (
	sdk "github.com/anthropics/anthropic-sdk-go"
	contextmessage "github.com/solosw/solcode/internal/message"
	"strings"
	"testing"
)

func TestOverviewRecommendsHighestBenefitBeyondBoundedLists(t *testing.T) {
	s := New()
	messages := []sdk.MessageParam{
		sdk.NewUserMessage(sdk.NewTextBlock(strings.Repeat("small history ", 100))),
		sdk.NewUserMessage(sdk.NewTextBlock(contextmessage.DynamicContextText("mode", "current mode"))),
		sdk.NewAssistantMessage(sdk.NewTextBlock(strings.Repeat("older large completed evidence ", 10000))),
		sdk.NewUserMessage(sdk.NewTextBlock(contextmessage.DynamicContextText("skill", "current skill"))),
		sdk.NewAssistantMessage(sdk.NewTextBlock(strings.Repeat("newest small completed evidence ", 200))),
		sdk.NewUserMessage(sdk.NewTextBlock("current request")),
	}
	if err := s.Sync(messages); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Compress(Request{Start: "m3", End: "m3", Summary: strings.Repeat("older folded evidence ", 3000)}); err != nil {
		t.Fatal(err)
	}
	o := s.Overview(200000, 1)
	if len(o.CompressibleRanges) != 1 || o.CompressibleRanges[0].Start != "m1" || o.RecommendedRange == nil || o.RecommendedRange.Start != "b1" || o.RecommendedRange.End != "b1" {
		t.Fatalf("highest-benefit block missing outside chronological page: %+v", o)
	}
	if _, err := s.Compress(Request{Start: o.RecommendedRange.Start, End: o.RecommendedRange.End, Summary: "Completed older work.", Revision: &o.Revision}); err != nil {
		t.Fatal(err)
	}
	if err := s.Restore("b2", true, 0); err != nil {
		t.Fatal(err)
	}
	restored, _ := s.Messages()
	if Text(restored[2]) != Text(messages[2]) {
		t.Fatal("original evidence changed")
	}
}

func TestOverviewRangesCanBeCompressedDirectly(t *testing.T) {
	s := New()
	if err := s.Sync(history()); err != nil {
		t.Fatal(err)
	}
	overview := s.Overview(100_000, 0)
	if overview.TotalCompressibleRanges != 1 || overview.TotalProtectedRanges != 1 || overview.EstimatedSavings <= 0 {
		t.Fatalf("%+v", overview)
	}
	r := overview.CompressibleRanges[0]
	if r.Start != "m1" || r.End != "m6" {
		t.Fatalf("%+v", r)
	}
	if _, err := s.Compress(Request{Start: r.Start, End: r.End, Summary: "Completed old investigation.", Revision: &overview.Revision}); err != nil {
		t.Fatal("advertised range rejected", err)
	}
	if got := s.Overview(100_000, 0); got.Revision != 1 || len(got.Blocks) != 1 {
		t.Fatalf("%+v", got)
	}
}

func TestOverviewExpandsProtectionAcrossToolGroups(t *testing.T) {
	messages := history()
	overlay := sdk.NewUserMessage(sdk.NewTextBlock(contextmessage.DynamicContextText("mode", "current policy")))
	messages = append(messages[:4], append([]sdk.MessageParam{overlay}, messages[4:]...)...)
	s := New()
	if err := s.Sync(messages); err != nil {
		t.Fatal(err)
	}
	o := s.Overview(100_000, 0)
	for _, r := range o.CompressibleRanges {
		a, b, err := s.Range(r.Start, r.End)
		if err != nil {
			t.Fatal(err)
		}
		safe := boundaries(messages)
		if !safe[a] || !safe[b] {
			t.Fatalf("unsafe range %+v", r)
		}
		for i := a; i < b; i++ {
			if i >= 3 && i <= 5 {
				t.Fatalf("protected exchange advertised: %+v", r)
			}
		}
	}
	limited := s.Overview(100_000, 1)
	if len(limited.CompressibleRanges) > 1 || len(limited.ProtectedRanges) > 1 || limited.TotalProtectedRanges != o.TotalProtectedRanges || limited.CompressibleTokens != o.CompressibleTokens {
		t.Fatal("bounded overview lost totals")
	}
}
