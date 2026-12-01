package openai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/consolidate"
	"github.com/solosw/gomemory/embedding"
)

func clientConfig(base string) Config {
	return Config{BaseURL: base, APIKey: "secret-test-key", ChatModel: "chat", EmbeddingModel: "embed", Space: embedding.Space{ID: "revision:cosine:prefix-v1", Dimensions: 2, Metric: embedding.MetricCosine}}
}

func TestEmbedAuthenticationPurposeAndBatchOrder(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "POST" || r.URL.Path != "/custom/v1/embeddings" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer secret-test-key" || r.Header.Get("OpenAI-Organization") != "org" || r.Header.Get("OpenAI-Project") != "project" {
			t.Error("authentication headers missing")
		}
		var body struct {
			Model          string
			Input          []string
			Dimensions     int
			EncodingFormat string `json:"encoding_format"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body.Model != "embed" || body.Dimensions != 2 || body.EncodingFormat != "float" {
			t.Errorf("unexpected body: %+v", body)
		}
		if calls.Load() == 1 {
			if !reflect.DeepEqual(body.Input, []string{"doc:a", "doc:b"}) {
				t.Errorf("document prefix/order lost: %v", body.Input)
			}
			_, _ = io.WriteString(w, `{"data":[{"index":1,"embedding":[0,1]},{"index":0,"embedding":[1,0]}]}`)
		} else {
			if !reflect.DeepEqual(body.Input, []string{"query:a"}) {
				t.Errorf("query prefix lost: %v", body.Input)
			}
			_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1,0]}]}`)
		}
	}))
	defer server.Close()
	cfg := clientConfig(server.URL + "/custom/v1/")
	cfg.Organization = "org"
	cfg.Project = "project"
	cfg.DocumentPrefix = "doc:"
	cfg.QueryPrefix = "query:"
	cfg.SendDimensions = true
	client, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 {
		t.Fatal("constructor made a request")
	}
	result, err := client.Embed(context.Background(), embedding.Request{Space: cfg.Space, Purpose: embedding.PurposeDocument, Texts: []string{"a", "b"}})
	if err != nil || !reflect.DeepEqual(result.Vectors, [][]float32{{1, 0}, {0, 1}}) {
		t.Fatalf("batch misaligned: %+v, %v", result, err)
	}
	_, err = client.Embed(context.Background(), embedding.Request{Space: cfg.Space, Purpose: embedding.PurposeQuery, Texts: []string{"a"}})
	if err != nil {
		t.Fatal(err)
	}
	wrong := cfg.Space
	wrong.ID = "wrong"
	_, err = client.Embed(context.Background(), embedding.Request{Space: wrong, Purpose: embedding.PurposeQuery, Texts: []string{"a"}})
	if !errors.Is(err, memory.ErrInvalid) || calls.Load() != 2 {
		t.Fatalf("space mismatch sent to service: %v, %d", err, calls.Load())
	}
}

func TestEmbedRejectsMalformedBatches(t *testing.T) {
	cases := map[string]string{
		"missing batch":    `{"data":[]}`,
		"missing index":    `{"data":[{"embedding":[1,0]},{"index":1,"embedding":[0,1]}]}`,
		"null index":       `{"data":[{"index":null,"embedding":[1,0]},{"index":1,"embedding":[0,1]}]}`,
		"duplicate":        `{"data":[{"index":0,"embedding":[1,0]},{"index":0,"embedding":[0,1]}]}`,
		"out of range":     `{"data":[{"index":2,"embedding":[1,0]},{"index":1,"embedding":[0,1]}]}`,
		"wrong dimensions": `{"data":[{"index":0,"embedding":[1]},{"index":1,"embedding":[0,1]}]}`,
		"null coordinate":  `{"data":[{"index":0,"embedding":[null,0]},{"index":1,"embedding":[0,1]}]}`,
		"overflow":         `{"data":[{"index":0,"embedding":[1e100,0]},{"index":1,"embedding":[0,1]}]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			client := modelsClient(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, body) })
			_, err := client.Embed(context.Background(), embedding.Request{Space: client.space, Purpose: embedding.PurposeDocument, Texts: []string{"a", "b"}})
			if err == nil {
				t.Fatal("invalid batch accepted")
			}
		})
	}
}

func TestChatCompatibilityModesAndBudget(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if _, ok := body["temperature"]; ok {
			t.Error("temperature unexpectedly forced")
		}
		if _, ok := body["max_completion_tokens"]; ok {
			t.Error("legacy mode used modern token field")
		}
		var limit int
		_ = json.Unmarshal(body["max_tokens"], &limit)
		if limit != 12 {
			t.Errorf("expected smaller configured budget, got %d", limit)
		}
		var format map[string]any
		if err := json.Unmarshal(body["response_format"], &format); err != nil {
			t.Error(err)
		}
		if format["type"] != "json_object" || len(format) != 1 {
			t.Errorf("unexpected compatibility format: %v", format)
		}
		modelsReply(t, w, `{"content":"summary","source_indices":[]}`, 10)
	}))
	defer server.Close()
	cfg := clientConfig(server.URL + "/v1")
	cfg.StructuredOutput = StructuredJSONObject
	cfg.TokenLimitField = TokenLimitLegacy
	cfg.MaxOutputTokens = 12
	client, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.Summarize(context.Background(), consolidate.SummaryRequest{Partition: modelsPartition(), Items: []consolidate.SummaryItem{{Content: "data"}}, MaxOutputTokens: 20})
	if err != nil || result.Content != "summary" {
		t.Fatalf("summary failed: %+v, %v", result, err)
	}
	if calls.Load() != 1 {
		t.Fatal("unexpected retries")
	}
}

func TestChatCopiesTemperatureAndOmitsStructuredFormat(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&body)
		if _, ok := body["response_format"]; ok {
			t.Error("plain Chat requested structured output")
		}
		var temperature float64
		_ = json.Unmarshal(body["temperature"], &temperature)
		var limit int
		_ = json.Unmarshal(body["max_completion_tokens"], &limit)
		if temperature != 0 || limit != 50 {
			t.Errorf("configuration mutated: temperature=%v limit=%d", temperature, limit)
		}
		modelsReply(t, w, "answer", 3)
	}))
	defer server.Close()
	temperature := 0.0
	cfg := clientConfig(server.URL + "/v1")
	cfg.Temperature = &temperature
	cfg.MaxOutputTokens = 50
	client, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	temperature = 1.0
	answer, err := client.Chat(context.Background(), []Message{{Role: "user", Content: "question"}})
	if err != nil || answer != "answer" {
		t.Fatalf("chat: %q, %v", answer, err)
	}
}

func TestChatRejectsIncompleteRefusedAndOverBudget(t *testing.T) {
	cases := map[string]string{
		"no choices":     `{"choices":[]}`,
		"truncated":      `{"choices":[{"index":0,"message":{"role":"assistant","content":"partial"},"finish_reason":"length"}]}`,
		"refused":        `{"choices":[{"index":0,"message":{"role":"assistant","content":"refusal","refusal":"denied"},"finish_reason":"stop"}]}`,
		"tools":          `{"choices":[{"index":0,"message":{"role":"assistant","content":null},"finish_reason":"tool_calls"}]}`,
		"over budget":    `{"choices":[{"index":0,"message":{"role":"assistant","content":"answer"},"finish_reason":"stop"}],"usage":{"completion_tokens":11}}`,
		"negative usage": `{"choices":[{"index":0,"message":{"role":"assistant","content":"answer"},"finish_reason":"stop"}],"usage":{"completion_tokens":-1}}`,
		"null document":  `null`,
		"trailing json":  `{"choices":[]} {}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, body) }))
			defer server.Close()
			cfg := clientConfig(server.URL)
			cfg.MaxOutputTokens = 10
			client, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = client.Chat(context.Background(), []Message{{Role: "user", Content: "question"}}); err == nil {
				t.Fatal("invalid chat accepted")
			}
		})
	}
}

