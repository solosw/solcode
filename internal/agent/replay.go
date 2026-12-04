package agent

import (
	"context"
	"sort"
)

type replayStore interface {
	ListReplayRecords(context.Context) ([]*Record, error)
	LoadReplayRecord(context.Context, AgentID) (*Record, error)
}

// ReplayRecords returns only ownership and run metadata on stores supporting
// selective replay. Other stores retain their existing Records behavior.
func (c *Coordinator) ReplayRecords(ctx context.Context, scope Scope) ([]*Record, error) {
	store, ok := c.store.(replayStore)
	if !ok {
		return c.Records(ctx, scope)
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	records, err := store.ListReplayRecords(ctx)
	if err != nil {
		return nil, err
	}
	out := records[:0]
	for _, r := range records {
		if authorize(r, scope) != nil {
			continue
		}
		if err := c.refreshState(ctx, r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out, nil
}

// ReplayRecord loads one already selected child without its context archive.
func (c *Coordinator) ReplayRecord(ctx context.Context, id AgentID, scope Scope) (*Record, error) {
	store, ok := c.store.(replayStore)
	if !ok {
		return c.Get(ctx, id, scope)
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	r, err := store.LoadReplayRecord(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := authorize(r, scope); err != nil {
		return nil, err
	}
	if err := c.refreshState(ctx, r); err != nil {
		return nil, err
	}
	return r, nil
}
