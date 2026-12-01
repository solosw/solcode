package retrieve

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/adapters/inmemory"
	"github.com/solosw/gomemory/rank"
)

type retrieverFunc func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error)

func (f retrieverFunc) Retrieve(ctx context.Context, req memory.RetrieveRequest) ([]memory.Candidate, error) {
	return f(ctx, req)
}

func candidate(id string, score float64) memory.Candidate {
	return memory.Candidate{Memory: record(id, id, id), RawScore: score}
}

func request(limit int) memory.RetrieveRequest {
	return memory.RetrieveRequest{Query: memory.Query{Scope: partition().Scope, Text: "apple", Limit: limit}, Layer: partition().Layer}
}

func fusion(t *testing.T, vector, lexical retrieverFunc, candidates int) memory.Retriever {
	t.Helper()
	fuser, _ := rank.NewRRF(rank.RRFConfig{})
	h, err := NewHybrid(HybridConfig{Vector: vector, Text: lexical, Fuser: fuser, CandidateLimit: candidates})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestRRFDuplicatesPromotedAndLimitOnlyAfterFusion(t *testing.T) {
	a, b, x := candidate("a", 1e200), candidate("b", -1e200), candidate("x", 0.001)
	x.Memory.Attributes = map[string]json.RawMessage{"n": json.RawMessage("1")}
	vectorInput := []memory.Candidate{a, a, x}
	lexicalInput := []memory.Candidate{b, x}
	calls := 0
	path := func(values []memory.Candidate) retrieverFunc {
		return func(_ context.Context, req memory.RetrieveRequest) ([]memory.Candidate, error) {
			calls++
			if req.Scope != partition().Scope || req.Layer != partition().Layer || req.Text != "apple" || req.Limit != 3 {
				t.Fatalf("channel query changed: %+v", req)
			}
			return values, nil
		}
	}
	h := fusion(t, path(vectorInput), path(lexicalInput), 3)
	results, err := h.Retrieve(context.Background(), request(1))
	if err != nil || calls != 2 || len(results) != 1 || results[0].Memory.Ref.ID != "x" || results[0].Channel != "hybrid-rrf" || math.Abs(results[0].RawScore-2.0/62) > 1e-15 {
		t.Fatalf("limit/dedup/RRF formula wrong: %+v %v calls=%d", results, err, calls)
	}
	results[0].Memory.Attributes["n"][0] = '2'
	results[0].Memory.Sources[0].ID = "changed"
	if string(x.Memory.Attributes["n"]) != "1" || x.Memory.Sources[0].ID != "x" {
		t.Fatal("returned snapshot aliases channel data")
	}
	// Raw scores change by huge magnitudes and signs without changing RRF.
	vectorInput[0].RawScore, vectorInput[1].RawScore, vectorInput[2].RawScore = -1e300, -1e300, 1e300
	lexicalInput[0].RawScore, lexicalInput[1].RawScore = 1e300, -1e300
	second, err := h.Retrieve(context.Background(), request(1))
	if err != nil || len(second) != 1 || second[0].Memory.Ref.ID != "x" || second[0].RawScore != 2.0/62 {
		t.Fatalf("raw scores affected rank fusion: %+v %v", second, err)
	}
}

func TestRRFStableTiesErrorsAndExactScope(t *testing.T) {
	causeV, causeL := errors.New("vector unavailable in part"), errors.New("lexical unavailable in part")
	a, b := candidate("z-random", 1), candidate("a-random", 100)
	a.Memory.Sources[0].ID, b.Memory.Sources[0].ID = "A", "B"
	foreign := candidate("foreign", 500)
	foreign.Memory.Ref.Partition.Scope.OwnerID = "other"
	layer := candidate("layer", 500)
	layer.Memory.Ref.Partition.Layer = "other"
	h := fusion(t, func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) {
		return []memory.Candidate{foreign, a}, causeV
	}, func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) {
		return []memory.Candidate{layer, b}, causeL
	}, 10)
	result, err := h.Retrieve(context.Background(), request(2))
	if len(result) != 2 || result[0].Memory.Ref != a.Memory.Ref || result[1].Memory.Ref != b.Memory.Ref || !errors.Is(err, memory.ErrInvalid) || !errors.Is(err, causeV) || !errors.Is(err, causeL) {
		t.Fatalf("scope/tie/error behavior wrong: %+v %v", result, err)
	}
	if result[0].RawScore != 1.0/61 || result[1].RawScore != 1.0/61 {
		t.Fatalf("invalid foreign rows affected ranks: %+v", result)
	}
}

