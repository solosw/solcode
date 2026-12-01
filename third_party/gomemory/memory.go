package memory

import (
	"context"
	"fmt"
	"strings"
	"time"
)

const DefaultRecallLimit = 20

type Config struct {
	Layers    []LayerSpec
	WritePlan WritePlan
	ReadPlan  ReadPlan
}

// Engine snapshots its layer registry at construction. Injected dependencies
// remain owned by the application: Engine never closes them or starts workers.
type Engine struct {
	layers    layerRegistry
	writePlan WritePlan
	readPlan  ReadPlan
}

func New(config Config) (*Engine, error) {
	if len(config.Layers) == 0 {
		return nil, fmt.Errorf("%w: at least one layer is required", ErrInvalid)
	}
	if config.WritePlan == nil && config.ReadPlan == nil {
		return nil, fmt.Errorf("%w: at least one read or write plan is required", ErrInvalid)
	}
	layers := make(layerRegistry, len(config.Layers))
	for _, layer := range config.Layers {
		if strings.TrimSpace(layer.Name) == "" {
			return nil, fmt.Errorf("%w: layer name is required", ErrInvalid)
		}
		if _, exists := layers[layer.Name]; exists {
			return nil, fmt.Errorf("%w: duplicate layer %q", ErrInvalid, layer.Name)
		}
		if layer.Writer == nil && layer.Retriever == nil {
			return nil, fmt.Errorf("%w: layer %q has no capabilities", ErrInvalid, layer.Name)
		}
		layers[layer.Name] = layer
	}
	return &Engine{layers: layers, writePlan: config.WritePlan, readPlan: config.ReadPlan}, nil
}

func (e *Engine) Remember(ctx context.Context, req RememberRequest) (WriteResult, error) {
	if err := ctx.Err(); err != nil {
		return WriteResult{}, err
	}
	if err := req.Validate(); err != nil {
		return WriteResult{}, err
	}
	if e.writePlan == nil {
		return WriteResult{}, fmt.Errorf("%w: no write plan", ErrCapability)
	}
	return e.writePlan.ExecuteWrite(ctx, e.layers, req.Clone())
}

func (e *Engine) Recall(ctx context.Context, query Query) (RecallResult, error) {
	if err := ctx.Err(); err != nil {
		return RecallResult{}, err
	}
	if err := query.Validate(); err != nil {
		return RecallResult{}, err
	}
	if e.readPlan == nil {
		return RecallResult{}, fmt.Errorf("%w: no read plan", ErrCapability)
	}
	if query.Limit == 0 {
		query.Limit = DefaultRecallLimit
	}
	result, err := e.readPlan.ExecuteRead(ctx, e.layers, query)
	// Filter partial results as well; callers may inspect them alongside an error.
	// A final visibility/scope check also protects against stale index results.
	// This cannot compensate for a plugin leaking data through external I/O.
	now := time.Now()
	candidates := make([]Candidate, 0, len(result.Candidates))
	for _, candidate := range result.Candidates {
		record := candidate.Memory
		layer, exists := e.layers.Lookup(record.Ref.Partition.Layer)
		if record.Ref.Partition.Scope != query.Scope || !exists || layer.Retriever == nil ||
			record.Ref.Validate() != nil || !record.VisibleAt(now) {
			continue
		}
		candidate.Memory = record.Clone()
		candidates = append(candidates, candidate)
		if len(candidates) == query.Limit {
			break
		}
	}
	result.Candidates = candidates
	result.Subgraph = result.Subgraph.Filter(query.Scope, func(name string) bool {
		layer, ok := e.layers.Lookup(name)
		return ok && layer.Retriever != nil
	}).Project(candidates)
	return result, err
}
