// Package write provides write plans and layer writers.
package write

import (
	"context"
	"fmt"

	memory "github.com/solosw/gomemory"
)

// To routes a request to one layer. Routing does not change its ownership scope.
func To(name string) memory.WritePlan {
	return memory.WritePlanFunc(func(ctx context.Context, layers memory.Registry, req memory.RememberRequest) (result memory.WriteResult, err error) {
		defer func() {
			report := memory.ReportBranch(name, true, len(result.Memories), err, result.Branches)
			result.Branches = []memory.BranchResult{report}
		}()
		if err := req.Validate(); err != nil {
			return memory.WriteResult{}, err
		}
		if err := ctx.Err(); err != nil {
			return memory.WriteResult{}, err
		}
		layer, ok := layers.Lookup(name)
		if !ok {
			return memory.WriteResult{}, fmt.Errorf("%w: layer %q", memory.ErrNotFound, name)
		}
		if layer.Writer == nil {
			return memory.WriteResult{}, fmt.Errorf("%w: layer %q has no writer", memory.ErrCapability, name)
		}
		return layer.Writer.Write(ctx, memory.WriteRequest{RememberRequest: req.Clone(), Layer: name})
	})
}
