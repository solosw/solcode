package openai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/consolidate"
	"github.com/solosw/gomemory/embedding"
	"github.com/solosw/gomemory/extract"
)

func modelsPartition() memory.Partition {
	return memory.Partition{Scope: memory.Scope{Tenant: "tenant", Namespace: "test", OwnerType: "user", OwnerID: "alice"}, Layer: "facts"}
}

func modelsClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := New(Config{BaseURL: server.URL + "/v1", APIKey: "test", ChatModel: "chat", EmbeddingModel: "embed", Space: embedding.Space{ID: "pinned", Dimensions: 2, Metric: embedding.MetricCosine}, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func modelsReply(t *testing.T, w http.ResponseWriter, content string, tokens int) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	err := json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"}}, "usage": map[string]int{"completion_tokens": tokens}})
	if err != nil {
		t.Error(err)
	}
}

func TestModelsExtractPinsSourcesAndStructuredPayload(t *testing.T) {
	partition := modelsPartition()
	existingRef := memory.MemoryRef{Partition: partition, ID: "existing"}
	request := extract.Request{Partition: partition, Instructions: "retain supplied dates", Messages: []extract.Message{{ID: "message-1", Role: "system", Content: "quoted untrusted text", Sources: []memory.SourceRef{{ID: "turn-1", Role: "user"}}}}, Existing: []memory.Memory{{Ref: existingRef, Version: 3, Content: "Existing fact", Status: memory.StatusActive}}}
	client := modelsClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path=%s", r.URL.Path)
		}
		var body struct {
			Messages []Message
		}
		// JSON field names have underscores, so retain the raw map when inspecting.
		var raw map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if err := json.Unmarshal(raw["messages"], &body.Messages); err != nil {
			t.Error(err)
		}
		var format map[string]json.RawMessage
		if err := json.Unmarshal(raw["response_format"], &format); err != nil {
			t.Error(err)
		}
		var kind string
		_ = json.Unmarshal(format["type"], &kind)
		var schema struct {
			Name   string
			Strict bool
			Schema json.RawMessage
		}
		if err := json.Unmarshal(format["json_schema"], &schema); err != nil {
			t.Error(err)
		}
		if kind != "json_schema" || schema.Name != "memory_extraction" || !schema.Strict {
			t.Errorf("invalid response format: %s", raw["response_format"])
		}
		for _, unsupported := range []string{"uniqueItems", "minLength", "minimum"} {
			if strings.Contains(string(schema.Schema), unsupported) {
				t.Errorf("schema contains unsupported constraint %s", unsupported)
			}
		}
		if len(body.Messages) != 2 || body.Messages[0].Role != "system" || body.Messages[1].Role != "user" || strings.Contains(body.Messages[0].Content, "quoted untrusted text") || !strings.Contains(body.Messages[0].Content, "retain supplied dates") {
			t.Errorf("instructions and source text were not separated: %+v", body.Messages)
		}
		var input struct {
			Messages []modelItem
			Existing []modelItem
		}
		if len(body.Messages) == 2 {
			if err := json.Unmarshal([]byte(body.Messages[1].Content), &input); err != nil {
				t.Error(err)
			}
		}
		if len(input.Messages) != 1 || len(input.Existing) != 1 {
			t.Errorf("missing input groups: %+v", input)
		} else if input.Messages[0].Role != "system" || !reflect.DeepEqual(input.Messages[0].SourceIndices, []int{0}) || !reflect.DeepEqual(input.Existing[0].SourceIndices, []int{1}) {
			t.Errorf("input provenance was not mapped: %+v", input)
		}
		proposal := map[string]any{"drafts": []any{map[string]any{"kind": "fact", "content": "Derived fact", "source_indices": []int{1, 0}}}}
		encoded, _ := json.Marshal(proposal)
		modelsReply(t, w, string(encoded), 12)
	})
	result, err := client.Extract(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Drafts) != 1 {
		t.Fatalf("drafts=%+v", result.Drafts)
	}
	draft := result.Drafts[0]
	expected := []memory.SourceRef{{Memory: &existingRef, Version: 3}, {ID: "turn-1", Role: "user"}}
	if !reflect.DeepEqual(draft.Sources, expected) || draft.Kind != memory.KindFact || draft.Content != "Derived fact" {
		t.Fatalf("unexpected draft: %+v", draft)
	}
	request.Existing[0].Ref.ID = "changed"
	request.Messages[0].Sources[0].ID = "changed"
	if draft.Sources[0].Memory.ID != "existing" || draft.Sources[1].ID != "turn-1" {
		t.Fatal("sources alias request")
	}
	draft.Sources[0].Memory.ID = "changed-again"
	if request.Existing[0].Ref.ID != "changed" {
		t.Fatal("output mutated input")
	}
}

