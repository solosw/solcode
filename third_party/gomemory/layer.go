package memory

import "context"

// LayerSpec composes capabilities; a layer can be read-only or write-only.
// Injected implementations must be safe for concurrent calls.
type LayerSpec struct {
	Name      string
	Writer    Writer
	Retriever Retriever
}

type Writer interface {
	Write(context.Context, WriteRequest) (WriteResult, error)
}

type Retriever interface {
	Retrieve(context.Context, RetrieveRequest) ([]Candidate, error)
}

// GraphRetriever optionally returns a self-contained explanation alongside recall.
// Implementations must be safe for concurrent calls; results are owned by callers.
type GraphRetriever interface {
	Retriever
	RetrieveGraph(context.Context, RetrieveRequest) (RecallResult, error)
}

// RetrieveGraph uses the richer capability when available. Ordinary retrievers
// continue to return candidates with a nil Subgraph.
func RetrieveGraph(ctx context.Context, retriever Retriever, req RetrieveRequest) (RecallResult, error) {
	if graph, ok := retriever.(GraphRetriever); ok {
		return graph.RetrieveGraph(ctx, req)
	}
	candidates, err := retriever.Retrieve(ctx, req)
	return RecallResult{Candidates: candidates}, err
}

// Registry is a read-only view of the configured layers.
type Registry interface {
	Lookup(name string) (LayerSpec, bool)
}

type layerRegistry map[string]LayerSpec

func (r layerRegistry) Lookup(name string) (LayerSpec, bool) {
	layer, ok := r[name]
	return layer, ok
}
