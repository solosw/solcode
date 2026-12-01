package graph

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/store"
)

// Link declares an association supported by explicit host metadata. Names and
// content similarity alone do not establish entity or event identity.
type Link struct {
	From, To        memory.MemoryRef
	Relation, Basis string
}
type BuildConfig struct {
	Repository   store.Repository
	Related      memory.Retriever
	RelatedLimit int
}

// Build imports exact Sources, host links, and optional content associations.
// Related must be an authoritative, non-graph retriever, for example BM25.
// Publish the result with ReplaceGraph after saving it if audit is needed.
// Repository.List and per-record retrieval are intended for local corpora.
func Build(ctx context.Context, c BuildConfig, p memory.Partition, links []Link) ([]store.GraphEdge, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	if c.Repository == nil || c.RelatedLimit < 0 || (c.RelatedLimit > 0 && c.Related == nil) {
		return nil, fmt.Errorf("%w: invalid graph build configuration", memory.ErrInvalid)
	}
	records, err := c.Repository.List(ctx, p)
	if err != nil {
		return nil, err
	}
	sort.Slice(records, func(i, j int) bool { return records[i].Ref.ID < records[j].Ref.ID })
	byRef := map[memory.MemoryRef]memory.Memory{}
	for _, m := range records {
		if m.Ref.Partition != p || m.Ref.Validate() != nil || m.Version == 0 {
			return nil, fmt.Errorf("%w: invalid graph record", memory.ErrInvalid)
		}
		if m.VisibleAt(time.Now()) {
			byRef[m.Ref] = m.Clone()
		}
	}
	type key struct {
		From, To memory.MemoryRef
		Relation string
	}
	edges := []store.GraphEdge{}
	seen := map[key]int{}
	add := func(a, b memory.Memory, relation, basis string, strength float64) error {
		if a.Ref == b.Ref {
			return nil
		}
		if relation == store.RelationRelated && a.Ref.ID > b.Ref.ID {
			a, b = b, a
		}
		k := key{a.Ref, b.Ref, relation}
		e := store.GraphEdge{From: memory.VersionedRef{Ref: a.Ref, Version: a.Version}, To: memory.VersionedRef{Ref: b.Ref, Version: b.Version}, Relation: relation, Basis: basis, Strength: strength}
		if err := e.Validate(p); err != nil {
			return err
		}
		if i, ok := seen[k]; ok {
			if e.Strength > edges[i].Strength {
				edges[i] = e
			}
		} else {
			seen[k] = len(edges)
			edges = append(edges, e)
		}
		return nil
	}
	for _, l := range links {
		if l.From.Partition != p || l.To.Partition != p {
			return nil, fmt.Errorf("%w: cross-partition graph link", memory.ErrInvalid)
		}
		a, aok := byRef[l.From]
		b, bok := byRef[l.To]
		if !aok || !bok {
			return nil, fmt.Errorf("%w: graph endpoint unavailable", memory.ErrInvalid)
		}
		if err := add(a, b, l.Relation, l.Basis, 1); err != nil {
			return nil, err
		}
	}
	activeRecords := make([]memory.Memory, 0, len(byRef))
	for _, record := range records {
		if m, ok := byRef[record.Ref]; ok {
			activeRecords = append(activeRecords, m)
		}
	}
	var related [][]memory.Candidate
	if c.RelatedLimit > 0 {
		if batch, ok := c.Related.(interface {
			RetrieveRelatedBatch(context.Context, memory.Partition, []memory.Memory, []memory.Memory, int) ([][]memory.Candidate, error)
		}); ok {
			queries := append([]memory.Memory(nil), activeRecords...)
			related, err = batch.RetrieveRelatedBatch(ctx, p, activeRecords, queries, c.RelatedLimit+1)
			if err != nil {
				return nil, err
			}
			if len(related) != len(activeRecords) {
				return nil, fmt.Errorf("%w: invalid related batch result", memory.ErrInvalid)
			}
		}
	}
	activeIndex := 0
	for _, m := range records {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, ok := byRef[m.Ref]; !ok {
			continue
		}
		for _, s := range m.Sources {
			if s.Memory == nil {
				continue
			}
			target, ok := byRef[*s.Memory]
			if !ok || target.Version != s.Version {
				continue
			}
			if err := add(m, target, store.RelationSource, "exact Sources reference", 1); err != nil {
				return nil, err
			}
		}
		if c.RelatedLimit == 0 {
			continue
		}
		var candidates []memory.Candidate
		if related != nil {
			candidates = related[activeIndex]
		} else {
			candidates, err = c.Related.Retrieve(ctx, memory.RetrieveRequest{Query: memory.Query{Scope: p.Scope, Text: m.Content, Limit: c.RelatedLimit + 1}, Layer: p.Layer})
			if err != nil {
				return nil, err
			}
		}
		activeIndex++
		count := 0
		visited := map[memory.MemoryRef]bool{}
		for _, candidate := range candidates {
			target, ok := byRef[candidate.Memory.Ref]
			if !ok || !reflect.DeepEqual(target, candidate.Memory) {
				return nil, fmt.Errorf("%w: related retriever changed graph snapshot", memory.ErrInvalid)
			}
			if target.Ref == m.Ref || visited[target.Ref] {
				continue
			}
			visited[target.Ref] = true
			if err := add(m, target, store.RelationRelated, "content association via "+candidate.Channel, 0.5/float64(count+1)); err != nil {
				return nil, err
			}
			count++
			if count == c.RelatedLimit {
				break
			}
		}
	}
	store.SortGraphEdges(edges)
	return edges, store.ValidateGraph(p, edges)
}
