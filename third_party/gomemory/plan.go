package memory

import "context"

// Plans choose layers and execution order. They must preserve the authorized
// request scope. They are not security sandboxes for untrusted plugin code.
type WritePlan interface {
	ExecuteWrite(context.Context, Registry, RememberRequest) (WriteResult, error)
}

type ReadPlan interface {
	ExecuteRead(context.Context, Registry, Query) (RecallResult, error)
}

type WritePlanFunc func(context.Context, Registry, RememberRequest) (WriteResult, error)

func (f WritePlanFunc) ExecuteWrite(ctx context.Context, layers Registry, req RememberRequest) (WriteResult, error) {
	return f(ctx, layers, req)
}

type ReadPlanFunc func(context.Context, Registry, Query) (RecallResult, error)

func (f ReadPlanFunc) ExecuteRead(ctx context.Context, layers Registry, query Query) (RecallResult, error) {
	return f(ctx, layers, query)
}
