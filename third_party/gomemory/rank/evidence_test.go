package rank_test

import (
	"context"
	"encoding/json"
	"errors"
	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/rank"
	"reflect"
	"strings"
	"testing"
)

func TestEvidenceSelectorSeesWholeSetAndPreservesSnapshots(t *testing.T) {
	req := llmRequest()
	req.Candidates[0].RawScore = 8
	req.Candidates[3].RawScore = .1
	before := req.Candidates[3].Memory.Clone()
	selector, err := rank.NewEvidenceSelector(rank.EvidenceSelectorConfig{Select: func(_ context.Context, prompt string) (string, error) {
		var data struct {
			Query     string
			Limit     int
			Documents []struct {
				Index   int
				Content string
			}
		}
		parts := strings.SplitN(prompt, "Input:\n", 2)
		if len(parts) != 2 || json.Unmarshal([]byte(parts[1]), &data) != nil || len(data.Documents) != 4 || data.Documents[3].Index != 3 || data.Limit != 2 || data.Query != req.Query.Text {
			t.Fatal("selector did not see full candidate set")
		}
		return `{"indices":[3,0]}`, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	out, err := selector.Rerank(context.Background(), req)
	if err != nil || len(out.Candidates) != 2 || out.Candidates[0].Candidate.Memory.Ref.ID != "one" || out.Candidates[1].Candidate.Memory.Ref.ID != "four" || out.Candidates[1].Score != .1 || !reflect.DeepEqual(out.Candidates[1].Candidate.Memory, before) {
		t.Fatalf("selection changed evidence: %+v %v", out, err)
	}
	out.Candidates[1].Candidate.Memory.Attributes["x"] = json.RawMessage("null")
	if !reflect.DeepEqual(req.Candidates[3].Memory, before) {
		t.Fatal("selector output aliases input")
	}
}
func TestEvidenceSelectorKeepsAnchorsAndAllowsSparseComplements(t *testing.T) {
	req := llmRequest()
	req.Limit = 3
	for _, raw := range []string{`{"indices":[3]}`, `{"indices":[]}`} {
		s, _ := rank.NewEvidenceSelector(rank.EvidenceSelectorConfig{AnchorCount: 1, Select: func(context.Context, string) (string, error) { return raw, nil }})
		out, err := s.Rerank(context.Background(), req)
		if err != nil || len(out.Candidates) != 3 || out.Candidates[0].Candidate.Memory.Ref != req.Candidates[0].Memory.Ref {
			t.Fatal("anchors not retained or sparse selection rejected")
		}
	}
	s, _ := rank.NewEvidenceSelector(rank.EvidenceSelectorConfig{AnchorCount: 1, Select: func(context.Context, string) (string, error) { return `{"indices":[0]}`, nil }})
	if _, err := s.Rerank(context.Background(), req); !errors.Is(err, memory.ErrInvalid) {
		t.Fatal("anchor repeated as complementary evidence")
	}
}
func TestEvidenceSelectorRejectsInventedOrMalformedIndices(t *testing.T) {
	for _, raw := range []string{`{"indices":[0,0]}`, `{"indices":[0,4]}`, `{"indices":[-1,0]}`, `{"indices":null}`, `{"indices":[null,1]}`, `{"indices":[0.0,1]}`, `{"indices":[0,1],"indices":[2,3]}`, `{"Indices":[0,1]}`, `{"indices":[0,1],"text":"invented"}`, `{"indices":[0,1]}{}`} {
		t.Run(raw, func(t *testing.T) {
			s, _ := rank.NewEvidenceSelector(rank.EvidenceSelectorConfig{Select: func(context.Context, string) (string, error) { return raw, nil }})
			out, err := s.Rerank(context.Background(), llmRequest())
			if !errors.Is(err, memory.ErrInvalid) || len(out.Candidates) != 0 {
				t.Fatalf("accepted invalid selection %+v %v", out, err)
			}
		})
	}
}
func TestEvidenceSelectorBoundsAndCancellation(t *testing.T) {
	for _, mode := range []string{"foreign", "characters", "candidates", "cancel-before", "cancel-during"} {
		t.Run(mode, func(t *testing.T) {
			req := llmRequest()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			called := false
			switch mode {
			case "foreign":
				req.Candidates[0].Memory.Ref.Partition.Scope.OwnerID = "foreign"
			case "characters":
				req.Candidates[0].Memory.Content = strings.Repeat("a", 65000)
			case "candidates":
				for len(req.Candidates) < 129 {
					c := req.Candidates[0]
					c.Memory = c.Memory.Clone()
					c.Memory.Ref.ID = strings.Repeat("x", len(req.Candidates))
					req.Candidates = append(req.Candidates, c)
				}
			case "cancel-before":
				cancel()
			}
			s, _ := rank.NewEvidenceSelector(rank.EvidenceSelectorConfig{Select: func(context.Context, string) (string, error) {
				called = true
				cancel()
				return `{"indices":[0,1]}`, nil
			}})
			out, err := s.Rerank(ctx, req)
			if err == nil || len(out.Candidates) != 0 || called != (mode == "cancel-during") {
				t.Fatalf("bounds/cancellation ignored %v %v", called, err)
			}
		})
	}
}
