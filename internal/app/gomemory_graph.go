package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	gomemory "github.com/solosw/gomemory"
	gmgraph "github.com/solosw/gomemory/graph"
	"github.com/solosw/gomemory/rank"
	"github.com/solosw/gomemory/retrieve"
	"github.com/solosw/gomemory/store"
)

var graphMemoryLayers = []string{projectLayer, semanticLayer, proceduralLayer}

func graphMemoryLayer(layer string) bool {
	for _, candidate := range graphMemoryLayers {
		if candidate == layer {
			return true
		}
	}
	return false
}

func newMemoryGraphWalk(base gomemory.Retriever, reader store.Reader, index store.GraphReader) (*retrieve.Walk, error) {
	return retrieve.NewWalk(retrieve.WalkConfig{
		Base: base, Reader: reader, Index: index, Scorer: rank.TextScorerFunc(scoreMemoryPaths),
		CandidateLimit: 16, SeedLimit: 4, FrontierLimit: 6, NeighborCandidates: 16,
		PathCandidates: 12, NodeLimit: 64, EdgeLimit: 128, Hops: 3, TimeBudget: 250 * time.Millisecond,
	})
}

// Path scoring is deliberately local and deterministic; graph traversal adds
// lexical evidence paths without another model call or trusting graph text.
func scoreMemoryPaths(ctx context.Context, query string, documents []string) ([]float64, error) {
	terms := map[string]bool{}
	for _, term := range strings.FieldsFunc(strings.ToLower(query), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if len([]rune(term)) > 1 {
			terms[term] = true
		}
	}
	out := make([]float64, len(documents))
	for i, document := range documents {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		words := map[string]bool{}
		for _, word := range strings.FieldsFunc(strings.ToLower(document), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
			words[word] = true
		}
		for term := range terms {
			if words[term] {
				out[i]++
			}
		}
	}
	return out, nil
}

func (m *memoryRuntime) scheduleMemoryGraph(partition gomemory.Partition) {
	if m == nil || !graphMemoryLayer(partition.Layer) || m.ctx == nil {
		return
	}
	m.graphQueueMu.Lock()
	if queued, exists := m.graphQueued[partition]; exists {
		m.graphQueued[partition] = true
		if queued {
			m.graphQueueMu.Unlock()
			return
		}
		m.graphQueueMu.Unlock()
		return
	}
	m.graphQueued[partition] = false
	m.graphQueueMu.Unlock()
	finish := func() { m.graphQueueMu.Lock(); delete(m.graphQueued, partition); m.graphQueueMu.Unlock() }
	if !m.background(func(ctx context.Context) {
		for {
			m.graphMu.Lock()
			err := m.rebuildMemoryGraph(ctx, partition)
			m.graphMu.Unlock()
			if err == nil {
				m.graphQueueMu.Lock()
				dirty := m.graphQueued[partition]
				if dirty {
					m.graphQueued[partition] = false
				} else {
					delete(m.graphQueued, partition)
				}
				m.graphQueueMu.Unlock()
				if dirty {
					continue
				}
				return
			}
			if errors.Is(err, context.Canceled) {
				finish()
				return
			}
			jevLog("memory graph refresh incomplete; retrying: " + err.Error())
			timer := time.NewTimer(30 * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				finish()
				return
			case <-timer.C:
			}
		}
	}) {
		finish()
	}
}

func (m *memoryRuntime) rebuildMemoryGraph(ctx context.Context, partition gomemory.Partition) error {
	if !graphMemoryLayer(partition.Layer) {
		return nil
	}
	lexical, err := retrieve.NewBM25(retrieve.BM25Config{Repository: m.store})
	if err != nil {
		return err
	}
	edges, err := gmgraph.Build(ctx, gmgraph.BuildConfig{Repository: m.store, Related: lexical, RelatedLimit: 2}, partition, nil)
	if err != nil {
		return err
	}
	return m.store.ReplaceGraph(ctx, partition, edges)
}

func (m *memoryRuntime) recallGraph(ctx context.Context, layer string, scope gomemory.Scope, query string, limit int, base gomemory.Retriever, reader store.Reader) ([]gomemory.Memory, error) {
	if strings.TrimSpace(query) == "" || !graphMemoryLayer(layer) {
		return nil, fmt.Errorf("graph recall requires a nonempty query and graph layer")
	}
	walk := m.graphWalks[layer]
	if reader != m.store || walk == nil {
		var err error
		walk, err = newMemoryGraphWalk(base, reader, m.store)
		if err != nil {
			return nil, err
		}
	}
	result, err := walk.RetrieveGraph(ctx, gomemory.RetrieveRequest{Query: gomemory.Query{Scope: scope, Text: query, Limit: limit}, Layer: layer})
	if err != nil {
		return nil, err
	}
	paths := memoryGraphPathSummaries(result)
	items := make([]gomemory.Memory, 0, len(result.Candidates))
	for _, candidate := range result.Candidates {
		item := candidate.Memory.Clone()
		if path := paths[item.Ref]; path != "" {
			if item.Attributes == nil {
				item.Attributes = map[string]json.RawMessage{}
			}
			encoded, _ := json.Marshal(path)
			item.Attributes["graph_path"] = encoded
		}
		items = append(items, item)
	}
	return items, nil
}

func memoryGraphPathSummaries(result gomemory.RecallResult) map[gomemory.MemoryRef]string {
	out := map[gomemory.MemoryRef]string{}
	if result.Subgraph == nil {
		return out
	}
	for _, path := range result.Subgraph.Paths {
		if len(path.Nodes) < 2 || len(path.Edges) != len(path.Nodes)-1 {
			continue
		}
		var b strings.Builder
		for i, node := range path.Nodes {
			if i > 0 {
				if path.Edges[i-1] < 0 || path.Edges[i-1] >= len(result.Subgraph.Edges) {
					b.Reset()
					break
				}
				edge := result.Subgraph.Edges[path.Edges[i-1]]
				if edge.From.Ref == path.Nodes[i-1].Ref {
					fmt.Fprintf(&b, " -%s-> ", edge.Type)
				} else {
					fmt.Fprintf(&b, " <-%s- ", edge.Type)
				}
			}
			fmt.Fprintf(&b, "[%s]", node.Ref.ID)
		}
		if b.Len() == 0 {
			continue
		}
		endpoint := path.Nodes[len(path.Nodes)-1].Ref
		if _, exists := out[endpoint]; !exists {
			out[endpoint] = b.String()
		}
	}
	return out
}
