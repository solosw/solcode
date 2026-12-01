package tool

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

type unifiedMemoryWriter struct {
	facts []MemoryWriteRequest
	err   error
}

func (w *unifiedMemoryWriter) WriteMemory(_ context.Context, req MemoryWriteRequest) (MemoryWriteResult, error) {
	w.facts = append(w.facts, req)
	return MemoryWriteResult{Stored: true, Kind: req.Kind, Scope: req.Scope}, w.err
}

func TestWriteMemoryRoutesSemanticFacts(t *testing.T) {
	writer := &unifiedMemoryWriter{}
	entry := NewWriteMemoryTool(writer)
	ctx := &UseContext{SessionID: "s1", WorkDir: t.TempDir()}
	result, err := entry.Invoke(t.Context(), ctx, json.RawMessage("{\"memory\":\"Use Go tests.\",\"tags\":[\"Build\",\"build\"],\"scope\":\"session\"}"))
	if err != nil || result.IsError {
		t.Fatalf("write=%+v err=%v", result, err)
	}
	if len(writer.facts) != 1 {
		t.Fatalf("writes=%d", len(writer.facts))
	}
	got := writer.facts[0]
	if got.Kind != "fact" || got.Scope != "session" || got.SessionID != "s1" || got.WorkDir != ctx.WorkDir || !reflect.DeepEqual(got.Tags, []string{"build"}) {
		t.Fatalf("request=%+v", got)
	}
}

func TestWriteMemoryValidation(t *testing.T) {
	for _, tc := range []struct {
		kind      string
		length    int
		wantError bool
	}{
		{"fact", 1200, false}, {"fact", 1201, true}, {"preference", 20, false}, {"event", 20, false}, {"constraint", 20, true}, {"task", 20, true}, {"workflow", 20, true}, {"procedure", 20, true}, {"unknown", 20, true}, {"", 0, true},
	} {
		writer := &unifiedMemoryWriter{}
		payload, _ := json.Marshal(WriteMemoryParams{Kind: tc.kind, Memory: strings.Repeat("中", tc.length)})
		result, err := NewWriteMemoryTool(writer).Invoke(t.Context(), nil, payload)
		if err != nil || result.IsError != tc.wantError {
			t.Fatalf("kind=%s length=%d result=%+v err=%v", tc.kind, tc.length, result, err)
		}
		if tc.wantError && len(writer.facts) != 0 {
			t.Fatal("invalid input wrote a memory")
		}
	}
	result, err := NewWriteMemoryTool(nil).Invoke(t.Context(), nil, json.RawMessage("{\"memory\":\"durable fact\"}"))
	if err != nil || !result.IsError {
		t.Fatal("disabled memory accepted a write")
	}
}

func TestWriteMemoryPropagatesStoreFailure(t *testing.T) {
	writer := &unifiedMemoryWriter{err: errors.New("store unavailable")}
	result, err := NewWriteMemoryTool(writer).Invoke(t.Context(), nil, json.RawMessage("{\"memory\":\"remember this\"}"))
	if err != nil || !result.IsError || !strings.Contains(result.Text, "store unavailable") {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestWriteMemorySchemaDoesNotExposeLegacySessionSource(t *testing.T) {
	data, err := json.Marshal(NewWriteMemoryTool(nil).InputSchema())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "session_memory") || strings.Contains(string(data), "source") {
		t.Fatalf("legacy route remains in schema: %s", data)
	}
}
