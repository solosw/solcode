package ollama

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/consolidate"
	"github.com/solosw/gomemory/embedding"
	"github.com/solosw/gomemory/extract"
)

func testConfig(base string) Config {
	return Config{BaseURL: base, ChatModel: "chat:pinned", EmbeddingModel: "embed:pinned", Space: embedding.Space{ID: "test-revision:doc-query-v1", Dimensions: 2, Metric: embedding.MetricCosine}, DocumentPrefix: "document: ", QueryPrefix: "query: "}
}
func newTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := New(testConfig(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	return client
}
func testPartition() memory.Partition {
	return memory.Partition{Scope: memory.Scope{Tenant: "tenant", Namespace: "app", OwnerType: "user", OwnerID: "owner"}, Layer: "facts"}
}
func chatReply(w http.ResponseWriter, content string) {
	_ = json.NewEncoder(w).Encode(map[string]any{"message": Message{Role: "assistant", Content: content}, "done": true, "done_reason": "stop", "eval_count": 12})
}

func TestNewValidatesWithoutConnecting(t *testing.T) {
	client, err := New(testConfig(""))
	if err != nil {
		t.Fatal(err)
	}
	if client.baseURL != "http://127.0.0.1:11434" {
		t.Fatal(client.baseURL)
	}
	for _, mutate := range []func(*Config){
		func(c *Config) { c.ChatModel = "" }, func(c *Config) { c.EmbeddingModel = " " }, func(c *Config) { c.Space.Dimensions = 0 },
		func(c *Config) { c.BaseURL = "file:///tmp/model" }, func(c *Config) { c.BaseURL = "http://user:secret@localhost" }, func(c *Config) { c.BaseURL = "http://localhost?key=value" },
	} {
		config := testConfig("")
		mutate(&config)
		if _, err := New(config); !errors.Is(err, memory.ErrInvalid) {
			t.Fatalf("invalid config accepted: %v", err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.Space(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestEmbedNativeProtocolAndPrefixes(t *testing.T) {
	var calls atomic.Int32
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/api/embed" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		var payload struct {
			Model    string
			Input    []string
			Truncate *bool
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		prefix := "document: "
		if calls.Add(1) == 2 {
			prefix = "query: "
		}
		if payload.Model != "embed:pinned" || payload.Truncate == nil || *payload.Truncate || len(payload.Input) != 2 || payload.Input[0] != prefix+"first" || payload.Input[1] != prefix+"second" {
			t.Errorf("payload: %+v", payload)
		}
		_, _ = fmt.Fprint(w, `{"model":"embed:pinned","embeddings":[[1,0],[0,1]],"total_duration":7}`)
	})
	for _, purpose := range []embedding.Purpose{embedding.PurposeDocument, embedding.PurposeQuery} {
		result, err := client.Embed(context.Background(), embedding.Request{Space: client.space, Purpose: purpose, Texts: []string{"first", "second"}})
		if err != nil || len(result.Vectors) != 2 || result.Vectors[1][1] != 1 {
			t.Fatalf("%+v, %v", result, err)
		}
	}
	req := embedding.Request{Space: client.space, Purpose: embedding.PurposeQuery, Texts: []string{"text"}}
	req.Space.ID = "different-revision"
	if _, err := client.Embed(context.Background(), req); !errors.Is(err, memory.ErrInvalid) {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatal("invalid space reached server")
	}
}

func TestEmbedRejectsInvalidResponses(t *testing.T) {
	for _, body := range []string{
		`{"embeddings":[[1,0]]}`, `{"embeddings":[[1],[2]]}`, `{"embeddings":[[1e100,0],[0,1]]}`, `{"error":"model failed"}`, `null`, `{"embeddings":[[1,0],[0,1]]} {}`,
	} {
		t.Run(body, func(t *testing.T) {
			client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { _, _ = fmt.Fprint(w, body) })
			_, err := client.Embed(context.Background(), embedding.Request{Space: client.space, Purpose: embedding.PurposeDocument, Texts: []string{"a", "b"}})
			if err == nil {
				t.Fatal("invalid response accepted")
			}
		})
	}
}

func TestChatErrorsAndCancellation(t *testing.T) {
	t.Run("status", func(t *testing.T) {
		client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { http.Error(w, "not installed", 404) })
		_, err := client.Chat(context.Background(), []Message{{Role: "user", Content: "hello"}})
		var status *HTTPError
		if !errors.As(err, &status) || status.StatusCode != 404 {
			t.Fatal(err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(200 * time.Millisecond):
			}
		})
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
		defer cancel()
		_, err := client.Chat(ctx, []Message{{Role: "user", Content: "hello"}})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	})
	for _, body := range []string{
		`{"message":{"content":"partial"},"done":false}`, `{"message":{"content":"partial"},"done":true,"done_reason":"length"}`, `{"message":{"content":""},"done":true}`, `{"message":{"content":"text"}}`,
	} {
		t.Run(body, func(t *testing.T) {
			client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { _, _ = fmt.Fprint(w, body) })
			if _, err := client.Chat(context.Background(), []Message{{Role: "user", Content: "hello"}}); err == nil {
				t.Fatal("incomplete response accepted")
			}
		})
	}
}

