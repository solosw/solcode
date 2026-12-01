// Package read provides recall plans. Custom plans implement memory.ReadPlan
// or use memory.ReadPlanFunc; execution is synchronous unless the plan opts in
// to concurrency.
package read

import (
	"context"
	"fmt"

	memory "github.com/solosw/gomemory"
)

func From(name string) memory.ReadPlan {
	return memory.ReadPlanFunc(func(ctx context.Context, layers memory.Registry, query memory.Query) (result memory.RecallResult, err error) {
		defer func() {
			result.Candidates = cleanCandidates(layers, query.Scope, result.Candidates)
			result.Subgraph = cleanSubgraph(layers, query.Scope, result.Subgraph, result.Candidates)
			report := memory.ReportBranch(name, true, len(result.Candidates), err, result.Branches)
			result.Branches = []memory.BranchResult{report}
		}()
		if err := query.Validate(); err != nil {
			return memory.RecallResult{}, err
		}
		if err := ctx.Err(); err != nil {
			return memory.RecallResult{}, err
		}
		layer, ok := layers.Lookup(name)
		if !ok {
			return memory.RecallResult{}, fmt.Errorf("%w: layer %q", memory.ErrNotFound, name)
		}
		if layer.Retriever == nil {
			return memory.RecallResult{}, fmt.Errorf("%w: layer %q has no retriever", memory.ErrCapability, name)
		}
		return memory.RetrieveGraph(ctx, layer.Retriever, memory.RetrieveRequest{Query: query, Layer: name})
	})
}
