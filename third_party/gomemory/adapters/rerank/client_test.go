package rerank_test

import (
	"context"
	"encoding/json"
	"errors"
	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/adapters/rerank"
	"github.com/solosw/gomemory/rank"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func request() rank.RerankRequest {
	scope := memory.Scope{Tenant: "t", Namespace: "n", OwnerType: "user", OwnerID: "a"}
	req := rank.RerankRequest{Query: memory.Query{Scope: scope, Text: "query"}, Limit: 2}
	for _, id := range []string{"one", "two", "three"} {
		req.Candidates = append(req.Candidates, memory.Candidate{Memory: memory.Memory{Ref: memory.MemoryRef{Partition: memory.Partition{Scope: scope, Layer: "episodes"}, ID: id}, Version: 1, Status: memory.StatusActive, Content: id, Attributes: map[string]json.RawMessage{"key": json.RawMessage("1")}, Sources: []memory.SourceRef{{ID: "source-" + id}}}, RawScore: 1})
	}
	return req
}
func client(t *testing.T, handler http.HandlerFunc) *rerank.Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c, err := rerank.New(rerank.Config{BaseURL: server.URL, Model: "bge"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}
func TestCrossEncoderSendsPairsAndPreservesSnapshots(t *testing.T) {
	req := request()
	calls := 0
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != "POST" || r.URL.Path != "/rerank" || r.Header.Get("Content-Type") != "application/json" {
			t.Error("bad protocol")
		}
		var payload struct {
			Model, Query string
			Documents    []string
			TopN         int `json:"top_n"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if payload.Model != "bge" || payload.Query != "query" || payload.TopN != 3 || strings.Join(payload.Documents, ",") != "one,two,three" {
			t.Errorf("truncated before scoring: %+v", payload)
		}
		io.WriteString(w, `{"results":[{"index":2,"score":4},{"index":1,"score":4},{"index":0,"score":-3}]}`)
	})
	out, err := c.Rerank(context.Background(), req)
	if err != nil || calls != 1 || len(out.Candidates) != 2 || out.Candidates[0].Candidate.Memory.Ref.ID != "two" || out.Candidates[1].Candidate.Memory.Ref.ID != "three" {
		t.Fatalf("sort/limit/tie: %+v %v", out, err)
	}
	out.Candidates[0].Candidate.Memory.Attributes["key"][0] = '2'
	out.Candidates[0].Candidate.Memory.Sources[0].ID = "changed"
	if string(req.Candidates[1].Memory.Attributes["key"]) != "1" || req.Candidates[1].Memory.Sources[0].ID != "source-two" {
		t.Fatal("shared mutable snapshot")
	}
}
func TestCrossEncoderScoresDerivedChainsInInputOrder(t *testing.T) {
	documents := []string{"target fact\nSupporting chain: source -> bridge", "another complete chain"}
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Documents []string
			TopN      int `json:"top_n"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if len(payload.Documents) != 2 || payload.Documents[0] != documents[0] || payload.TopN != 2 {
			t.Fatal("derived chains were changed or truncated")
		}
		io.WriteString(w, `{"results":[{"index":1,"score":4},{"index":0,"score":-3}]}`)
	})
	scores, err := c.Score(context.Background(), "original question", documents)
	if err != nil || len(scores) != 2 || scores[0] != -3 || scores[1] != 4 {
		t.Fatalf("input score order changed: %v %v", scores, err)
	}
}

func TestCrossEncoderRejectsMalformedScores(t *testing.T) {
	bad := []string{`{}`, `{"results":null}`, `{"results":[]}`, `{"results":[{"index":0,"score":null}]}`, `{"results":[{"index":null,"score":1}]}`, `{"results":[{"index":0,"score":"2"}]}`, `{"results":[{"index":1,"score":2}]}`, `{"results":[{"index":-1,"score":2}]}`, `{"results":[{"index":0,"score":1e999}]}`, `{"results":[{"index":0,"score":1,"text":"replacement"}]}`, `{"Results":[{"index":0,"score":1}]}`, `{"results":[{"index":0,"Score":1}]}`, `{"results":[{"index":0,"score":1,"score":2}]}`, `{"results":[],"results":[{"index":0,"score":1}]}`, `{"results":[{"index":0,"score":1}]} {}`, `{"results":[{"index":0,"score":1},{"index":0,"score":1}]}`, `{"results":[null]}`}
	for _, raw := range bad {
		t.Run(raw, func(t *testing.T) {
			c := client(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, raw) })
			req := request()
			req.Candidates = req.Candidates[:1]
			out, err := c.Rerank(context.Background(), req)
			if !errors.Is(err, memory.ErrInvalid) || len(out.Candidates) != 0 {
				t.Fatalf("malformed accepted: %+v %v", out, err)
			}
		})
	}
}
func TestCrossEncoderValidatesBeforeSending(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, r *http.Request) { t.Error("invalid query reached server") })
	cases := map[string]func(*rank.RerankRequest){"scope": func(r *rank.RerankRequest) { r.Query.Scope.OwnerID = "" }, "query": func(r *rank.RerankRequest) { r.Query.Text = " " }, "limit": func(r *rank.RerankRequest) { r.Limit = 0 }, "foreign": func(r *rank.RerankRequest) { r.Candidates[0].Memory.Ref.Partition.Scope.OwnerID = "b" }, "version": func(r *rank.RerankRequest) { r.Candidates[0].Memory.Version = 0 }, "expired": func(r *rank.RerankRequest) { v := time.Now().Add(-time.Second); r.Candidates[0].Memory.ExpiresAt = &v }, "deleted": func(r *rank.RerankRequest) { r.Candidates[0].Memory.Status = memory.StatusDeleted }, "nan": func(r *rank.RerankRequest) { r.Candidates[0].RawScore = math.NaN() }, "duplicate": func(r *rank.RerankRequest) { r.Candidates = append(r.Candidates, r.Candidates[0]) }, "body limit": func(r *rank.RerankRequest) { r.Candidates[0].Memory.Content = strings.Repeat("x", 8<<20) }}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			req := request()
			mutate(&req)
			if _, err := c.Rerank(context.Background(), req); !errors.Is(err, memory.ErrInvalid) {
				t.Fatal(err)
			}
		})
	}
	req := request()
	req.Candidates = nil
	if _, err := c.Rerank(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	for _, cfg := range []rerank.Config{{}, {Model: "bge", BaseURL: "file:///tmp/model"}, {Model: "bge", BaseURL: "http://user:password@localhost"}, {Model: "bge", BaseURL: "http://localhost?secret=value"}} {
		if _, err := rerank.New(cfg); !errors.Is(err, memory.ErrInvalid) {
			t.Fatalf("invalid config accepted: %+v", cfg)
		}
	}
}
func TestCrossEncoderHTTPFailureLimitsAndCancellation(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		io.WriteString(w, "private query data")
	})
	if _, err := c.Rerank(context.Background(), request()); err == nil || strings.Contains(err.Error(), "private") {
		t.Fatalf("unsafe status error: %v", err)
	}
	c = client(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, strings.Repeat("x", (8<<20)+1)) })
	if _, err := c.Rerank(context.Background(), request()); !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("large response: %v", err)
	}
	targetCalls := 0
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { targetCalls++ }))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer origin.Close()
	supplied := &http.Client{Timeout: time.Second}
	c, err := rerank.New(rerank.Config{BaseURL: origin.URL, Model: "bge", HTTPClient: supplied})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Rerank(context.Background(), request()); err == nil || targetCalls != 0 || supplied.CheckRedirect != nil {
		t.Fatalf("redirect/client ownership: %v calls=%d", err, targetCalls)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(entered); <-release }))
	defer server.Close()
	c, _ = rerank.New(rerank.Config{BaseURL: server.URL, Model: "bge"})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := c.Rerank(ctx, request()); done <- err }()
	<-entered
	cancel()
	err = <-done
	close(release)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel not retained: %v", err)
	}
}
