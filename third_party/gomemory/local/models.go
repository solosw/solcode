package local

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/adapters/ollama"
	"github.com/solosw/gomemory/embedding"
)

const DefaultChatModel = "qwen2.5:7b"
const DefaultEmbeddingModel = "nomic-embed-text"
const discoveryLimit = 16 << 20

// defaultModels selects already installed Ollama models. With an explicit Space
// it only constructs the adapter. Otherwise it discovers the installed digest
// and output dimensions, so persistent vectors do not silently mix model spaces.
func defaultModels(ctx context.Context, config ollama.Config) (Models, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if config.ChatModel == "" {
		config.ChatModel = DefaultChatModel
	}
	if config.EmbeddingModel == "" {
		config.EmbeddingModel = DefaultEmbeddingModel
	}
	if config.Space != (embedding.Space{}) {
		return ollama.New(config)
	}
	validation := config
	validation.Space = embedding.Space{ID: "configuration-validation", Dimensions: 1, Metric: embedding.MetricCosine}
	if _, err := ollama.New(validation); err != nil {
		return nil, err
	}
	base := strings.TrimRight(config.BaseURL, "/")
	if base == "" {
		base = "http://127.0.0.1:11434"
	}
	client := &http.Client{Timeout: 2 * time.Minute}
	if config.HTTPClient != nil {
		copyClient := *config.HTTPClient
		client = &copyClient
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	var tags struct {
		Models []struct {
			Name   string
			Model  string
			Digest string
		}
	}
	if err := discoveryRequest(ctx, client, http.MethodGet, base+"/api/tags", nil, &tags); err != nil {
		return nil, fmt.Errorf("local: inspect installed Ollama models: %w", err)
	}
	find := func(name string) string {
		for _, model := range tags.Models {
			if model.Name == name || model.Name == name+":latest" || model.Model == name || model.Model == name+":latest" {
				return model.Digest
			}
		}
		return ""
	}
	digest := find(config.EmbeddingModel)
	if digest == "" || find(config.ChatModel) == "" {
		return nil, fmt.Errorf("%w: configured chat and embedding models must already be installed in Ollama; models are not downloaded", memory.ErrCapability)
	}
	var probe struct{ Embeddings [][]json.RawMessage }
	request := map[string]any{"model": config.EmbeddingModel, "input": []string{config.DocumentPrefix + "gomemory embedding dimension probe"}, "truncate": false}
	if err := discoveryRequest(ctx, client, http.MethodPost, base+"/api/embed", request, &probe); err != nil {
		return nil, fmt.Errorf("local: inspect embedding dimensions: %w", err)
	}
	if len(probe.Embeddings) != 1 || len(probe.Embeddings[0]) == 0 {
		return nil, fmt.Errorf("%w: invalid embedding dimension probe", memory.ErrInvalid)
	}
	nonzero := false
	for _, raw := range probe.Embeddings[0] {
		var value float32
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return nil, fmt.Errorf("%w: invalid embedding probe coordinate", memory.ErrInvalid)
		}
		if err := json.Unmarshal(raw, &value); err != nil || math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
			return nil, fmt.Errorf("%w: invalid embedding probe coordinate", memory.ErrInvalid)
		}
		nonzero = nonzero || value != 0
	}
	if !nonzero {
		return nil, fmt.Errorf("%w: zero embedding probe vector", memory.ErrInvalid)
	}
	dimensions := len(probe.Embeddings[0])
	identity, err := json.Marshal(struct {
		Version        string
		Model          string
		Digest         string
		Dimensions     int
		Metric         embedding.Metric
		DocumentPrefix string
		QueryPrefix    string
	}{"gomemory-local-v1", config.EmbeddingModel, digest, dimensions, embedding.MetricCosine, config.DocumentPrefix, config.QueryPrefix})
	if err != nil {
		return nil, err
	}
	hash := sha256.Sum256(identity)
	config.Space = embedding.Space{ID: "ollama:" + hex.EncodeToString(hash[:]), Dimensions: dimensions, Metric: embedding.MetricCosine}
	return ollama.New(config)
}

func discoveryRequest(ctx context.Context, client *http.Client, method, url string, input, output any) error {
	var payload []byte
	var err error
	if input != nil {
		payload, err = json.Marshal(input)
		if err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	response, err := client.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return &ollama.HTTPError{StatusCode: response.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, discoveryLimit+1))
	if err != nil {
		return err
	}
	if len(body) > discoveryLimit || bytes.Equal(bytes.TrimSpace(body), []byte("null")) {
		return fmt.Errorf("%w: invalid Ollama discovery response", memory.ErrInvalid)
	}
	var envelope struct{ Error string }
	if err := json.Unmarshal(body, &envelope); err != nil {
		return fmt.Errorf("local: decode discovery response: %w", err)
	}
	if envelope.Error != "" {
		return fmt.Errorf("local: Ollama discovery returned a service error")
	}
	if err := json.Unmarshal(body, output); err != nil {
		return fmt.Errorf("local: decode discovery response: %w", err)
	}
	return ctx.Err()
}