func TestRRFRejectsConflictingVersionsAndContentInsteadOfMerging(t *testing.T) {
	for _, mutate := range []func(*memory.Memory){
		func(m *memory.Memory) { m.Version++ },
		func(m *memory.Memory) { m.Content = "different body at same version" },
	} {
		x, y := candidate("x", 1), candidate("y", 1)
		conflicting := x
		conflicting.Memory = x.Memory.Clone()
		mutate(&conflicting.Memory)
		h := fusion(t, func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) {
			return []memory.Candidate{x, y}, nil
		}, func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) {
			return []memory.Candidate{conflicting, x}, nil
		}, 10)
		result, err := h.Retrieve(context.Background(), request(2))
		if !errors.Is(err, memory.ErrInvalid) || len(result) != 1 || result[0].Memory.Ref.ID != "y" {
			t.Fatalf("conflicting snapshot silently fused: %+v %v", result, err)
		}
	}
}

func TestRRFVisibilityAndFiniteScores(t *testing.T) {
	good := candidate("good", 1)
	expired, inactive, invalidVersion, notFinite := candidate("expired", 1), candidate("inactive", 1), candidate("zero", 1), candidate("nan", math.NaN())
	past := time.Now().Add(-time.Hour)
	expired.Memory.ExpiresAt = &past
	inactive.Memory.Status = memory.StatusSuperseded
	invalidVersion.Memory.Version = 0
	h := fusion(t, func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) {
		return []memory.Candidate{expired, inactive, invalidVersion, notFinite, good}, nil
	}, func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) { return nil, nil }, 10)
	result, err := h.Retrieve(context.Background(), request(2))
	if !errors.Is(err, memory.ErrInvalid) || len(result) != 1 || !reflect.DeepEqual(result[0].Memory, good.Memory) {
		t.Fatalf("invalid candidate escaped filtering: %+v %v", result, err)
	}
}

