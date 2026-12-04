package contextcompression

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
)

func TestClonePreservesArchiveAndIsolatesMutableState(t *testing.T) {
	s := New()
	if err := s.Sync(history()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Compress(Request{Start: "m2", End: "m5", Summary: "Read a.go; original evidence is archived."}); err != nil {
		t.Fatal(err)
	}
	view := sdk.NewUserMessage(sdk.NewTextBlock("cached summary view"))
	s.Blocks[0].View = &view
	if _, err := s.Messages(); err != nil {
		t.Fatal(err)
	}
	before, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	clone := s.Clone()
	after, err := json.Marshal(clone)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("clone changed serialized archive")
	}
	if clone.sourceIndex != nil || clone.blockIndex != nil {
		t.Fatal("clone retained parent indexes")
	}
	// SDK payloads are immutable. Their sharing avoids copying the archived text.
	if clone.Sources[0].Message.Content[0].OfText != s.Sources[0].Message.Content[0].OfText {
		t.Fatal("clone copied immutable message payload")
	}
	clone.Active[0] = "m6"
	clone.Sources[0].Ref = "changed"
	clone.Sources[1].Message = sdk.NewUserMessage(sdk.NewTextBlock("replacement"))
	clone.Blocks[0].Summary = "replacement summary"
	clone.Blocks[0].Children[0] = "m6"
	clone.Blocks[0].View.Role = "assistant"
	clone.NextMessage++
	clone.NextBlock++
	clone.Revision++
	clone.Nudge.Requests++
	clone.Forced.Budget++
	unchanged, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(unchanged) {
		t.Fatal("clone mutation changed parent archive")
	}
}

func TestForkDoesNotRetainExcludedArchive(t *testing.T) {
	s := New()
	if err := s.Sync(history()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Compress(Request{Start: "m2", End: "m5", Summary: "Read a.go; original evidence is archived."}); err != nil {
		t.Fatal(err)
	}
	s.Nudge.Requests = 12
	s.Forced.Budget = 1000
	empty := s.Fork(nil)
	if len(empty.Sources) != 0 || cap(empty.Sources) != 0 || len(empty.Blocks) != 0 || cap(empty.Blocks) != 0 || len(empty.Active) != 0 || cap(empty.Active) != 0 {
		t.Fatal("empty fork retained archive storage")
	}
	if empty.NextMessage != s.NextMessage || empty.NextBlock != s.NextBlock || empty.Revision != s.Revision {
		t.Fatal("empty fork lost stable reference counters")
	}
	if empty.Nudge != (NudgeState{}) || empty.Forced != (ForcedState{}) {
		t.Fatal("fork retained parent maintenance state")
	}
	selected := s.Fork([]sdk.MessageParam{s.Sources[6].Message})
	if len(selected.Sources) != 1 || selected.Sources[0].Ref != "m7" || len(selected.Blocks) != 0 {
		t.Fatal("fork retained unselected evidence")
	}
	for _, entry := range selected.Sources[len(selected.Sources):cap(selected.Sources)] {
		if !reflect.DeepEqual(entry, Entry{}) {
			t.Fatal("source backing array retained excluded message")
		}
	}
	for _, block := range selected.Blocks[len(selected.Blocks):cap(selected.Blocks)] {
		if !reflect.DeepEqual(block, Block{}) {
			t.Fatal("block backing array retained excluded evidence")
		}
	}
	if selected.sourceIndex != nil || selected.blockIndex != nil {
		t.Fatal("fork retained archive indexes")
	}
	summary, err := s.message("b1")
	if err != nil {
		t.Fatal(err)
	}
	inherited := s.Fork([]sdk.MessageParam{summary})
	if len(inherited.Sources) != 4 || len(inherited.Blocks) != 1 {
		t.Fatal("fork lost reachable evidence")
	}
	if err := inherited.Restore("b1", true, 0); err != nil {
		t.Fatal(err)
	}
	restored, err := inherited.Messages()
	if err != nil {
		t.Fatal(err)
	}
	if len(restored) != 4 || len(s.Active) != 5 {
		t.Fatal("child restoration changed parent view")
	}
}

func BenchmarkStateClone(b *testing.B) {
	s := New()
	text := strings.Repeat("archived evidence ", 1<<17)
	for i := 0; i < 16; i++ {
		ref := fmt.Sprintf("m%d", i+1)
		s.Sources = append(s.Sources, Entry{Ref: ref, Message: sdk.NewUserMessage(sdk.NewTextBlock(text))})
		s.Active = append(s.Active, ref)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		stateCloneBenchmarkSink = s.Clone()
	}
}

var stateCloneBenchmarkSink *State
