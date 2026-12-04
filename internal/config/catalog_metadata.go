package config

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

// Catalog metadata is runtime-only; a model listing is not a settings override.
type catalogMetadata struct {
	image, embedding, nonChat    bool
	imageInput, imageOutput, jev bool
	classificationKnown          bool
	description                  string
	price                        *float64
}

func parseCatalogMetadata(raw json.RawMessage, id string) *catalogMetadata {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	meta := catalogMetadata{}
	_ = json.Unmarshal(fields["description"], &meta.description)
	mark := func(key, value string) {
		value = strings.ToLower(strings.TrimSpace(value))
		if key == "supported_endpoints" {
			switch value {
			case "images", "images/generations", "/images/generations", "/v1/images/generations":
				meta.image, meta.imageOutput, meta.classificationKnown = true, true, true
			case "chat/completions", "/chat/completions", "/v1/chat/completions", "responses", "/responses", "/v1/responses":
				meta.classificationKnown = true
			}
		}
		switch value {
		case "image_generation", "image-generation", "text-to-image", "images":
			meta.nonChat, meta.imageOutput, meta.classificationKnown = true, true, true
		case "embedding", "embeddings", "text-embedding", "feature-extraction", "/embeddings", "/v1/embeddings":
			meta.embedding, meta.classificationKnown = true, true
		case "systemone", "system-one", "system_one", "jev", "/systemone", "/v1/systemone":
			meta.jev, meta.nonChat, meta.classificationKnown = true, true, true
		case "rerank", "reranking", "speech", "transcription", "text-to-speech", "video_generation", "classification":
			meta.nonChat, meta.classificationKnown = true, true
		case "chat", "text-generation", "text_generation":
			meta.classificationKnown = true
		}
	}
	for _, key := range []string{"task", "type", "capabilities", "tasks", "supported_endpoints"} {
		var word string
		if json.Unmarshal(fields[key], &word) == nil {
			mark(key, word)
			continue
		}
		var words []string
		if json.Unmarshal(fields[key], &words) == nil {
			for _, word := range words {
				mark(key, word)
			}
			continue
		}
		var flags map[string]bool
		if json.Unmarshal(fields[key], &flags) == nil {
			for word, enabled := range flags {
				if enabled {
					mark(key, word)
				}
			}
		}
	}
	var architecture struct {
		InputModalities  []string `json:"input_modalities"`
		OutputModalities []string `json:"output_modalities"`
	}
	_ = json.Unmarshal(fields["architecture"], &architecture)
	var inputs, outputs []string
	_ = json.Unmarshal(fields["input_modalities"], &inputs)
	_ = json.Unmarshal(fields["output_modalities"], &outputs)
	for _, input := range append(inputs, architecture.InputModalities...) {
		if strings.EqualFold(strings.TrimSpace(input), "image") {
			meta.imageInput = true
		}
	}
	// Output modalities describe capability, not the HTTP endpoint. Image
	// generators on chat completions must not be sent to the Images API.
	for _, output := range append(outputs, architecture.OutputModalities...) {
		switch strings.ToLower(strings.TrimSpace(output)) {
		case "image":
			meta.imageOutput, meta.nonChat, meta.classificationKnown = true, true, true
		case "embedding", "embeddings", "vector", "vectors":
			meta.embedding, meta.classificationKnown = true, true
		case "audio", "video":
			meta.nonChat, meta.classificationKnown = true, true
		case "text":
			meta.classificationKnown = true
		}
	}
	name := strings.ToLower(id)
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	if name == "jev" || strings.HasPrefix(name, "jev-") || strings.HasPrefix(name, "jev_") {
		meta.jev, meta.nonChat, meta.classificationKnown = true, true, true
	}
	for _, prefix := range []string{"gpt-image-", "dall-e-", "imagen-", "imagen_", "stable-diffusion", "stable_diffusion", "flux.", "flux-", "sdxl", "playground-v2", "recraft-"} {
		if strings.HasPrefix(name, prefix) {
			meta.image, meta.imageOutput, meta.classificationKnown = true, true, true
		}
	}
	for _, prefix := range []string{"text-embedding-", "embedding-", "embeddings-", "jina-embeddings-", "jina-clip-v2", "bge-m3", "bge-large-", "bge-base-", "bge-small-", "bge-code-v1", "gte-", "e5-", "multilingual-e5-", "snowflake-arctic-embed", "nomic-embed-", "qwen3-embedding-", "embeddinggemma", "voyage-", "cohere-embed-", "mxbai-embed-", "granite-embedding"} {
		if strings.HasPrefix(name, prefix) {
			meta.embedding, meta.classificationKnown = true, true
		}
	}
	meta.nonChat = meta.nonChat || meta.image || meta.embedding
	meta.price = catalogPrice(fields["pricing"])
	if !meta.image && !meta.embedding && !meta.nonChat && !meta.imageInput && !meta.classificationKnown && meta.description == "" && meta.price == nil {
		return nil
	}
	return &meta
}

// OpenRouter-style prompt/completion prices are USD per token. Other schemas
// must state their currency and unit rather than silently mixing price scales.
func catalogPrice(raw json.RawMessage) *float64 {
	var p map[string]json.RawMessage
	if json.Unmarshal(raw, &p) != nil {
		return nil
	}
	var currency, unit string
	_ = json.Unmarshal(p["currency"], &currency)
	_ = json.Unmarshal(p["unit"], &unit)
	if currency != "" && !strings.EqualFold(currency, "USD") {
		return nil
	}
	in, out := p["prompt"], p["completion"]
	scale := 1.0
	if len(in) == 0 || len(out) == 0 {
		in, out = p["input"], p["output"]
		if !strings.EqualFold(currency, "USD") || unit == "" {
			return nil
		}
	}
	switch strings.ToLower(unit) {
	case "", "per_token":
	case "per_million_tokens":
		scale = 1e-6
	case "per_thousand_tokens":
		scale = 1e-3
	default:
		return nil
	}
	number := func(raw json.RawMessage) (float64, bool) {
		v, err := strconv.ParseFloat(strings.Trim(string(raw), `"`), 64)
		return v, err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
	}
	a, okA := number(in)
	b, okB := number(out)
	if !okA || !okB {
		return nil
	}
	price := (a + b) * scale
	if math.IsInf(price, 0) {
		return nil
	}
	return &price
}
