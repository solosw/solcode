package rank

import (
	"context"
	"errors"
	"fmt"
	memory "github.com/solosw/gomemory"
	"math"
	"reflect"
	"sort"
	"strings"
	"time"
)

// RRFConfig sets reciprocal rank fusion. Zero Constant selects 60. Missing
// channel weights select 1; explicit zero disables a channel. Scores from
// different retrieval metrics are never added.
type RRFConfig struct {
	Constant float64
	Weights  map[string]float64
}
type RRF struct{ config RRFConfig }

var _ Fuser = (*RRF)(nil)

func NewRRF(config RRFConfig) (*RRF, error) {
	if config.Constant == 0 {
		config.Constant = 60
	}
	if math.IsNaN(config.Constant) || math.IsInf(config.Constant, 0) || config.Constant < 0 {
		return nil, fmt.Errorf("%w: positive RRF constant required", memory.ErrInvalid)
	}
	weights := make(map[string]float64, len(config.Weights))
	for name, weight := range config.Weights {
		if strings.TrimSpace(name) == "" || math.IsNaN(weight) || math.IsInf(weight, 0) || weight < 0 {
			return nil, fmt.Errorf("%w: invalid RRF weight", memory.ErrInvalid)
		}
		weights[name] = weight
	}
	config.Weights = weights
	return &RRF{config: config}, nil
}
func (r *RRF) Fuse(ctx context.Context, req FusionRequest) (result FusionResult, err error) {
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := req.Scope.Validate(); err != nil {
		return result, err
	}
	if req.Limit <= 0 {
		return result, fmt.Errorf("%w: positive fusion limit required", memory.ErrInvalid)
	}
	names := map[string]bool{}
	for _, channel := range req.Channels {
		if strings.TrimSpace(channel.Name) == "" || names[channel.Name] {
			return result, fmt.Errorf("%w: unique channel names required", memory.ErrInvalid)
		}
		names[channel.Name] = true
	}
	type entry struct {
		candidate memory.Candidate
		score     float64
	}
	entries := map[memory.MemoryRef]*entry{}
	conflicts := map[memory.MemoryRef]bool{}
	var failures []error
	now := time.Now()
	for _, channel := range req.Channels {
		weight, ok := r.config.Weights[channel.Name]
		if !ok {
			weight = 1
		}
		if weight == 0 {
			continue
		}
		seen := map[memory.MemoryRef]bool{}
		position := 0
		for _, candidate := range channel.Candidates {
			if ctx.Err() != nil {
				break
			}
			record := candidate.Memory
			if record.Ref.Partition.Scope != req.Scope || record.Ref.Validate() != nil || record.Version == 0 || math.IsNaN(candidate.RawScore) || math.IsInf(candidate.RawScore, 0) {
				failures = append(failures, fmt.Errorf("%w: invalid fusion candidate", memory.ErrInvalid))
				continue
			}
			if !record.VisibleAt(now) || conflicts[record.Ref] {
				continue
			}
			previous := entries[record.Ref]
			if previous != nil && !reflect.DeepEqual(previous.candidate.Memory, record) {
				delete(entries, record.Ref)
				conflicts[record.Ref] = true
				failures = append(failures, fmt.Errorf("%w: conflicting fusion snapshots", memory.ErrInvalid))
				continue
			}
			if seen[record.Ref] {
				continue
			}
			seen[record.Ref] = true
			position++
			if previous == nil {
				candidate.Memory = record.Clone()
				previous = &entry{candidate: candidate}
				entries[record.Ref] = previous
			}
			previous.score += weight / (r.config.Constant + float64(position))
			if math.IsInf(previous.score, 0) || math.IsNaN(previous.score) {
				delete(entries, record.Ref)
				conflicts[record.Ref] = true
				failures = append(failures, fmt.Errorf("%w: non-finite fused score", memory.ErrInvalid))
			}
		}
	}
	ordered := make([]*entry, 0, len(entries))
	for _, item := range entries {
		ordered = append(ordered, item)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].score != ordered[j].score {
			return ordered[i].score > ordered[j].score
		}
		return rrfLess(ordered[i].candidate.Memory, ordered[j].candidate.Memory)
	})
	for _, item := range ordered[:min(req.Limit, len(ordered))] {
		result.Candidates = append(result.Candidates, RankedCandidate{Candidate: item.candidate, Score: item.score})
	}
	if ctx.Err() != nil {
		failures = append(failures, ctx.Err())
	}
	return result, errors.Join(failures...)
}
func rrfLess(a, b memory.Memory) bool {
	source := func(m memory.Memory) string {
		if len(m.Sources) > 0 && m.Sources[0].ID != "" {
			return m.Sources[0].ID
		}
		return m.Ref.ID
	}
	if source(a) != source(b) {
		return source(a) < source(b)
	}
	if a.Content != b.Content {
		return a.Content < b.Content
	}
	if a.Kind != b.Kind {
		return a.Kind < b.Kind
	}
	if a.Ref.Partition.Layer != b.Ref.Partition.Layer {
		return a.Ref.Partition.Layer < b.Ref.Partition.Layer
	}
	return a.Ref.ID < b.Ref.ID
}