func TestHTTPFailuresDoNotRetryOrExposeContent(t *testing.T) {
	for _, status := range []int{200, 401, 429, 503} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var calls atomic.Int32
			client := modelsClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("X-Request-ID", "request-1")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"error":{"message":"secret-test-key private input","type":"rate_limit_error","code":"rate_limit_exceeded"}}`)
			})
			_, err := client.Chat(context.Background(), []Message{{Role: "user", Content: "private input"}})
			var failure *HTTPError
			if !errors.As(err, &failure) || failure.StatusCode != status || failure.Code != "rate_limit_exceeded" || failure.RequestID != "request-1" {
				t.Fatalf("wrong failure: %+v, %v", failure, err)
			}
			if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "private input") || calls.Load() != 1 {
				t.Fatalf("failure leaked content or retried: %v", err)
			}
		})
	}
}

func TestRedirectIsNotFollowedAndCallerClientIsUnchanged(t *testing.T) {
	var targetCalls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { targetCalls.Add(1) }))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	caller := source.Client()
	cfg := clientConfig(source.URL)
	cfg.HTTPClient = caller
	client, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Chat(context.Background(), []Message{{Role: "user", Content: "private input"}})
	var failure *HTTPError
	if !errors.As(err, &failure) || failure.StatusCode != 307 || targetCalls.Load() != 0 || caller.CheckRedirect != nil {
		t.Fatalf("redirect policy failed: %v", err)
	}
}

func TestCancellationAndTimeout(t *testing.T) {
	var calls atomic.Int32
	client := modelsClient(t, func(w http.ResponseWriter, r *http.Request) { calls.Add(1); modelsReply(t, w, "answer", 1) })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.Chat(ctx, []Message{{Role: "user", Content: "question"}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel error: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatal("canceled request reached service")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
		}
	}))
	defer server.Close()
	cfg := clientConfig(server.URL)
	cfg.HTTPClient = &http.Client{Timeout: 20 * time.Millisecond}
	client, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Chat(context.Background(), []Message{{Role: "user", Content: "question"}})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout lost: %v", err)
	}
}

func TestNewRejectsInvalidConfiguration(t *testing.T) {
	cases := map[string]func(*Config){
		"URL query":           func(c *Config) { c.BaseURL = "https://example.test/v1?key=secret" },
		"URL credentials":     func(c *Config) { c.BaseURL = "https://user:secret@example.test/v1" },
		"header newline":      func(c *Config) { c.APIKey = "key\nheader" },
		"unknown format":      func(c *Config) { c.StructuredOutput = "automatic" },
		"unknown token field": func(c *Config) { c.TokenLimitField = "tokens" },
		"temperature nan":     func(c *Config) { value := math.NaN(); c.Temperature = &value },
		"negative budget":     func(c *Config) { c.MaxOutputTokens = -1 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := clientConfig("")
			mutate(&cfg)
			if _, err := New(cfg); !errors.Is(err, memory.ErrInvalid) {
				t.Fatalf("invalid config accepted: %v", err)
			}
		})
	}
}
