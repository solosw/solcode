package config

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/solosw/solcode/internal/anthropic"
	"github.com/solosw/solcode/internal/httpproxy"
)

const embeddingProbeTimeout = 5 * time.Second
const embeddingDiscoveryTimeout = 10 * time.Second

type embeddingVerification struct {
	baseURL, apiKey, model string
	dimensions             int
}

func (v *embeddingVerification) matches(c automaticCandidate, dimensions int) bool {
	return v != nil && v.baseURL == c.provider.BaseURL && v.apiKey == c.provider.APIKey && v.model == c.model.ID && v.dimensions == dimensions
}

func automaticEmbedding(e EmbeddingConfig) bool {
	return (e.Type == "" || e.Type == EmbeddingBackendAPI) && e.Model == "" && e.BaseURL == "" && e.BaseURLEnv == "" && e.APIKey == "" && e.APIKeyEnv == "" && e.ModelPath == ""
}

// Only startup probes candidates, using synthetic text rather than memory content.
func (cfg *Config) verifyAutomaticEmbedding(ctx context.Context) {
	emb := cfg.Memory.Embedding.manual()
	if !automaticEmbedding(emb) || (emb.enabledSet && !emb.Enabled) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, embeddingDiscoveryTimeout)
	defer cancel()
	httpproxy.Apply(cfg.Proxy)
	client := httpproxy.NewClient(embeddingProbeTimeout)
	defer client.CloseIdleConnections()
	cfg.embeddingVerified = nil
	for _, c := range cfg.automaticCandidates() {
		if ctx.Err() != nil {
			return
		}
		if anthropic.NormalizeFormat(c.provider.APIFormat) == anthropic.FormatAnthropic || c.model.remoteMetadata == nil || !c.model.remoteMetadata.embedding {
			continue
		}
		if probeEmbedding(ctx, client, c, emb.Dimensions) {
			cfg.embeddingVerified = &embeddingVerification{c.provider.BaseURL, c.provider.APIKey, c.model.ID, emb.Dimensions}
			return
		}
	}
}

func probeEmbedding(ctx context.Context, client *http.Client, c automaticCandidate, dimensions int) bool {
	payload := struct {
		Model      string `json:"model"`
		Input      string `json:"input"`
		Dimensions int    `json:"dimensions,omitempty"`
	}{c.model.ID, "solcode embedding compatibility check", dimensions}
	raw, err := json.Marshal(payload)
	if err != nil {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.provider.BaseURL+"/embeddings", bytes.NewReader(raw))
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+c.provider.APIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "solcode/1.0")
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, (8<<20)+1))
	if err != nil || len(body) > 8<<20 {
		return false
	}
	var result struct {
		Error json.RawMessage `json:"error"`
		Data  []struct {
			Embedding []json.RawMessage `json:"embedding"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &result) != nil || (len(result.Error) > 0 && string(result.Error) != "null") || len(result.Data) != 1 {
		return false
	}
	vector := result.Data[0].Embedding
	if len(vector) == 0 || (dimensions > 0 && len(vector) != dimensions) {
		return false
	}
	nonzero := false
	for _, raw := range vector {
		// Parse numeric JSON values only; null, booleans and quoted numbers fail.
		n, err := strconv.ParseFloat(strings.TrimSpace(string(raw)), 32)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return false
		}
		nonzero = nonzero || n != 0
	}
	return nonzero
}
