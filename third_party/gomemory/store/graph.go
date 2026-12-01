package store

import (
	"context"
	"fmt"
	memory "github.com/solosw/gomemory"
	"math"
	"sort"
	"strings"
)

// GraphEdge is a derived association, not a replacement for source evidence.
// Endpoints are exact snapshots in one partition. Strength orders neighbors;
// it is neither a retrieval score nor a truth probability.
type GraphEdge struct {
	From, To        memory.VersionedRef
	Relation, Basis string
	Strength        float64
}

const (
	RelationSource   = "source"
	RelationAdjacent = "adjacent"
	RelationRelated  = "related"
	RelationEntity   = "entity"
	RelationEvent    = "event"
)

func (e GraphEdge) Validate(p memory.Partition) error {
	if err := e.From.Validate(); err != nil {
		return err
	}
	if err := e.To.Validate(); err != nil {
		return err
	}
	if e.From.Ref.Partition != p || e.To.Ref.Partition != p || e.From.Ref == e.To.Ref || strings.TrimSpace(e.Relation) == "" || strings.TrimSpace(e.Basis) == "" || math.IsNaN(e.Strength) || math.IsInf(e.Strength, 0) || e.Strength <= 0 || e.Strength > 1 {
		return fmt.Errorf("%w: invalid graph edge", memory.ErrInvalid)
	}
	return nil
}

func ValidateGraph(p memory.Partition, edges []GraphEdge) error {
	if err := p.Validate(); err != nil {
		return err
	}
	type key struct {
		From, To memory.MemoryRef
		Relation string
	}
	seen := map[key]bool{}
	versions := map[memory.MemoryRef]uint64{}
	for _, e := range edges {
		if err := e.Validate(p); err != nil {
			return err
		}
		k := key{e.From.Ref, e.To.Ref, e.Relation}
		if seen[k] {
			return fmt.Errorf("%w: duplicate graph edge", memory.ErrInvalid)
		}
		seen[k] = true
		for _, v := range []memory.VersionedRef{e.From, e.To} {
			if old, ok := versions[v.Ref]; ok && old != v.Version {
				return fmt.Errorf("%w: inconsistent graph versions", memory.ErrInvalid)
			}
			versions[v.Ref] = v.Version
		}
	}
	return nil
}

type GraphQuery struct {
	Source memory.VersionedRef
	Limit  int
}

func (q GraphQuery) Validate() error {
	if err := q.Source.Validate(); err != nil {
		return err
	}
	if q.Limit <= 0 {
		return fmt.Errorf("%w: positive graph limit required", memory.ErrInvalid)
	}
	return nil
}

// GraphReader returns incident edges in either direction, exact source version
// and partition, strongest first, at most Limit. Consumers rehydrate both ends.
type GraphReader interface {
	Neighbors(context.Context, GraphQuery) ([]GraphEdge, error)
}

// GraphWriter atomically replaces one partition's derived graph. Hosts rebuild
// after record changes; this does not make record and index writes atomic.
type GraphWriter interface {
	ReplaceGraph(context.Context, memory.Partition, []GraphEdge) error
}

func SortGraphEdges(edges []GraphEdge) {
	sort.Slice(edges, func(i, j int) bool {
		a, b := edges[i], edges[j]
		if a.Strength != b.Strength {
			return a.Strength > b.Strength
		}
		if a.Relation != b.Relation {
			return a.Relation < b.Relation
		}
		if a.From.Ref.ID != b.From.Ref.ID {
			return a.From.Ref.ID < b.From.Ref.ID
		}
		return a.To.Ref.ID < b.To.Ref.ID
	})
}