func TestBM25TextAdapterAndFusionUseIndependentAPIs(t *testing.T) {
	ctx := context.Background()
	records := inmemory.New()
	alpha := record("alpha", "D1:1", "apple pear")
	beta := record("beta", "D1:2", "apple apple")
	for _, document := range []memory.Memory{alpha, beta} {
		if _, err := records.Create(ctx, document); err != nil {
			t.Fatal(err)
		}
	}
	index, err := NewBM25(BM25Config{Repository: records})
	if err != nil {
		t.Fatal(err)
	}
	lexical, err := NewText(TextConfig{Index: index, Reader: records})
	if err != nil {
		t.Fatal(err)
	}
	vector := retrieverFunc(func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) {
		return []memory.Candidate{{Memory: alpha.Clone(), Channel: "vector", RawScore: 0.9}}, nil
	})
	fuser, _ := rank.NewRRF(rank.RRFConfig{})
	h, err := NewHybrid(HybridConfig{Vector: vector, Text: lexical, Fuser: fuser, CandidateLimit: 10})
	if err != nil {
		t.Fatal(err)
	}
	result, err := h.Retrieve(ctx, request(2))
	if err != nil || len(result) != 2 || result[0].Memory.Ref != alpha.Ref || result[1].Memory.Ref != beta.Ref || math.Abs(result[0].RawScore-(1.0/61+1.0/62)) > 1e-15 {
		t.Fatalf("independent BM25/Text/RRF composition failed: %+v %v", result, err)
	}
}
func TestHybridReranksFusionPoolBeforeFinalLimit(t *testing.T) {
	a, b, c := candidate("a", 100), candidate("b", 10), candidate("c", 1)
	fuser, _ := rank.NewRRF(rank.RRFConfig{})
	path := func(items ...memory.Candidate) retrieverFunc {
		return func(_ context.Context, req memory.RetrieveRequest) ([]memory.Candidate, error) {
			if req.Limit != 50 {
				t.Fatalf("per-channel budget=%d", req.Limit)
			}
			return items, nil
		}
	}
	calls := 0
	reranker := rank.RerankerFunc(func(_ context.Context, req rank.RerankRequest) (rank.RerankResult, error) {
		calls++
		if req.Limit != 1 || req.Query.Limit != 1 || len(req.Candidates) != 3 {
			t.Fatalf("fusion prematurely truncated: %+v", req)
		}
		for _, item := range req.Candidates {
			if item.Memory.Ref.ID == "c" {
				return rank.RerankResult{Candidates: []rank.RankedCandidate{{Candidate: item, Score: 10}}}, nil
			}
		}
		t.Fatal("lexical-only candidate missing")
		return rank.RerankResult{}, nil
	})
	h, err := NewHybrid(HybridConfig{Vector: path(a, b), Text: path(a, c), Fuser: fuser, Reranker: reranker, CandidateLimit: 50, FusionLimit: 50})
	if err != nil {
		t.Fatal(err)
	}
	out, err := h.Retrieve(context.Background(), request(1))
	if err != nil || len(out) != 1 || out[0].Memory.Ref.ID != "c" || out[0].Channel != "hybrid-rerank" || calls != 1 {
		t.Fatalf("rerank order: %+v %v", out, err)
	}
}
func TestHybridValidatesPluginsAndPreservesPartialErrors(t *testing.T) {
	original := candidate("a", 1)
	original.Memory.Attributes = map[string]json.RawMessage{"key": json.RawMessage("1")}
	cause := errors.New("backend partial")
	path := retrieverFunc(func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) {
		return []memory.Candidate{original}, cause
	})
	fuser, _ := rank.NewRRF(rank.RRFConfig{})
	for name, mutate := range map[string]func(*rank.RankedCandidate){
		"reference": func(r *rank.RankedCandidate) { r.Candidate.Memory.Ref.ID = "forged" },
		"content":   func(r *rank.RankedCandidate) { r.Candidate.Memory.Content = "forged" },
		"nan":       func(r *rank.RankedCandidate) { r.Score = math.NaN() },
	} {
		t.Run(name, func(t *testing.T) {
			malicious := rank.RerankerFunc(func(_ context.Context, req rank.RerankRequest) (rank.RerankResult, error) {
				item := rank.RankedCandidate{Candidate: req.Candidates[0], Score: 1}
				mutate(&item)
				item.Candidate.Memory.Attributes["key"][0] = '2'
				return rank.RerankResult{Candidates: []rank.RankedCandidate{item}}, nil
			})
			h, _ := NewHybrid(HybridConfig{Vector: path, Text: path, Fuser: fuser, Reranker: malicious})
			out, err := h.Retrieve(context.Background(), request(1))
			if len(out) != 0 || !errors.Is(err, memory.ErrInvalid) || !errors.Is(err, cause) {
				t.Fatalf("plugin forged result: %+v %v", out, err)
			}
			if string(original.Memory.Attributes["key"]) != "1" {
				t.Fatal("plugin mutated caller-owned input")
			}
		})
	}
	rerankCause := errors.New("rerank partial")
	reranker := rank.RerankerFunc(func(_ context.Context, req rank.RerankRequest) (rank.RerankResult, error) {
		return rank.RerankResult{Candidates: []rank.RankedCandidate{{Candidate: req.Candidates[0], Score: 1}}}, rerankCause
	})
	h, _ := NewHybrid(HybridConfig{Vector: path, Text: path, Fuser: fuser, Reranker: reranker})
	out, err := h.Retrieve(context.Background(), request(1))
	if len(out) != 1 || !errors.Is(err, cause) || !errors.Is(err, rerankCause) {
		t.Fatalf("partial results lost: %+v %v", out, err)
	}
	for _, cfg := range []HybridConfig{{}, {Vector: path, Text: path, Fuser: fuser, CandidateLimit: -1}, {Vector: path, Text: path, Fuser: fuser, FusionLimit: -1}} {
		if _, err := NewHybrid(cfg); !errors.Is(err, memory.ErrInvalid) {
			t.Fatalf("invalid config accepted: %+v", cfg)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.Retrieve(ctx, request(1)); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel lost: %v", err)
	}
	for _, text := range []string{"", " "} {
		q := request(1)
		q.Text = text
		if _, err := h.Retrieve(context.Background(), q); !errors.Is(err, memory.ErrInvalid) {
			t.Fatal("empty query accepted")
		}
	}
}

