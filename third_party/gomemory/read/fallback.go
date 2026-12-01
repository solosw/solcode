package read

import (
	"context"
	"errors"
	"fmt"

	memory "github.com/solosw/gomemory"
)

// Fallback queries backup if primary errors or returns fewer than minResults
// distinct visible memories. minResults must be positive and no greater than
// the effective query limit. Primary results are replaced only after backup
// succeeds with enough results. Failed/insufficient attempts retain their
// partial candidates and errors; fallback performs no writes or automatic retry.
func Fallback(primary, backup memory.ReadPlan, minResults int) memory.ReadPlan {
	return memory.ReadPlanFunc(func(ctx context.Context, registry memory.Registry, query memory.Query) (memory.RecallResult, error) {
		if err := ctx.Err(); err != nil {
			return memory.RecallResult{}, err
		}
		if err := query.Validate(); err != nil {
			return memory.RecallResult{}, err
		}
		if query.Limit == 0 {
			query.Limit = memory.DefaultRecallLimit
		}
		if primary == nil || backup == nil || minResults <= 0 || minResults > query.Limit {
			return memory.RecallResult{}, fmt.Errorf("%w: fallback needs two plans and minResults within query limit", memory.ErrInvalid)
		}
		first, firstErr := primary.ExecuteRead(ctx, registry, query)
		first.Candidates = cleanCandidates(registry, query.Scope, first.Candidates)
		first.Subgraph = cleanSubgraph(registry, query.Scope, first.Subgraph, first.Candidates)
		reports := []memory.BranchResult{memory.ReportBranch("primary", true, len(first.Candidates), firstErr, first.Branches)}
		if firstErr == nil && ctx.Err() == nil && len(first.Candidates) >= minResults {
			reports = append(reports, memory.BranchResult{Name: "backup", Status: memory.BranchSkipped, Reason: "primary sufficient"})
			first.Branches = reports
			return first, nil
		}
		reason := "insufficient_results"
		if firstErr != nil {
			reason = "error"
		}
		if err := ctx.Err(); err != nil {
			reports = append(reports, memory.BranchResult{Name: "backup", Status: memory.BranchSkipped, Reason: "parent context canceled"})
			first.Branches = reports
			return first, errors.Join(firstErr, err)
		}
		second, secondErr := backup.ExecuteRead(ctx, registry, query)
		second.Candidates = cleanCandidates(registry, query.Scope, second.Candidates)
		second.Subgraph = cleanSubgraph(registry, query.Scope, second.Subgraph, second.Candidates)
		backupReport := memory.ReportBranch("backup", true, len(second.Candidates), secondErr, second.Branches)
		backupReport.Reason = reason
		reports = append(reports, backupReport)
		if secondErr == nil && ctx.Err() == nil && len(second.Candidates) >= minResults {
			second.Branches = reports
			return second, nil
		}
		result := memory.RecallResult{
			Candidates: cleanCandidates(registry, query.Scope, append(first.Candidates, second.Candidates...)),
			Branches:   reports,
			Subgraph:   memory.MergeSubgraphs(first.Subgraph, second.Subgraph),
		}
		result.Subgraph = cleanSubgraph(registry, query.Scope, result.Subgraph, result.Candidates)
		// Insufficient results alone are not operational errors: the caller can
		// inspect Reason and Count. A previous operational error remains visible
		// unless an adequate backup actually recovers it.
		return result, errors.Join(firstErr, secondErr, ctx.Err())
	})
}