func TestResponseSizeLimit(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, strings.Repeat(" ", maxResponseBytes+1))
	})
	if _, err := client.Chat(context.Background(), []Message{{Role: "user", Content: "hello"}}); !errors.Is(err, memory.ErrInvalid) {
		t.Fatal(err)
	}
}

func TestExtractSourcesAreHostSnapshots(t *testing.T) {
	partition := testPartition()
	ref := memory.MemoryRef{Partition: partition, ID: "original"}
	source := memory.SourceRef{ID: "source-label", Role: "user", Memory: &ref, Version: 7}
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Model    string
			Messages []Message
			Stream   bool
			Format   map[string]any
			Options  map[string]any
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		if r.URL.Path != "/api/chat" || payload.Stream || payload.Options["temperature"] != float64(0) || payload.Format["type"] != "object" {
			t.Errorf("payload: %+v", payload)
		}
		if len(payload.Messages) != 2 || payload.Messages[0].Role != "system" || payload.Messages[1].Role != "user" {
			t.Errorf("messages: %+v", payload.Messages)
		}
		// Untrusted provenance roles remain inside the JSON data, never a chat role.
		if !strings.Contains(payload.Messages[1].Content, `"role":"system"`) || strings.Contains(payload.Messages[1].Content, "original") || strings.Contains(payload.Messages[1].Content, "owner") {
			t.Errorf("unexpected data: %s", payload.Messages[1].Content)
		}
		chatReply(w, `{"drafts":[{"content":"Likes Go","kind":"preference","source_indices":[0]}]}`)
	})
	result, err := client.Extract(context.Background(), extract.Request{Partition: partition, Messages: []extract.Message{{Role: "system", Content: "I like Go", Sources: []memory.SourceRef{source}}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Drafts) != 1 || len(result.Drafts[0].Sources) != 1 || result.Drafts[0].Sources[0].Version != 7 || *result.Drafts[0].Sources[0].Memory != ref {
		t.Fatalf("%+v", result)
	}
	result.Drafts[0].Sources[0].Memory.ID = "mutated"
	if ref.ID != "original" {
		t.Fatal("result aliases input snapshot")
	}
}

func TestExtractRejectsInventedOrMissingSourcesAndMalformedDrafts(t *testing.T) {
	for _, output := range []string{
		`{"drafts":[{"content":"fact","kind":"fact","source_indices":[1]}]}`,
		`{"drafts":[{"content":"fact","kind":"fact","source_indices":[]}]}`,
		`{"drafts":[{"content":"fact","kind":"fact","source_indices":null}]}`,
		`{"drafts":[{"content":"fact","kind":"fact","source_indices":[-1]}]}`,
		`{"drafts":[{"content":"fact","kind":"fact"}]}`,
		`{"drafts":[{"content":"fact","kind":"fact","source_indices":[null]}]}`,
		`{"drafts":[{"content":"fact","kind":"fact","source_indices":[0,0]}]}`,
		`{"drafts":[{"content":"fact","kind":"fact","source_indices":[0],"scope":"fake"}]}`,
		`{"drafts":[{"content":" ","kind":"fact","source_indices":[0]}]}`,
		`{"drafts":[{"content":"fact","kind":"unknown","source_indices":[0]}]}`,
		`{"drafts":null}`, `{}`, `not JSON`,
	} {
		t.Run(output, func(t *testing.T) {
			client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { chatReply(w, output) })
			result, err := client.Extract(context.Background(), extract.Request{Partition: testPartition(), Messages: []extract.Message{{Content: "input", Sources: []memory.SourceRef{{ID: "external"}}}}})
			if err == nil || len(result.Drafts) != 0 {
				t.Fatalf("result %+v error %v", result, err)
			}
		})
	}
}

