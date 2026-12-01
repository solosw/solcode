package read

import (
	"context"
	"fmt"
	"sort"
	"strings"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/internal/compose"
)

// Branch names are unique within a group. Use Required or Optional to construct
// branches. The zero value is invalid; group configuration is checked before I/O.
type Branch struct {
	name     string
	required bool
	plan     memory.ReadPlan
}

func Required(name string, plan memory.ReadPlan) Branch {
	return Branch{name: name, required: true, plan: plan}
}

func Optional(name string, plan memory.ReadPlan) Branch {
	return Branch{name: name, plan: plan}
}

// Sequence runs branches in order, preserving prior results when a required
// branch fails. Each branch receives the original request; this is fan-out,
// not a transformation pipeline. It does not provide transaction rollback.
func Sequence(branches ...Branch) memory.ReadPlan {
	return group(0, append([]Branch(nil), branches...))
}

// Parallel executes every branch with bounded concurrency, then returns results
// in declaration order. Required failures do not cancel siblings. The bound is
// per group; nested groups each have their own bound. maxConcurrent must be > 0.
func Parallel(maxConcurrent int, branches ...Branch) memory.ReadPlan {
	if maxConcurrent <= 0 {
		maxConcurrent = -1
	}
	return group(maxConcurrent, append([]Branch(nil), branches...))
}

func group(concurrency int, branches []Branch) memory.ReadPlan {
	return memory.ReadPlanFunc(func(ctx context.Context, registry memory.Registry, req memory.Query) (memory.RecallResult, error) {
		if err := req.Validate(); err != nil {
			return memory.RecallResult{}, err
		}
		steps := make([]compose.Step[memory.RecallResult], len(branches))
		for i, branch := range branches {
			step := compose.Step[memory.RecallResult]{Name: branch.name, Required: branch.required}
			if branch.plan != nil {
				step.Run = func(ctx context.Context) (memory.RecallResult, error) {
					return branch.plan.ExecuteRead(ctx, registry, req)
				}
			}
			steps[i] = step
		}
		outcomes, err := compose.Run(ctx, concurrency, steps)
		var result memory.RecallResult
		for _, outcome := range outcomes {
			report := memory.ReportBranch(outcome.Step.Name, outcome.Step.Required, len(outcome.Value.Candidates), outcome.Err, outcome.Value.Branches)
			if outcome.Skipped {
				report.Status = memory.BranchSkipped
				report.Reason = "execution stopped before this branch started"
			}
			result.Branches = append(result.Branches, report)
			result.Candidates = append(result.Candidates, outcome.Value.Candidates...)
			result.Subgraph = memory.MergeSubgraphs(result.Subgraph, outcome.Value.Subgraph)
		}
		result.Candidates = cleanCandidates(registry, req.Scope, result.Candidates)
		result.Subgraph = cleanSubgraph(registry, req.Scope, result.Subgraph, result.Candidates)
		return result, err
	})
}

// Route selects exactly one named plan. The routes map is snapshotted at
// construction. A missing key is an error, not an implicit default route.
// The selector cannot change the request scope. Unselected routes are reported
// as skipped. All routes are validated before the selector or any plan runs.
func Route(selector func(context.Context, memory.Query) (string, error), routes map[string]memory.ReadPlan) memory.ReadPlan {
	snapshot := make(map[string]memory.ReadPlan, len(routes))
	keys := make([]string, 0, len(routes))
	for name, plan := range routes {
		snapshot[name] = plan
		keys = append(keys, name)
	}
	sort.Strings(keys)
	return memory.ReadPlanFunc(func(ctx context.Context, registry memory.Registry, req memory.Query) (memory.RecallResult, error) {
		if err := ctx.Err(); err != nil {
			return memory.RecallResult{}, err
		}
		if err := req.Validate(); err != nil {
			return memory.RecallResult{}, err
		}
		if selector == nil || len(keys) == 0 {
			return memory.RecallResult{}, fmt.Errorf("%w: selector and routes are required", memory.ErrInvalid)
		}
		for _, name := range keys {
			if strings.TrimSpace(name) == "" || snapshot[name] == nil {
				return memory.RecallResult{}, fmt.Errorf("%w: route names and plans must be non-empty", memory.ErrInvalid)
			}
		}
		name, err := selector(ctx, req)
		if err != nil {
			return memory.RecallResult{}, fmt.Errorf("select route: %w", err)
		}
		plan, ok := snapshot[name]
		if !ok {
			return memory.RecallResult{}, fmt.Errorf("%w: route %q", memory.ErrNotFound, name)
		}
		selected := Required(name, plan)
		result, err := Sequence(selected).ExecuteRead(ctx, registry, req)
		reports := make([]memory.BranchResult, 0, len(keys))
		for _, key := range keys {
			if key == name && len(result.Branches) > 0 {
				reports = append(reports, result.Branches[0])
			} else {
				reports = append(reports, memory.BranchResult{Name: key, Status: memory.BranchSkipped, Reason: "route not selected"})
			}
		}
		result.Branches = reports
		return result, err
	})
}
