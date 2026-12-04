package config

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/solosw/solcode/internal/anthropic"
	"github.com/solosw/solcode/internal/httpproxy"
	"github.com/solosw/solcode/internal/systemone"
)

func (c JevConfig) manual() JevConfig {
	state := c.automatic
	c.automatic = nil
	if state != nil {
		if c.Enabled != state.selected.Enabled {
			c.enabledSet = true
		}
		c = state.manual(c)
	}
	return c
}

func (c JevConfig) MarshalJSON() ([]byte, error) {
	type plain JevConfig
	c = c.manual()
	var enabled *bool
	if c.enabledSet || c.Enabled {
		enabled = &c.Enabled
	}
	return json.Marshal(struct {
		plain
		Enabled *bool `json:"enabled,omitempty"`
	}{plain(c), enabled})
}

func (c *JevConfig) UnmarshalJSON(data []byte) error {
	type plain JevConfig
	value := plain(c.manual())
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if raw, ok := fields["enabled"]; ok && string(raw) != "null" {
		value.enabledSet = true
	}
	*c = JevConfig(value)
	return nil
}

func automaticJev(c JevConfig) bool {
	return (c.Type == "" || c.Type == JevBackendAPI) && c.Model == "" && c.ModelDir == "" && c.APIKey == "" && c.APIKeyEnv == "" && c.BaseURL == "" && c.BaseURLEnv == "" && (!c.enabledSet || c.Enabled)
}

func (cfg *Config) normalizeAutomaticJev(candidates []automaticCandidate) {
	original := cfg.Jev
	if !automaticJev(original) {
		return
	}
	for _, c := range candidates {
		if anthropic.NormalizeFormat(c.provider.APIFormat) == anthropic.FormatAnthropic || c.model.remoteMetadata == nil || !c.model.remoteMetadata.jev {
			continue
		}
		cfg.Jev.Enabled = true
		cfg.Jev.Type = JevBackendAPI
		cfg.Jev.Model = c.model.ID
		cfg.Jev.BaseURL = c.provider.BaseURL
		cfg.Jev.APIKey = c.provider.APIKey
		cfg.Jev.automatic = &automaticConfig[JevConfig]{original: original, selected: cfg.Jev}
		return
	}
}

const catalogClassificationLimit = 32
const catalogClassificationTimeout = 5 * time.Second

// Classification is startup-only and advisory. It never establishes Images API
// compatibility; an embedding judgment still has to pass the embedding probe.
func (cfg *Config) classifyCatalogModels(ctx context.Context) {
	if !cfg.JevEnabled() || cfg.JevType() != JevBackendAPI || ctx.Err() != nil {
		return
	}
	type target struct {
		provider, model string
		metadata        *catalogMetadata
	}
	targets := make(map[string]target)
	models := make(map[string]any)
	questions := make(map[string]systemone.Question)
	seen := make(map[string]bool)
	for _, c := range cfg.automaticCandidates() {
		meta := c.model.remoteMetadata
		if meta != nil && (meta.classificationKnown || meta.image || meta.imageOutput || meta.embedding || meta.jev || meta.nonChat) {
			continue
		}
		key := c.provider.Name + "\x00" + c.model.ID
		if seen[key] {
			continue
		}
		seen[key] = true
		id := fmt.Sprintf("model_%d", len(targets))
		description := ""
		imageInput := false
		if meta != nil {
			description = meta.description
			imageInput = meta.imageInput
		}
		models[id] = map[string]any{"id": c.model.ID, "name": c.model.DisplayName, "description": description, "image_input": imageInput}
		targets[id] = target{c.provider.Name, c.model.ID, meta}
		questions[id] = systemone.Choice("Classify models["+id+"] by its primary supported use, using only the supplied catalog evidence. Image input alone does not imply image output. Choose unknown when the evidence does not establish a use. Image generation does not establish Images API support.", map[string]string{
			"chat":             "Conversational text generation, including text answers to image input",
			"embedding":        "Produces numeric embedding vectors",
			"image_generation": "Generates images as output",
			"other":            "A specialized non-chat task such as reranking, audio or video",
			"unknown":          "Insufficient or ambiguous catalog evidence",
		})
		if len(targets) >= catalogClassificationLimit {
			break
		}
	}
	if len(targets) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, catalogClassificationTimeout)
	defer cancel()
	client := httpproxy.NewClient(catalogClassificationTimeout)
	defer client.CloseIdleConnections()
	evaluator := systemone.NewClient(systemone.Options{BaseURL: cfg.Jev.BaseURL, APIKey: cfg.Jev.APIKey, Model: cfg.Jev.Model, HTTPClient: client})
	answers, _, err := evaluator.Ask(ctx, map[string]any{"models": models}, questions)
	if err != nil {
		return
	}
	threshold := max(0.8, cfg.Jev.RouteMinConfidence)
	for id, t := range targets {
		answer, ok := answers[id]
		if !ok || answer.Type != systemone.TypeChoice || answer.Confidence < threshold || answer.Confidence > 1 {
			continue
		}
		var meta catalogMetadata
		if t.metadata != nil {
			meta = *t.metadata
		}
		switch strings.ToLower(strings.TrimSpace(answer.Choice)) {
		case "chat":
		case "embedding":
			meta.embedding = true
			meta.nonChat = true
		case "image_generation":
			meta.imageOutput = true
			meta.nonChat = true
		case "other":
			meta.nonChat = true
		default:
			continue
		}
		meta.classificationKnown = true
		apply := func(models []ModelConfig) {
			for i := range models {
				if models[i].ID == t.model {
					models[i].remoteMetadata = &meta
				}
			}
		}
		if len(cfg.Providers) == 0 {
			apply(cfg.legacyModels)
		} else {
			for i := range cfg.Providers {
				if cfg.Providers[i].Name == t.provider {
					apply(cfg.Providers[i].Models)
				}
			}
		}
	}
}