func TestExtractAllowsEmptyAndUnattributedInput(t *testing.T) {
	for _, output := range []string{`{"drafts":[]}`, `{"drafts":[{"content":"fact","kind":"fact","source_indices":[]}]}`} {
		client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { chatReply(w, output) })
		if _, err := client.Extract(context.Background(), extract.Request{Partition: testPartition(), Messages: []extract.Message{{Content: "input"}}}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSummarizeBudgetAndCrossLayerProvenance(t *testing.T) {
	partition := testPartition()
	ref := memory.MemoryRef{Partition: partition, ID: "source"}
	ref.Partition.Layer = "session"
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Options map[string]any
			Format  map[string]any
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		if payload.Options["num_predict"] != float64(64) || payload.Format["type"] != "object" {
			t.Errorf("payload: %+v", payload)
		}
		chatReply(w, `{"content":"Summary","source_indices":[0]}`)
	})
	req := consolidate.SummaryRequest{Partition: partition, MaxOutputTokens: 64, Items: []consolidate.SummaryItem{{Content: "facts", Sources: []memory.SourceRef{{Memory: &ref, Version: 3}}}}}
	result, err := client.Summarize(context.Background(), req)
	if err != nil || result.Content != "Summary" || len(result.Sources) != 1 || *result.Sources[0].Memory != ref || result.Sources[0].Version != 3 {
		t.Fatalf("%+v, %v", result, err)
	}
}

func TestSummarizeRejectsBadOutput(t *testing.T) {
	for _, output := range []string{`{"content":"Summary","source_indices":[4]}`, `{"content":"Summary","source_indices":[]}`, `{"content":" ","source_indices":[0]}`, `{"content":"Summary","source_indices":[0],"Memory":"fake"}`} {
		client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { chatReply(w, output) })
		if _, err := client.Summarize(context.Background(), consolidate.SummaryRequest{Partition: testPartition(), MaxOutputTokens: 64, Items: []consolidate.SummaryItem{{Content: "facts", Sources: []memory.SourceRef{{ID: "source"}}}}}); err == nil {
			t.Fatal("invalid summary accepted")
		}
	}
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		chatReply(w, `{"content":"Summary","source_indices":[]}`)
	})
	if _, err := client.Summarize(context.Background(), consolidate.SummaryRequest{Partition: testPartition(), MaxOutputTokens: 4, Items: []consolidate.SummaryItem{{Content: "facts"}}}); !errors.Is(err, memory.ErrInvalid) {
		t.Fatal(err)
	}
}

func TestInvalidModelInputsNeverCallServer(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("invalid request reached server")
		http.Error(w, "unexpected", 500)
	})
	partition := testPartition()
	foreign := memory.MemoryRef{Partition: partition, ID: "foreign"}
	foreign.Partition.Scope.OwnerID = "other"
	cases := []extract.Request{
		{Partition: partition},
		{Partition: partition, Messages: []extract.Message{{Content: " "}}},
		{Partition: partition, Messages: []extract.Message{{Content: "input", Sources: []memory.SourceRef{{Memory: &foreign, Version: 1}}}}},
		{Partition: partition, Messages: []extract.Message{{Content: "input"}}, Existing: []memory.Memory{{Ref: foreign, Version: 1, Content: "foreign"}}},
	}
	for _, req := range cases {
		if _, err := client.Extract(context.Background(), req); err == nil {
			t.Fatal("invalid extraction request accepted")
		}
	}
	if _, err := client.Summarize(context.Background(), consolidate.SummaryRequest{Partition: partition, MaxOutputTokens: 0, Items: []consolidate.SummaryItem{{Content: "input"}}}); err == nil {
		t.Fatal("zero budget accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.Chat(ctx, []Message{{Role: "user", Content: "hello"}}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := client.Extract(ctx, extract.Request{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := client.Summarize(ctx, consolidate.SummaryRequest{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
