package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	gomemory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/retrieve"
	"github.com/solosw/gomemory/store"
)

// recallAuthorized ranks only authorized snapshots while preserving both lexical
// and vector recall. Only the query text reaches the embedding provider.
func (m *memoryRuntime) recallAuthorized(ctx context.Context, layer string, scope gomemory.Scope, query string, limit int, sessionID string, allowCross bool) ([]gomemory.Memory, error) {
	if allowCross {
		return m.recall(ctx, layer, scope, query, limit)
	}
	partition := gomemory.Partition{Scope: scope, Layer: layer}
	records, err := m.store.List(ctx, partition)
	if err != nil {
		return nil, err
	}
	authorized := &memoryRecallSnapshot{partition: partition, records: make(map[gomemory.MemoryRef]gomemory.Memory)}
	now := time.Now()
	for _, record := range records {
		if record.Ref.Partition == partition && record.VisibleAt(now) && !itemHasForeignSource(record, sessionID) {
			authorized.records[record.Ref] = record.Clone()
		}
	}
	lexical, err := retrieve.NewBM25(retrieve.BM25Config{Repository: authorized})
	if err != nil {
		return nil, err
	}
	recent, err := retrieve.NewRepository(authorized)
	if err != nil {
		return nil, err
	}
	index := memoryAuthorizedVectors{index: m.store, authorized: authorized, total: len(records)}
	ranked, err := m.embeddings.newRetrieverFrom(index, authorized, lexical)
	if err != nil {
		return nil, err
	}
	retriever := memoryRetriever{ranked: ranked, recent: recent}
	if graphMemoryLayer(layer) && strings.TrimSpace(query) != "" {
		return m.recallGraph(ctx, layer, scope, query, limit, retriever, authorized)
	}
	candidates, err := retriever.Retrieve(ctx, gomemory.RetrieveRequest{Query: gomemory.Query{Scope: scope, Text: query, Limit: limit}, Layer: layer})
	if err != nil {
		return nil, err
	}
	items := make([]gomemory.Memory, 0, len(candidates))
	for _, candidate := range candidates {
		items = append(items, candidate.Memory)
	}
	return items, nil
}

// A read-only snapshot preserves authoritative versions, including UPDATEs.
// Repository.Create cannot import an existing record with a version above one.
type memoryRecallSnapshot struct {
	partition gomemory.Partition
	records   map[gomemory.MemoryRef]gomemory.Memory
}

func (s *memoryRecallSnapshot) Create(context.Context, gomemory.Memory) (gomemory.Memory, error) {
	return gomemory.Memory{}, fmt.Errorf("%w: recall snapshots are read-only", gomemory.ErrCapability)
}
func (s *memoryRecallSnapshot) Get(ctx context.Context, ref gomemory.MemoryRef) (gomemory.Memory, error) {
	if err := ctx.Err(); err != nil {
		return gomemory.Memory{}, err
	}
	record, ok := s.records[ref]
	if !ok {
		return gomemory.Memory{}, gomemory.ErrNotFound
	}
	return record.Clone(), nil
}
func (s *memoryRecallSnapshot) List(ctx context.Context, partition gomemory.Partition) ([]gomemory.Memory, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if partition != s.partition {
		return nil, nil
	}
	records := make([]gomemory.Memory, 0, len(s.records))
	for _, record := range s.records {
		records = append(records, record.Clone())
	}
	return records, nil
}

// SQLite already scans the exact partition. Fetch its full result set before
// applying authorization and top-K so foreign records cannot exhaust the limit.
type memoryAuthorizedVectors struct {
	index      store.VectorSearcher
	authorized *memoryRecallSnapshot
	total      int
}

func (s memoryAuthorizedVectors) SearchVector(ctx context.Context, query store.VectorQuery) (store.VectorResult, error) {
	if query.Partition != s.authorized.partition {
		return store.VectorResult{Space: query.Space}, nil
	}
	limit := query.Limit
	query.Limit = max(query.Limit, s.total)
	result, err := s.index.SearchVector(ctx, query)
	hits := make([]store.Hit, 0, min(len(result.Hits), limit))
	for _, hit := range result.Hits {
		record, ok := s.authorized.records[hit.Snapshot.Ref]
		if !ok || record.Version != hit.Snapshot.Version {
			continue
		}
		hits = append(hits, hit)
		if len(hits) == limit {
			break
		}
	}
	result.Hits = hits
	return result, err
}
