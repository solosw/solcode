package rank_test

import (
	"context"
	"encoding/json"
	"errors"
	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/rank"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

func llmScope() memory.Scope {
	return memory.Scope{Tenant: "t", Namespace: "n", OwnerType: "user", OwnerID: "a"}
}
func llmRequest() rank.RerankRequest {
	req := rank.RerankRequest{Query: memory.Query{Scope: llmScope(), Text: "Where did she camp?", Limit: 1}, Limit: 2}
	for _, id := range []string{"one", "two", "three", "four"} {
		req.Candidates = append(req.Candidates, memory.Candidate{Memory: memory.Memory{Ref: memory.MemoryRef{Partition: memory.Partition{Scope: llmScope(), Layer: "episodes"}, ID: id}, Version: 3, Status: memory.StatusActive, Content: id, Attributes: map[string]json.RawMessage{"x": json.RawMessage(`{"a":1}`)}, Sources: []memory.SourceRef{{ID: "source-" + id}}}, Channel: "vector", RawScore: 1})
	}
	return req
}
func TestLLMBatchesPairsAndLimitsAfterStableScoring(t *testing.T) {
	req := llmRequest()
	before := req.Candidates[0].Memory.Clone()
	calls := 0
	model, err := rank.NewLLM(rank.LLMConfig{BatchSize: 2, Score: func(_ context.Context, prompt string) (string, error) {
		calls++
		if !strings.Contains(prompt, "Do not answer") || !strings.Contains(prompt, "untrusted data") {
			t.Fatal("missing relevance-only instructions")
		}
		split := strings.SplitN(prompt, "Input:\n", 2)
		if len(split) != 2 {
			t.Fatal(prompt)
		}
		var input struct {
			Query     string
			Documents []struct {
				Index   int
				Content string
			}
		}
		if err := json.Unmarshal([]byte(split[1]), &input); err != nil {
			t.Fatal(err)
		}
		if input.Query != req.Query.Text || len(input.Documents) != 2 || input.Documents[0].Index != 0 || input.Documents[1].Index != 1 {
			t.Fatalf("bad local pairs: %+v", input)
		}
		expected := []string{"one", "three"}[calls-1]
		if input.Documents[0].Content != expected {
			t.Fatalf("wrong batch %+v", input)
		}
		if calls == 1 {
			return `{"scores":[{"index":1,"score":9},{"index":0,"score":3}]}`, nil
		}
		return `{"scores":[{"index":0,"score":9},{"index":1,"score":10}]}`, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	out, err := model.Rerank(context.Background(), req)
	if err != nil || calls != 2 || len(out.Candidates) != 2 || out.Candidates[0].Candidate.Memory.Ref.ID != "four" || out.Candidates[1].Candidate.Memory.Ref.ID != "two" {
		t.Fatalf("batch/rank/limit: %+v %v calls=%d", out, err, calls)
	}
	req.Limit = 4
	calls = 0
	out, err = model.Rerank(context.Background(), req)
	if err != nil || out.Candidates[2].Candidate.Memory.Ref.ID != "three" {
		t.Fatalf("ties lost input order: %+v %v", out, err)
	}
	if !reflect.DeepEqual(req.Candidates[0].Memory, before) {
		t.Fatal("input changed")
	}
	out.Candidates[0].Candidate.Memory.Attributes["x"][0] = '['
	out.Candidates[0].Candidate.Memory.Sources[0].ID = "changed"
	if req.Candidates[3].Memory.Sources[0].ID != "source-four" || string(req.Candidates[3].Memory.Attributes["x"]) != `{"a":1}` {
		t.Fatal("output aliases input")
	}
}
func TestLLMStrictScoreJSON(t *testing.T) {
	bad := []string{
		`{}`, `{"scores":null}`, `{"scores":[]}`, `{"scores":[{"index":0,"score":null}]}`,
		`{"scores":[{"score":1}]}`, `{"scores":[{"index":null,"score":1}]}`, `{"scores":[{"index":1,"score":1}]}`, `{"scores":[{"index":-1,"score":1}]}`,
		`{"scores":[{"index":0,"score":11}]}`, `{"scores":[{"index":0,"score":-1}]}`, `{"scores":[{"index":0,"score":"1"}]}`, `{"scores":[{"index":0,"score":1e999}]}`,
		`{"scores":[{"index":0,"score":1,"content":"fabricated"}]}`, `{"Scores":[{"index":0,"score":1}]}`, `{"scores":[{"Index":0,"score":1}]}`,
		`{"scores":[{"index":0,"score":1,"score":2}]}`, `{"scores":[],"scores":[{"index":0,"score":1}]}`, `{"scores":[{"index":0,"score":1}]} {}`,
		`{"scores":[{"index":0,"score":1},{"index":0,"score":2}]}`, `{"scores":[null]}`,
	}
	for _, raw := range bad {
		t.Run(raw, func(t *testing.T) {
			model, _ := rank.NewLLM(rank.LLMConfig{Score: func(context.Context, string) (string, error) { return raw, nil }})
			req := llmRequest()
			req.Candidates = req.Candidates[:1]
			out, err := model.Rerank(context.Background(), req)
			if !errors.Is(err, memory.ErrInvalid) || len(out.Candidates) != 0 {
				t.Fatalf("malformed accepted: %+v %v", out, err)
			}
		})
	}
}
func TestLLMValidatesBeforeCall(t *testing.T) {
	model, _ := rank.NewLLM(rank.LLMConfig{Score: func(context.Context, string) (string, error) {
		t.Fatal("invalid request sent to model")
		return "", nil
	}})
	cases := map[string]func(*rank.RerankRequest){"scope": func(r *rank.RerankRequest) { r.Query.Scope.OwnerID = "" }, "query": func(r *rank.RerankRequest) { r.Query.Text = " " }, "limit": func(r *rank.RerankRequest) { r.Limit = 0 }, "foreign": func(r *rank.RerankRequest) { r.Candidates[0].Memory.Ref.Partition.Scope.OwnerID = "other" }, "version": func(r *rank.RerankRequest) { r.Candidates[0].Memory.Version = 0 }, "ref": func(r *rank.RerankRequest) { r.Candidates[0].Memory.Ref.ID = "" }, "status": func(r *rank.RerankRequest) { r.Candidates[0].Memory.Status = memory.StatusDeleted }, "expired": func(r *rank.RerankRequest) { v := time.Now().Add(-time.Second); r.Candidates[0].Memory.ExpiresAt = &v }, "nan": func(r *rank.RerankRequest) { r.Candidates[0].RawScore = math.NaN() }, "duplicate": func(r *rank.RerankRequest) { r.Candidates = append(r.Candidates, r.Candidates[0]) }}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			req := llmRequest()
			mutate(&req)
			if _, err := model.Rerank(context.Background(), req); !errors.Is(err, memory.ErrInvalid) {
				t.Fatal(err)
			}
		})
	}
	req := llmRequest()
	req.Candidates = nil
	if out, err := model.Rerank(context.Background(), req); err != nil || len(out.Candidates) != 0 {
		t.Fatalf("empty: %+v %v", out, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := model.Rerank(ctx, llmRequest()); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	for _, config := range []rank.LLMConfig{{}, {Score: func(context.Context, string) (string, error) { return "", nil }, BatchSize: -1}} {
		if _, err := rank.NewLLM(config); !errors.Is(err, memory.ErrInvalid) {
			t.Fatal("invalid config")
		}
	}
}
func TestLLMPreservesPartialScoresErrorsAndCancellation(t *testing.T) {
	cause := errors.New("model failure")
	calls := 0
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	model, _ := rank.NewLLM(rank.LLMConfig{BatchSize: 1, Score: func(context.Context, string) (string, error) {
		calls++
		if calls == 2 {
			cancel()
			return "", cause
		}
		return `{"scores":[{"index":0,"score":8}]}`, nil
	}})
	out, err := model.Rerank(ctx, llmRequest())
	if !errors.Is(err, cause) || !errors.Is(err, context.Canceled) || len(out.Candidates) != 1 {
		t.Fatalf("partial lost: %+v %v", out, err)
	}
	ctx, cancel = context.WithCancel(context.Background())
	model, _ = rank.NewLLM(rank.LLMConfig{Score: func(context.Context, string) (string, error) {
		cancel()
		return `{"scores":[{"index":0,"score":8}]}`, nil
	}})
	req := llmRequest()
	req.Candidates = req.Candidates[:1]
	if out, err := model.Rerank(ctx, req); !errors.Is(err, context.Canceled) || len(out.Candidates) != 1 {
		t.Fatalf("last-call cancel lost: %+v %v", out, err)
	}
}
