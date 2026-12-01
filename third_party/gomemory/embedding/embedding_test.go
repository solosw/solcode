package embedding_test

import (
	"errors"
	"math"
	"testing"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/embedding"
)

func testSpace() embedding.Space {
	return embedding.Space{ID: "model-v1/preprocess-v1", Dimensions: 2, Metric: embedding.MetricCosine}
}

func testRequest() embedding.Request {
	return embedding.Request{Space: testSpace(), Purpose: embedding.PurposeDocument, Texts: []string{"hello", "记忆"}}
}

func TestSpaceValidate(t *testing.T) {
	for _, metric := range []embedding.Metric{embedding.MetricCosine, embedding.MetricDot, embedding.MetricEuclidean} {
		space := testSpace()
		space.Metric = metric
		if err := space.Validate(); err != nil {
			t.Fatalf("valid metric %q: %v", metric, err)
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*embedding.Space)
	}{
		{"empty ID", func(s *embedding.Space) { s.ID = "" }},
		{"blank ID", func(s *embedding.Space) { s.ID = " \t" }},
		{"zero dimensions", func(s *embedding.Space) { s.Dimensions = 0 }},
		{"negative dimensions", func(s *embedding.Space) { s.Dimensions = -1 }},
		{"missing metric", func(s *embedding.Space) { s.Metric = "" }},
		{"unknown metric", func(s *embedding.Space) { s.Metric = "manhattan" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			space := testSpace()
			tc.change(&space)
			if err := space.Validate(); !errors.Is(err, memory.ErrInvalid) {
				t.Fatalf("expected ErrInvalid, got %v", err)
			}
		})
	}
}

func TestRequestValidate(t *testing.T) {
	for _, purpose := range []embedding.Purpose{embedding.PurposeDocument, embedding.PurposeQuery} {
		req := testRequest()
		req.Purpose = purpose
		if err := req.Validate(); err != nil {
			t.Fatalf("valid purpose %q: %v", purpose, err)
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*embedding.Request)
	}{
		{"invalid space", func(r *embedding.Request) { r.Space.Dimensions = 0 }},
		{"missing purpose", func(r *embedding.Request) { r.Purpose = "" }},
		{"unknown purpose", func(r *embedding.Request) { r.Purpose = "other" }},
		{"nil batch", func(r *embedding.Request) { r.Texts = nil }},
		{"empty batch", func(r *embedding.Request) { r.Texts = []string{} }},
		{"empty input", func(r *embedding.Request) { r.Texts = []string{"hello", ""} }},
		{"blank input", func(r *embedding.Request) { r.Texts = []string{"hello", " \n\t"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := testRequest()
			tc.change(&req)
			if err := req.Validate(); !errors.Is(err, memory.ErrInvalid) {
				t.Fatalf("expected ErrInvalid, got %v", err)
			}
		})
	}
}

func TestResultValidateFor(t *testing.T) {
	req := testRequest()
	valid := embedding.Result{Space: req.Space, Vectors: [][]float32{{1, 0}, {0, 1}}}
	if err := valid.ValidateFor(req); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*embedding.Result)
	}{
		{"space ID mismatch", func(r *embedding.Result) { r.Space.ID = "model-v2/preprocess-v1" }},
		{"dimension configuration mismatch", func(r *embedding.Result) { r.Space.Dimensions = 3 }},
		{"metric mismatch", func(r *embedding.Result) { r.Space.Metric = embedding.MetricDot }},
		{"invalid result space", func(r *embedding.Result) { r.Space.ID = "" }},
		{"nil vectors", func(r *embedding.Result) { r.Vectors = nil }},
		{"too few vectors", func(r *embedding.Result) { r.Vectors = [][]float32{{1, 0}} }},
		{"too many vectors", func(r *embedding.Result) { r.Vectors = [][]float32{{1, 0}, {0, 1}, {1, 1}} }},
		{"nil vector", func(r *embedding.Result) { r.Vectors = [][]float32{{1, 0}, nil} }},
		{"short vector", func(r *embedding.Result) { r.Vectors = [][]float32{{1}, {0, 1}} }},
		{"long vector", func(r *embedding.Result) { r.Vectors = [][]float32{{1, 0, 0}, {0, 1}} }},
		{"NaN", func(r *embedding.Result) { r.Vectors = [][]float32{{float32(math.NaN()), 0}, {0, 1}} }},
		{"positive infinity", func(r *embedding.Result) { r.Vectors = [][]float32{{1, 0}, {0, float32(math.Inf(1))}} }},
		{"negative infinity", func(r *embedding.Result) { r.Vectors = [][]float32{{1, 0}, {float32(math.Inf(-1)), 1}} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := valid
			tc.change(&result)
			if err := result.ValidateFor(req); !errors.Is(err, memory.ErrInvalid) {
				t.Fatalf("expected ErrInvalid, got %v", err)
			}
		})
	}
}

func TestResultValidationDoesNotNormalizeOrMutateVectors(t *testing.T) {
	req := testRequest()
	result := embedding.Result{Space: req.Space, Vectors: [][]float32{{-7, 3}, {0, 0}}}
	if err := result.ValidateFor(req); err != nil {
		t.Fatal(err)
	}
	if result.Vectors[0][0] != -7 || result.Vectors[0][1] != 3 || result.Vectors[1][0] != 0 {
		t.Fatal("validation changed vector coordinates")
	}
	req.Purpose = "invalid"
	if err := result.ValidateFor(req); !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("invalid request accepted: %v", err)
	}
}
