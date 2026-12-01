package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"

	gomemory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/adapters/sqlite"
	gmembedding "github.com/solosw/gomemory/embedding"
	"github.com/solosw/gomemory/rank"
	"github.com/solosw/gomemory/retrieve"
	"github.com/solosw/gomemory/store"
	"github.com/solosw/gomemory/write"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/embedding"
)

// memoryEmbeddings owns the provider; the runtime closes it after its database
// work and background indexing have stopped. A nil component means text only.
type memoryEmbeddings struct {
	embedder *memoryProviderEmbedder
}

func openMemoryEmbeddings(ctx context.Context, cfg config.EmbeddingConfig) (*memoryEmbeddings, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	normalized := config.Config{}
	normalized.Memory.Embedding = cfg
	normalized.NormalizeLocalModels()
	cfg = normalized.Memory.Embedding
	provider, err := embedding.NewProvider(embedding.Options{Config: cfg})
	if err != nil {
		return nil, fmt.Errorf("configure memory embeddings: %w", err)
	}
	components, err := newMemoryEmbeddings(ctx, cfg, provider)
	if err != nil {
		_ = provider.Close()
		return nil, err
	}
	return components, nil
}

// Probe only when enabled: dimensions are measured from this provider instead of
// assuming that a model name or a configured truncation matches its output.
func newMemoryEmbeddings(ctx context.Context, cfg config.EmbeddingConfig, provider embedding.Provider) (*memoryEmbeddings, error) {
	vector, err := provider.Embed(ctx, "solcode memory embedding space probe")
	if err != nil {
		return nil, fmt.Errorf("probe memory embeddings: %w", err)
	}
	space, err := memoryEmbeddingIdentity(ctx, cfg, len(vector))
	if err != nil {
		return nil, err
	}
	request := gmembedding.Request{Space: space, Purpose: gmembedding.PurposeQuery, Texts: []string{"probe"}}
	if err := (gmembedding.Result{Space: space, Vectors: [][]float32{vector}}).ValidateFor(request); err != nil {
		return nil, fmt.Errorf("validate memory embedding probe: %w", err)
	}
	return &memoryEmbeddings{embedder: &memoryProviderEmbedder{provider: provider, space: space}}, nil
}

func (m *memoryEmbeddings) space() gmembedding.Space {
	if m == nil {
		return gmembedding.Space{}
	}
	return m.embedder.space
}

func (m *memoryEmbeddings) Close() error {
	if m == nil {
		return nil
	}
	return m.embedder.provider.Close()
}

func (m *memoryEmbeddings) newIndexer(db *sqlite.Store) (write.Indexer, error) {
	if m == nil {
		return nil, nil
	}
	return write.NewVectorIndexer(write.VectorIndexConfig{Embedder: m.embedder, Space: m.space(), Writer: db})
}

// Empty-query/recent recall stays with the runtime's repository retriever.
// This retriever handles nonempty queries and keeps lexical and vector scores
// separate until reciprocal-rank fusion.
func (m *memoryEmbeddings) newRetriever(db *sqlite.Store, lexical gomemory.Retriever) (gomemory.Retriever, error) {
	return m.newRetrieverFrom(db, db, lexical)
}

func (m *memoryEmbeddings) newRetrieverFrom(index store.VectorSearcher, reader store.Reader, lexical gomemory.Retriever) (gomemory.Retriever, error) {
	if m == nil {
		return lexical, nil
	}
	semantic, err := retrieve.NewSemantic(retrieve.SemanticConfig{Embedder: m.embedder, Space: m.space(), Index: index, Reader: reader})
	if err != nil {
		return nil, err
	}
	fuser, err := rank.NewRRF(rank.RRFConfig{})
	if err != nil {
		return nil, err
	}
	return retrieve.NewHybrid(retrieve.HybridConfig{Vector: semantic, Text: lexical, Fuser: fuser})
}

type memoryProviderEmbedder struct {
	provider embedding.Provider
	space    gmembedding.Space
}

var _ gmembedding.Embedder = (*memoryProviderEmbedder)(nil)

func (p *memoryProviderEmbedder) Space(ctx context.Context) (gmembedding.Space, error) {
	return p.space, ctx.Err()
}

