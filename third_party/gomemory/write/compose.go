package write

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
	plan     memory.WritePlan
}

func Required(name string, plan memory.WritePlan) Branch {
	return Branch{name: name, required: true, plan: plan}
}

func Optional(name string, plan memory.WritePlan) Branch {
	return Branch{name: name, plan: plan}
}

// Sequence runs branches in order, preserving prior results when a required
// branch fails. Each branch receives the original request; this is fan-out,
// not a transformation pipeline. It does not provide transaction rollback.
func Sequence(branches ...Branch) memory.WritePlan {
	return group(0, append([]Branch(nil), branches...))
}

// Parallel executes every branch with bounded concurrency, then returns results
// in declaration order. Required failures do not cancel siblings. The bound is
// per group; nested groups each have their own bound. maxConcurrent must be > 0.
func Parallel(maxConcurrent int, branches ...Branch) memory.WritePlan {
	if maxConcurrent <= 0 {
		maxConcurrent = -1
	}
	return group(maxConcurrent, append([]Branch(nil), branches...))
}

func group(concurrency int, branches []Branch) memory.WritePlan {
	return memory.WritePlanFunc(func(ctx context.Context, registry memory.Registry, req memory.RememberRequest) (memory.WriteResult, error) {
		if err := req.Validate(); err != nil {
			return memory.WriteResult{}, err
		}
		steps := make([]compose.Step[memory.WriteResult], len(branches))
		for i, branch := range branches {
			step := compose.Step[memory.WriteResult]{Name: branch.name, Required: branch.required}
			if branch.plan != nil {
				step.Run = func(ctx context.Context) (memory.WriteResult, error) {
					return branch.plan.ExecuteWrite(ctx, registry, req.Clone())
				}
			}
			steps[i] = step
		}
		outcomes, err := compose.Run(ctx, concurrency, steps)
		var result memory.WriteResult
		for _, outcome := range outcomes {
			report := memory.ReportBranch(outcome.Step.Name, outcome.Step.Required, len(outcome.Value.Memories), outcome.Err, outcome.Value.Branches)
			if outcome.Skipped {
				report.Status = memory.BranchSkipped
				report.Reason = "execution stopped before this branch started"
			}
			result.Branches = append(result.Branches, report)
			result.Memories = append(result.Memories, outcome.Value.Memories...)
		}

		return result, err
	})
}

// Route selects exactly one named plan. The routes map is snapshotted at
// construction. A missing key is an error, not an implicit default route.
// The selector cannot change the request scope. Unselected routes are reported
// as skipped. All routes are validated before the selector or any plan runs.
func Route(selector func(context.Context, memory.RememberRequest) (string, error), routes map[string]memory.WritePlan) memory.WritePlan {
	snapshot := make(map[string]memory.WritePlan, len(routes))
	keys := make([]string, 0, len(routes))
	for name, plan := range routes {
		snapshot[name] = plan
		keys = append(keys, name)
	}
	sort.Strings(keys)
	return memory.WritePlanFunc(func(ctx context.Context, registry memory.Registry, req memory.RememberRequest) (memory.WriteResult, error) {
		if err := ctx.Err(); err != nil {
			return memory.WriteResult{}, err
		}
		if err := req.Validate(); err != nil {
			return memory.WriteResult{}, err
		}
		if selector == nil || len(keys) == 0 {
			return memory.WriteResult{}, fmt.Errorf("%w: selector and routes are required", memory.ErrInvalid)
		}
		for _, name := range keys {
			if strings.TrimSpace(name) == "" || snapshot[name] == nil {
				return memory.WriteResult{}, fmt.Errorf("%w: route names and plans must be non-empty", memory.ErrInvalid)
			}
		}
		name, err := selector(ctx, req.Clone())
		if err != nil {
			return memory.WriteResult{}, fmt.Errorf("select route: %w", err)
		}
		plan, ok := snapshot[name]
		if !ok {
			return memory.WriteResult{}, fmt.Errorf("%w: route %q", memory.ErrNotFound, name)
		}
		selected := Required(name, plan)
		result, err := Sequence(selected).ExecuteWrite(ctx, registry, req.Clone())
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
