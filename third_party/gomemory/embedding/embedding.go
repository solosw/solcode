package embedding

import (
	"context"
	"fmt"
	"math"
	"strings"

	memory "github.com/solosw/gomemory"
)

// Metric declares the vector space's comparison operation. Consumers must retain
// the distinction between similarity (cosine/dot) and distance (euclidean);
// this package does not normalize downstream scores or invert distances.
type Metric string

const (
	MetricCosine    Metric = "cosine"
	MetricDot       Metric = "dot"
	MetricEuclidean Metric = "euclidean"
)

// Space identifies compatible document and query vectors. ID is an immutable
// identifier for the model version and all embedding-affecting configuration,
// including preprocessing. Changing that configuration requires a new ID even
// if dimensions and metric stay the same. ID is not just a provider model name.
type Space struct {
	ID         string
	Dimensions int
	Metric     Metric
}

func (s Space) Validate() error {
	if strings.TrimSpace(s.ID) == "" || s.Dimensions <= 0 {
		return fmt.Errorf("%w: embedding space requires an ID and positive dimensions", memory.ErrInvalid)
	}
	switch s.Metric {
	case MetricCosine, MetricDot, MetricEuclidean:
		return nil
	default:
		return fmt.Errorf("%w: unsupported embedding metric %q", memory.ErrInvalid, s.Metric)
	}
}

type Purpose string

const (
	PurposeDocument Purpose = "document"
	PurposeQuery    Purpose = "query"
)

// Request pins the required space, preventing an implementation from silently
// switching model versions. Texts must be a non-empty batch of non-blank inputs.
// Purpose allows models with distinct document/query encodings to select the
// appropriate path within the same compatible space.
type Request struct {
	Space   Space
	Purpose Purpose
	Texts   []string
}

func (r Request) Validate() error {
	if err := r.Space.Validate(); err != nil {
		return err
	}
	if r.Purpose != PurposeDocument && r.Purpose != PurposeQuery {
		return fmt.Errorf("%w: embedding purpose must be document or query", memory.ErrInvalid)
	}
	if len(r.Texts) == 0 {
		return fmt.Errorf("%w: embedding input batch must not be empty", memory.ErrInvalid)
	}
	for i, text := range r.Texts {
		if strings.TrimSpace(text) == "" {
			return fmt.Errorf("%w: embedding input %d must not be blank", memory.ErrInvalid, i)
		}
	}
	return nil
}

// Result contains exactly one vector per input, in input order. A successful
// Embed call must return a complete batch; implementations must not silently
// skip failed inputs or return a compacted partial batch as success.
type Result struct {
	Space   Space
	Vectors [][]float32
}

// ValidateFor verifies request validity, space identity, batch alignment,
// dimensions, and finite coordinates. It does not verify semantic correctness,
// unit normalization, or whether a model actually produced these vectors.
func (r Result) ValidateFor(req Request) error {
	if err := req.Validate(); err != nil {
		return err
	}
	if err := r.Space.Validate(); err != nil {
		return err
	}
	if r.Space != req.Space {
		return fmt.Errorf("%w: embedding result space does not match requested space", memory.ErrInvalid)
	}
	if len(r.Vectors) != len(req.Texts) {
		return fmt.Errorf("%w: got %d vectors for %d texts", memory.ErrInvalid, len(r.Vectors), len(req.Texts))
	}
	for i, vector := range r.Vectors {
		if len(vector) != r.Space.Dimensions {
			return fmt.Errorf("%w: vector %d has dimension %d, want %d", memory.ErrInvalid, i, len(vector), r.Space.Dimensions)
		}
		for j, value := range vector {
			if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
				return fmt.Errorf("%w: vector %d coordinate %d must be finite", memory.ErrInvalid, i, j)
			}
		}
	}
	return nil
}

// Embedder does not own storage or indexing. Space reports its current pinned
// configuration; Embed must reject a different requested Space rather than
// selecting another model implicitly. Callers should validate results before
// using them as index entries or search vectors.
type Embedder interface {
	Space(context.Context) (Space, error)
	Embed(context.Context, Request) (Result, error)
}
