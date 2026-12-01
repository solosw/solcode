package read

import (
	"time"

	memory "github.com/solosw/gomemory"
)

func cleanSubgraph(registry memory.Registry, scope memory.Scope, graph *memory.Subgraph, candidates []memory.Candidate) *memory.Subgraph {
	return graph.Filter(scope, func(name string) bool {
		layer, ok := registry.Lookup(name)
		return ok && layer.Retriever != nil
	}).Project(candidates)
}

// Preserve first occurrence, including its channel/score. This is a union, not
// relevance fusion. Validate before fallback counts so stale/foreign records do
// not make an insufficient primary path look successful.
func cleanCandidates(registry memory.Registry, scope memory.Scope, input []memory.Candidate) []memory.Candidate {
	now := time.Now()
	seen := make(map[memory.MemoryRef]bool, len(input))
	output := make([]memory.Candidate, 0, len(input))
	for _, candidate := range input {
		record := candidate.Memory
		layer, ok := registry.Lookup(record.Ref.Partition.Layer)
		if record.Ref.Partition.Scope != scope || record.Ref.Validate() != nil || !ok || layer.Retriever == nil || !record.VisibleAt(now) || seen[record.Ref] {
			continue
		}
		seen[record.Ref] = true
		candidate.Memory = record.Clone()
		output = append(output, candidate)
	}
	return output
}
