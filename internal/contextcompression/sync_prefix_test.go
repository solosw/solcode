package contextcompression

import (
	"encoding/json"
	"reflect"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
)

type countedSyncInput struct{ calls *int }

func (v *countedSyncInput) MarshalJSON() ([]byte, error) {
	*v.calls++
	return []byte("{}"), nil
}

func TestSyncAppendedCheckpointDoesNotEncodeUnchangedPrefix(t *testing.T) {
	calls := 0
	messages := []sdk.MessageParam{
		sdk.NewUserMessage(sdk.NewTextBlock("task")),
		sdk.NewAssistantMessage(sdk.NewToolUseBlock("call", &countedSyncInput{calls: &calls}, "View")),
	}
	s := New()
	if err := s.Sync(messages); err != nil {
		t.Fatal(err)
	}
	if calls == 0 {
		t.Fatal("fixture did not exercise JSON encoder")
	}
	before := calls
	next := append(append([]sdk.MessageParam(nil), messages...), sdk.NewUserMessage(sdk.NewToolResultBlock("call", "result", false)))
	if err := s.Sync(next); err != nil {
		t.Fatal(err)
	}
	if calls != before {
		t.Fatalf("re-encoded unchanged prefix: %d extra calls", calls-before)
	}
	if !reflect.DeepEqual(s.Active, []string{"m1", "m2", "m3"}) {
		t.Fatal(s.Active)
	}
}

func TestSyncPrefixPreservesOrderedMatching(t *testing.T) {
	a := sdk.NewUserMessage(sdk.NewTextBlock("a"))
	b := sdk.NewUserMessage(sdk.NewTextBlock("b"))
	overlay := sdk.NewUserMessage(sdk.NewTextBlock("transient"))
	edited := sdk.NewUserMessage(sdk.NewTextBlock("edited"))
	// A decoded message can be structurally different while serializing equally.
	raw, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	var decoded sdk.MessageParam
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		old, next []sdk.MessageParam
		refs      []string
	}{
		{"append duplicates", []sdk.MessageParam{a, b, a}, []sdk.MessageParam{a, b, a, a}, []string{"m1", "m2", "m3", "m4"}},
		{"remove overlay after prefix", []sdk.MessageParam{a, overlay, b, a}, []sdk.MessageParam{a, b, a}, []string{"m1", "m3", "m4"}},
		{"remove first overlay", []sdk.MessageParam{overlay, a, b}, []sdk.MessageParam{a, b}, []string{"m2", "m3"}},
		{"edit then match suffix", []sdk.MessageParam{a, b, a}, []sdk.MessageParam{a, edited, a}, []string{"m1", "m4", "m3"}},
		{"truncate", []sdk.MessageParam{a, b, a}, []sdk.MessageParam{a, b}, []string{"m1", "m2"}},
		{"reorder duplicates", []sdk.MessageParam{a, b, a}, []sdk.MessageParam{a, a, b}, []string{"m1", "m3", "m4"}},
		{"decoded prefix", []sdk.MessageParam{a, b}, []sdk.MessageParam{decoded, b}, []string{"m1", "m2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New()
			if err := s.Sync(tc.old); err != nil {
				t.Fatal(err)
			}
			if err := s.Sync(tc.next); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(s.Active, tc.refs) {
				t.Fatalf("refs %v want %v", s.Active, tc.refs)
			}
			got, err := s.Messages()
			if err != nil {
				t.Fatal(err)
			}
			wantJSON, err := json.Marshal(tc.next)
			if err != nil {
				t.Fatal(err)
			}
			gotJSON, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			if string(gotJSON) != string(wantJSON) {
				t.Fatal("history changed")
			}
		})
	}
}