func (p *memoryProviderEmbedder) Embed(ctx context.Context, req gmembedding.Request) (gmembedding.Result, error) {
	if err := ctx.Err(); err != nil {
		return gmembedding.Result{}, err
	}
	if err := req.Validate(); err != nil {
		return gmembedding.Result{}, err
	}
	if req.Space != p.space {
		return gmembedding.Result{}, fmt.Errorf("%w: memory embedding space mismatch", gomemory.ErrInvalid)
	}
	result := gmembedding.Result{Space: p.space, Vectors: make([][]float32, len(req.Texts))}
	for i, text := range req.Texts {
		if err := ctx.Err(); err != nil {
			return gmembedding.Result{}, err
		}
		var vector []float32
		var err error
		if document, ok := p.provider.(embedding.DocumentEmbedder); ok && req.Purpose == gmembedding.PurposeDocument {
			vector, err = document.EmbedDocument(ctx, text)
		} else {
			vector, err = p.provider.Embed(ctx, text)
		}
		if err != nil {
			return gmembedding.Result{}, err
		}
		result.Vectors[i] = append([]float32(nil), vector...)
	}
	if err := ctx.Err(); err != nil {
		return gmembedding.Result{}, err
	}
	if err := result.ValidateFor(req); err != nil {
		return gmembedding.Result{}, err
	}
	return result, nil
}

func memoryEmbeddingIdentity(ctx context.Context, cfg config.EmbeddingConfig, dimensions int) (gmembedding.Space, error) {
	backend := strings.ToLower(strings.TrimSpace(cfg.Type))
	if backend == "" {
		backend = config.EmbeddingBackendAPI
	}
	if backend == config.EmbeddingBackendLocal {
		backend = config.EmbeddingBackendGGUF
	}
	identity := struct {
		Adapter             string
		Backend             string
		Endpoint            string
		Model               string
		ModelSHA256         string
		Dimensions          int
		RequestedDimensions int
		ContextSize         int
		QueryPrefix         string
		DocumentPrefix      string
	}{Adapter: "solcode-provider-v1:l2-normalized", Backend: backend, Model: strings.TrimSpace(cfg.Model), Dimensions: dimensions, RequestedDimensions: cfg.Dimensions}
	if backend == config.EmbeddingBackendGGUF {
		modelPath := cfg.ModelPath
		if modelPath == "" {
			modelPath = config.LocalModelPath(identity.Model)
		}
		file, err := os.Open(modelPath)
		if err != nil {
			return gmembedding.Space{}, fmt.Errorf("identify memory embedding model: %w", err)
		}
		defer file.Close()
		hash := sha256.New()
		buffer := make([]byte, 128*1024)
		for {
			if err := ctx.Err(); err != nil {
				return gmembedding.Space{}, err
			}
			n, err := file.Read(buffer)
			_, _ = hash.Write(buffer[:n])
			if err == io.EOF {
				break
			}
			if err != nil {
				return gmembedding.Space{}, fmt.Errorf("hash memory embedding model: %w", err)
			}
		}
		identity.ModelSHA256 = hex.EncodeToString(hash.Sum(nil))
		identity.ContextSize = cfg.ContextSize
		if identity.ContextSize <= 0 {
			identity.ContextSize = 2048
		}
		if identity.ContextSize > 8192 {
			identity.ContextSize = 8192
		}
		// These match the purpose-specific prefixes in internal/embedding/gguf.go.
		identity.QueryPrefix = "task: search result | query: "
		identity.DocumentPrefix = "title: none | text: "
	} else {
		endpoint := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
		if endpoint == "" {
			endpoint = "https://api.openai.com/v1"
		}
		parsed, err := url.Parse(endpoint)
		if err != nil {
			return gmembedding.Space{}, fmt.Errorf("invalid memory embedding endpoint")
		}
		// Credentials never enter the identity, including credentials in a URL.
		parsed.User = nil
		parsed.RawQuery, parsed.Fragment = "", ""
		identity.Endpoint = parsed.String()
	}
	raw, err := json.Marshal(identity)
	if err != nil {
		return gmembedding.Space{}, err
	}
	digest := sha256.Sum256(raw)
	space := gmembedding.Space{ID: "solcode:" + hex.EncodeToString(digest[:]), Dimensions: dimensions, Metric: gmembedding.MetricCosine}
	return space, space.Validate()
}
