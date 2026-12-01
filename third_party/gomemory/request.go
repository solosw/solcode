package memory

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

type RememberRequest struct {
	Scope      Scope
	Content    string
	Kind       Kind
	Attributes map[string]json.RawMessage
	ExpiresAt  *time.Time
	Sources    []SourceRef
}

func (r RememberRequest) Validate() error {
	if err := r.Scope.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(r.Content) == "" {
		return fmt.Errorf("%w: content is required", ErrInvalid)
	}
	for key, value := range r.Attributes {
		if !json.Valid(value) {
			return fmt.Errorf("%w: attribute %q must contain valid JSON", ErrInvalid, key)
		}
	}
	return nil
}

func (r RememberRequest) Clone() RememberRequest {
	record := Memory{Attributes: r.Attributes, ExpiresAt: r.ExpiresAt, Sources: r.Sources}.Clone()
	r.Attributes, r.ExpiresAt, r.Sources = record.Attributes, record.ExpiresAt, record.Sources
	return r
}

type WriteRequest struct {
	RememberRequest
	Layer string
}

func (r WriteRequest) Validate() error {
	if err := r.RememberRequest.Validate(); err != nil {
		return err
	}
	return (Partition{Scope: r.Scope, Layer: r.Layer}).Validate()
}

type WriteResult struct {
	Memories []Memory
	Branches []BranchResult
}

// Query is scoped to one owner. Cross-scope authorization is left to the host.
// A zero Limit uses the engine default; a negative limit is invalid.
type Query struct {
	Scope Scope
	Text  string
	Limit int
}

func (q Query) Validate() error {
	if err := q.Scope.Validate(); err != nil {
		return err
	}
	if q.Limit < 0 {
		return fmt.Errorf("%w: limit must be non-negative", ErrInvalid)
	}
	return nil
}

type RetrieveRequest struct {
	Query
	Layer string
}

func (r RetrieveRequest) Validate() error {
	if err := r.Query.Validate(); err != nil {
		return err
	}
	return (Partition{Scope: r.Scope, Layer: r.Layer}).Validate()
}

type Candidate struct {
	Memory      Memory
	Channel     string
	RawScore    float64
	Explanation string
}

// RecallResult currently contains candidates, not a token-budgeted prompt.
type RecallResult struct {
	Candidates []Candidate
	Branches   []BranchResult
	Subgraph   *Subgraph
}
