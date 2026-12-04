package session

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/contextcompression"
)

func TestFileStoreStreamingJSONRoundTrip(t *testing.T) {
	view := sdk.NewUserMessage(sdk.NewTextBlock("summary view"))
	var message sdk.MessageParam
	if err := json.Unmarshal([]byte(`{"role":"assistant","content":[{"type":"tool_use","id":"read","name":"View","input":{"path":"a.go","future":{"key":"value"}},"future_field":"preserve"}],"future_message_field":true}`), &message); err != nil {
		t.Fatal(err)
	}
	state := &contextcompression.State{
		Version: 1, Revision: 3, NextMessage: 2, NextBlock: 1,
		Nudge:   contextcompression.NudgeState{Requests: 4, LastRequest: 2, Budget: 10000, BaselineTokens: 100, LastLevel: "pressure", Initialized: true},
		Forced:  contextcompression.ForcedState{Budget: 10000, BaselineTokens: 100},
		Sources: []contextcompression.Entry{{Ref: "m1", Message: message}, {Ref: "m2", Message: sdk.NewUserMessage(sdk.NewToolResultBlock("read", "file content <>& 中文", false))}},
		Blocks:  []contextcompression.Block{{FromRevision: 2, Ref: "b1", Topic: "read", Summary: "summary", Children: []string{"m1", "m2"}, Level: 1, View: &view}},
		Active:  []string{"b1"},
	}
	full := NewSession("archive", "/project", "model")
	full.Compression = state
	full.Subagent = json.RawMessage(`{"future_record":{"tags":["a","b"]}}`)
	full.Messages = []sdk.MessageParam{view}
	full.Summary = "durable summary"
	for _, saved := range []*Session{NewSession("empty", "", ""), {Metadata: Metadata{ID: "empty-state"}, Compression: contextcompression.New()}, full} {
		t.Run(string(saved.Metadata.ID), func(t *testing.T) {
			store := NewFileStore(t.TempDir())
			if err := store.Save(t.Context(), saved); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(store.pathFor(saved.Metadata.ID))
			if err != nil {
				t.Fatal(err)
			}
			expected, err := json.Marshal(saved)
			if err != nil {
				t.Fatal(err)
			}
			var want, got any
			if err := json.Unmarshal(expected, &want); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(want, got) {
				t.Fatalf("streamed JSON changed persisted fields: want %s, got %s", expected, data)
			}
			loaded, err := store.Load(t.Context(), saved.Metadata.ID)
			if err != nil {
				t.Fatal(err)
			}
			if loaded.Compression != nil {
				if _, err := loaded.Compression.Messages(); err != nil {
					t.Fatal(err)
				}
				if len(loaded.Compression.Blocks) > 0 {
					if err := loaded.Compression.Restore("b1", true, 0); err != nil {
						t.Fatal(err)
					}
					if len(loaded.Compression.Active) != 2 {
						t.Fatal("restored archive lost messages")
					}
				}
			}
		})
	}
}

func TestFileStoreStreamingFailureKeepsPreviousSnapshot(t *testing.T) {
	store := NewFileStore(t.TempDir())
	saved := NewSession("atomic-stream", "", "")
	saved.Messages = []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock("previous"))}
	if err := store.Save(t.Context(), saved); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(store.pathFor(saved.Metadata.ID))
	if err != nil {
		t.Fatal(err)
	}
	saved.Compression = &contextcompression.State{Version: 1, Sources: []contextcompression.Entry{
		{Ref: "m1", Message: sdk.NewUserMessage(sdk.NewTextBlock(strings.Repeat("already streamed ", 20000)))},
		{Ref: "m2", Message: sdk.NewAssistantMessage(sdk.NewToolUseBlock("invalid", json.RawMessage("{"), "View"))},
	}}
	if err := store.Save(t.Context(), saved); err == nil {
		t.Fatal("expected invalid archived message to fail encoding")
	}
	after, err := os.ReadFile(store.pathFor(saved.Metadata.ID))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("partial stream replaced previous snapshot")
	}
	temporary, err := filepath.Glob(filepath.Join(store.dir, ".session-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(temporary) != 0 {
		t.Fatalf("temporary files remain after failure: %v", temporary)
	}
}

func BenchmarkFileStoreLargeArchive(b *testing.B) {
	saved := NewSession("large-archive", "", "")
	saved.Compression = contextcompression.New()
	for i := 0; i < 640; i++ {
		saved.Compression.Sources = append(saved.Compression.Sources, contextcompression.Entry{Ref: fmt.Sprintf("m%d", i+1), Message: sdk.NewUserMessage(sdk.NewTextBlock(strings.Repeat("x", 64*1024)))})
	}
	saved.Compression.Active = []string{"m640"}
	saved.Messages = []sdk.MessageParam{saved.Compression.Sources[639].Message}
	saved.MessageTimestamps = []time.Time{time.Now()}
	b.Run("MarshalIndent", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(40 * 1024 * 1024)
		for i := 0; i < b.N; i++ {
			if _, err := json.MarshalIndent(saved, "", "  "); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Stream", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(40 * 1024 * 1024)
		for i := 0; i < b.N; i++ {
			if err := writeSessionJSON(io.Discard, saved); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Save", func(b *testing.B) {
		store := NewFileStore(b.TempDir())
		b.ReportAllocs()
		b.SetBytes(40 * 1024 * 1024)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := store.Save(b.Context(), saved); err != nil {
				b.Fatal(err)
			}
		}
	})
}