func TestHybridCancellationPreservesCompletedUnfusedCandidates(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cause := errors.New("vector partial")
	a := candidate("a", .9)
	a.Memory.Attributes = map[string]json.RawMessage{"key": json.RawMessage("1")}
	foreign := candidate("foreign", 100)
	foreign.Memory.Ref.Partition.Scope.OwnerID = "other"
	expired := candidate("expired", 100)
	past := time.Now().Add(-time.Hour)
	expired.Memory.ExpiresAt = &past
	vector := retrieverFunc(func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) {
		cancel()
		return []memory.Candidate{foreign, expired, a, a, candidate("b", .7)}, cause
	})
	next := retrieverFunc(func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) {
		t.Fatal("cancelled request reached another retriever")
		return nil, nil
	})
	fuser := rank.FuserFunc(func(context.Context, rank.FusionRequest) (rank.FusionResult, error) {
		t.Fatal("cancelled request reached fuser")
		return rank.FusionResult{}, nil
	})
	reranker := rank.RerankerFunc(func(context.Context, rank.RerankRequest) (rank.RerankResult, error) {
		t.Fatal("cancelled request reached reranker")
		return rank.RerankResult{}, nil
	})
	h, err := NewHybrid(HybridConfig{Vector: vector, Text: next, Fuser: fuser, Reranker: reranker, CandidateLimit: 10})
	if err != nil {
		t.Fatal(err)
	}
	result, err := h.Retrieve(ctx, request(1))
	if len(result) != 1 || !errors.Is(err, context.Canceled) || !errors.Is(err, cause) || !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("partial/error lost: %+v %v", result, err)
	}
	if result[0].Memory.Ref != a.Memory.Ref || result[0].RawScore != a.RawScore || result[0].Channel != "hybrid-unfused:vector" {
		t.Fatalf("unfused partial misrepresented: %+v", result)
	}
	result[0].Memory.Attributes["key"][0] = '2'
	if string(a.Memory.Attributes["key"]) != "1" {
		t.Fatal("partial aliases completed-channel data")
	}
}

func TestHybridCancellationAfterBothChannelsRemovesConflictingSnapshots(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	a, b, c := candidate("a", .9), candidate("b", .8), candidate("c", 9)
	conflict := a
	conflict.Memory = a.Memory.Clone()
	conflict.Memory.Version++
	vector := retrieverFunc(func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) {
		return []memory.Candidate{a, b}, nil
	})
	text := retrieverFunc(func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) {
		cancel()
		return []memory.Candidate{conflict, c}, nil
	})
	fuser := rank.FuserFunc(func(context.Context, rank.FusionRequest) (rank.FusionResult, error) {
		t.Fatal("cancel reached fuser")
		return rank.FusionResult{}, nil
	})
	h, _ := NewHybrid(HybridConfig{Vector: vector, Text: text, Fuser: fuser})
	result, err := h.Retrieve(ctx, request(10))
	if len(result) != 2 || !errors.Is(err, context.Canceled) || !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("conflicting cancelled partials: %+v %v", result, err)
	}
	if result[0].Memory.Ref != b.Memory.Ref || result[0].Channel != "hybrid-unfused:vector" || result[1].Memory.Ref != c.Memory.Ref || result[1].Channel != "hybrid-unfused:text" {
		t.Fatalf("partial ordering/labels: %+v", result)
	}
}
