// Package graph builds and indexes associations between authoritative memories.
package graph

import (
	"context"
	"sync"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/store"
)

// Index is an optional in-memory derived graph; SQLite implements the same API.
type Index struct {
	mu       sync.RWMutex
	adjacent map[memory.Partition]map[memory.VersionedRef][]store.GraphEdge
}

func NewIndex() *Index {
	return &Index{adjacent: make(map[memory.Partition]map[memory.VersionedRef][]store.GraphEdge)}
}
func (g *Index) ReplaceGraph(ctx context.Context, p memory.Partition, edges []store.GraphEdge) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := store.ValidateGraph(p, edges); err != nil {
		return err
	}
	copied := append([]store.GraphEdge(nil), edges...)
	store.SortGraphEdges(copied)
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	byEndpoint := make(map[memory.VersionedRef][]store.GraphEdge)
	for _, edge := range copied {
		byEndpoint[edge.From] = append(byEndpoint[edge.From], edge)
		byEndpoint[edge.To] = append(byEndpoint[edge.To], edge)
	}
	g.adjacent[p] = byEndpoint
	return nil
}
func (g *Index) Neighbors(ctx context.Context, q store.GraphQuery) ([]store.GraphEdge, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := q.Validate(); err != nil {
		return nil, err
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	incident := g.adjacent[q.Source.Ref.Partition][q.Source]
	if len(incident) > q.Limit {
		incident = incident[:q.Limit]
	}
	return append([]store.GraphEdge(nil), incident...), ctx.Err()
}

var _ store.GraphReader = (*Index)(nil)
var _ store.GraphWriter = (*Index)(nil)