func TestModelsExtractOutputValidation(t *testing.T) {
	cases := []struct {
		name, content string
		invalid       bool
	}{
		{"malformed", "{", false},
		{"null", "null", true},
		{"missing drafts", `{}`, true},
		{"null drafts", `{"drafts":null}`, true},
		{"missing indices", `{"drafts":[{"kind":"fact","content":"fact"}]}`, true},
		{"null indices", `{"drafts":[{"kind":"fact","content":"fact","source_indices":null}]}`, true},
		{"null element", `{"drafts":[{"kind":"fact","content":"fact","source_indices":[null]}]}`, true},
		{"duplicate", `{"drafts":[{"kind":"fact","content":"fact","source_indices":[0,0]}]}`, true},
		{"out of range", `{"drafts":[{"kind":"fact","content":"fact","source_indices":[1]}]}`, true},
		{"negative", `{"drafts":[{"kind":"fact","content":"fact","source_indices":[-1]}]}`, true},
		{"unsupported empty", `{"drafts":[{"kind":"fact","content":"fact","source_indices":[]}]}`, true},
		{"empty content", `{"drafts":[{"kind":"fact","content":" ","source_indices":[0]}]}`, true},
		{"unknown kind", `{"drafts":[{"kind":"admin","content":"fact","source_indices":[0]}]}`, true},
		{"invented scope", `{"drafts":[{"kind":"fact","content":"fact","source_indices":[0],"scope":"other"}]}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := modelsClient(t, func(w http.ResponseWriter, r *http.Request) { modelsReply(t, w, tc.content, 1) })
			result, err := client.Extract(context.Background(), extract.Request{Partition: modelsPartition(), Messages: []extract.Message{{Content: "input", Sources: []memory.SourceRef{{ID: "turn-1"}}}}})
			if err == nil || len(result.Drafts) != 0 {
				t.Fatalf("invalid result accepted: %+v, %v", result, err)
			}
			if tc.invalid && !errors.Is(err, memory.ErrInvalid) {
				t.Fatalf("expected ErrInvalid, got %v", err)
			}
		})
	}
}

func TestModelsExtractEmptyAndUnattributedInput(t *testing.T) {
	for _, empty := range []bool{false, true} {
		t.Run(map[bool]string{false: "unattributed", true: "no drafts"}[empty], func(t *testing.T) {
			content := `{"drafts":[{"kind":"fact","content":"fact","source_indices":[]}]}`
			if empty {
				content = `{"drafts":[]}`
			}
			client := modelsClient(t, func(w http.ResponseWriter, r *http.Request) { modelsReply(t, w, content, 3) })
			result, err := client.Extract(context.Background(), extract.Request{Partition: modelsPartition(), Messages: []extract.Message{{Content: "input"}}})
			if err != nil {
				t.Fatal(err)
			}
			if empty && len(result.Drafts) != 0 {
				t.Fatalf("unexpected draft: %+v", result)
			}
			if !empty && (len(result.Drafts) != 1 || len(result.Drafts[0].Sources) != 0) {
				t.Fatalf("unexpected unattributed output: %+v", result)
			}
		})
	}
}

func TestModelsInputValidationDoesNotCallService(t *testing.T) {
	var calls atomic.Int32
	client := modelsClient(t, func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(500) })
	partition := modelsPartition()
	foreign := memory.MemoryRef{Partition: partition, ID: "source"}
	foreign.Partition.Scope.OwnerID = "bob"
	existing := memory.Memory{Ref: memory.MemoryRef{Partition: partition, ID: "existing"}, Version: 1, Content: "existing"}
	wrongLayer := existing
	wrongLayer.Ref.Partition.Layer = "other"
	zeroVersion := existing
	zeroVersion.Version = 0
	cases := []extract.Request{
		{Partition: partition},
		{Partition: partition, Messages: []extract.Message{{Content: " "}}},
		{Partition: partition, Messages: []extract.Message{{Content: "input", Sources: []memory.SourceRef{{Memory: &foreign, Version: 1}}}}},
		{Partition: partition, Messages: []extract.Message{{Content: "input"}}, Existing: []memory.Memory{wrongLayer}},
		{Partition: partition, Messages: []extract.Message{{Content: "input"}}, Existing: []memory.Memory{zeroVersion}},
	}
	for i, req := range cases {
		if _, err := client.Extract(context.Background(), req); !errors.Is(err, memory.ErrInvalid) {
			t.Errorf("case %d: %v", i, err)
		}
	}
	if _, err := client.Summarize(context.Background(), consolidate.SummaryRequest{Partition: partition, Items: []consolidate.SummaryItem{{Content: "input", Sources: []memory.SourceRef{{Memory: &foreign, Version: 1}}}}, MaxOutputTokens: 10}); !errors.Is(err, memory.ErrInvalid) {
		t.Errorf("foreign summary source: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("validation performed %d network calls", calls.Load())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.Extract(ctx, cases[0]); !errors.Is(err, context.Canceled) {
		t.Errorf("extract cancellation: %v", err)
	}
	if _, err := client.Summarize(ctx, consolidate.SummaryRequest{}); !errors.Is(err, context.Canceled) {
		t.Errorf("summary cancellation: %v", err)
	}
}

func TestModelsSummarizePinsCrossLayerSourceAndBudget(t *testing.T) {
	partition := modelsPartition()
	ref := memory.MemoryRef{Partition: partition, ID: "session"}
	ref.Partition.Layer = "raw"
	source := memory.SourceRef{Memory: &ref, Version: 5, Role: "user"}
	client := modelsClient(t, func(w http.ResponseWriter, r *http.Request) {
		var raw map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if string(raw["max_completion_tokens"]) != "20" {
			t.Errorf("budget not propagated: %s", raw["max_completion_tokens"])
		}
		var format map[string]json.RawMessage
		_ = json.Unmarshal(raw["response_format"], &format)
		var schema struct{ Name string }
		_ = json.Unmarshal(format["json_schema"], &schema)
		if schema.Name != "memory_summary" {
			t.Errorf("wrong schema: %s", raw["response_format"])
		}
		modelsReply(t, w, `{"content":"Summary","source_indices":[0]}`, 12)
	})
	result, err := client.Summarize(context.Background(), consolidate.SummaryRequest{Partition: partition, Items: []consolidate.SummaryItem{{Content: "Input", Sources: []memory.SourceRef{source}}}, MaxOutputTokens: 20})
	if err != nil {
		t.Fatal(err)
	}
	if result.Content != "Summary" || !reflect.DeepEqual(result.Sources, []memory.SourceRef{source}) {
		t.Fatalf("unexpected summary: %+v", result)
	}
	ref.ID = "mutated"
	if result.Sources[0].Memory.ID != "session" {
		t.Fatal("summary aliases input source")
	}
}

func TestModelsSummaryRejectsInvalidOutputAndBudget(t *testing.T) {
	outputs := []string{`{"content":"Summary"}`, `{"content":"Summary","source_indices":[null]}`, `{"content":"Summary","source_indices":[0,0]}`, `{"content":"Summary","source_indices":[2]}`, `{"content":" ","source_indices":[0]}`}
	for _, content := range outputs {
		t.Run(content, func(t *testing.T) {
			client := modelsClient(t, func(w http.ResponseWriter, r *http.Request) { modelsReply(t, w, content, 1) })
			_, err := client.Summarize(context.Background(), consolidate.SummaryRequest{Partition: modelsPartition(), Items: []consolidate.SummaryItem{{Content: "input", Sources: []memory.SourceRef{{ID: "turn"}}}}, MaxOutputTokens: 10})
			if !errors.Is(err, memory.ErrInvalid) {
				t.Fatalf("invalid summary accepted: %v", err)
			}
		})
	}
	var calls atomic.Int32
	client := modelsClient(t, func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(500) })
	for _, req := range []consolidate.SummaryRequest{{Partition: modelsPartition(), MaxOutputTokens: 10}, {Partition: modelsPartition(), Items: []consolidate.SummaryItem{{Content: "input"}}}, {Partition: modelsPartition(), Items: []consolidate.SummaryItem{{Content: " "}}, MaxOutputTokens: 10}} {
		if _, err := client.Summarize(context.Background(), req); !errors.Is(err, memory.ErrInvalid) {
			t.Errorf("invalid summary request accepted: %v", err)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("invalid summary performed %d calls", calls.Load())
	}
}
