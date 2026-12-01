package rank

import (
	"context"
	"encoding/json"
	"errors"
	memory "github.com/solosw/gomemory"
	"math"
	"testing"
)

func rrfScope() memory.Scope {
	return memory.Scope{Tenant: "t", Namespace: "n", OwnerType: "user", OwnerID: "a"}
}
func rrfCandidate(id string) memory.Candidate {
	return memory.Candidate{Memory: memory.Memory{Ref: memory.MemoryRef{Partition: memory.Partition{Scope: rrfScope(), Layer: "facts"}, ID: id}, Version: 1, Status: memory.StatusActive, Content: id, Sources: []memory.SourceRef{{ID: id}}}, RawScore: 1}
}
func TestRRFFormulaWeightsCopiesAndConflicts(t *testing.T) {
	weights := map[string]float64{"vector": 2, "text": 1}
	f, err := NewRRF(RRFConfig{Weights: weights})
	if err != nil {
		t.Fatal(err)
	}
	weights["text"] = 1000
	a, b, x := rrfCandidate("a"), rrfCandidate("b"), rrfCandidate("x")
	x.Memory.Attributes = map[string]json.RawMessage{"key": json.RawMessage("1")}
	req := FusionRequest{Scope: rrfScope(), Limit: 2, Channels: []Channel{{Name: "vector", Candidates: []memory.Candidate{a, a, x}}, {Name: "text", Candidates: []memory.Candidate{b, x}}}}
	out, err := f.Fuse(context.Background(), req)
	if err != nil || len(out.Candidates) != 2 || out.Candidates[0].Candidate.Memory.Ref.ID != "x" || out.Candidates[0].Score != 3.0/62 || out.Candidates[1].Candidate.Memory.Ref.ID != "a" || out.Candidates[1].Score != 2.0/61 {
		t.Fatalf("weights/ranks: %+v %v", out, err)
	}
	out.Candidates[0].Candidate.Memory.Attributes["key"][0] = '2'
	if string(x.Memory.Attributes["key"]) != "1" {
		t.Fatal("output aliases snapshot")
	}
	conflict := x
	conflict.Memory = x.Memory.Clone()
	conflict.Memory.Version++
	req.Channels[1].Candidates = []memory.Candidate{conflict, b}
	out, err = f.Fuse(context.Background(), req)
	if !errors.Is(err, memory.ErrInvalid) || len(out.Candidates) != 2 {
		t.Fatalf("conflict lost: %+v %v", out, err)
	}
	for _, item := range out.Candidates {
		if item.Candidate.Memory.Ref.ID == "x" {
			t.Fatal("conflicting versions fused")
		}
	}
}
func TestRRFRejectsInvalidMetadataAndReturnsPartialCandidates(t *testing.T) {
	f, _ := NewRRF(RRFConfig{})
	foreign := rrfCandidate("foreign")
	foreign.Memory.Ref.Partition.Scope.OwnerID = "other"
	nonfinite := rrfCandidate("nan")
	nonfinite.RawScore = math.NaN()
	good := rrfCandidate("good")
	req := FusionRequest{Scope: rrfScope(), Limit: 2, Channels: []Channel{{Name: "text", Candidates: []memory.Candidate{foreign, nonfinite, good}}}}
	result, err := f.Fuse(context.Background(), req)
	if !errors.Is(err, memory.ErrInvalid) || len(result.Candidates) != 1 || result.Candidates[0].Score != 1.0/61 {
		t.Fatalf("invalid input polluted ranks: %+v %v", result, err)
	}
	req.Channels = append(req.Channels, req.Channels[0])
	if _, err := f.Fuse(context.Background(), req); !errors.Is(err, memory.ErrInvalid) {
		t.Fatal("duplicate channel accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.Fuse(ctx, req); !errors.Is(err, context.Canceled) {
		t.Fatal("cancel not propagated")
	}
	for _, config := range []RRFConfig{{Constant: -1}, {Constant: math.NaN()}, {Weights: map[string]float64{"x": -1}}, {Weights: map[string]float64{"": 1}}, {Weights: map[string]float64{"x": math.Inf(1)}}} {
		if _, err := NewRRF(config); !errors.Is(err, memory.ErrInvalid) {
			t.Fatalf("invalid config accepted: %+v", config)
		}
	}
	disabled, _ := NewRRF(RRFConfig{Weights: map[string]float64{"text": 0}})
	req.Channels = req.Channels[:1]
	out, err := disabled.Fuse(context.Background(), req)
	if err != nil || len(out.Candidates) != 0 {
		t.Fatalf("disabled channel: %+v %v", out, err)
	}
}
