package config

import (
	"encoding/json"
	"net/url"
	"reflect"
	"sort"
	"strings"

	"github.com/solosw/solcode/internal/anthropic"
)

// Untouched automatic fields are refreshed on Normalize and never saved.
// Only actual manual edits survive serialization or a new selection.
type automaticConfig[T any] struct{ original, selected T }

func (s *automaticConfig[T]) manual(current T) T {
	value := reflect.ValueOf(&current).Elem()
	selected, original := reflect.ValueOf(s.selected), reflect.ValueOf(s.original)
	for i := 0; i < value.NumField(); i++ {
		field := value.Field(i)
		if field.CanSet() && reflect.DeepEqual(field.Interface(), selected.Field(i).Interface()) {
			field.Set(original.Field(i))
		}
	}
	return current
}

func (c ImageConfig) MarshalJSON() ([]byte, error) {
	type plain ImageConfig
	state := c.automatic
	c.automatic = nil
	if state != nil {
		c = state.manual(c)
	}
	return json.Marshal(plain(c))
}
func (c EmbeddingConfig) manual() EmbeddingConfig {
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

func (c EmbeddingConfig) MarshalJSON() ([]byte, error) {
	type plain EmbeddingConfig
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

func (c *EmbeddingConfig) UnmarshalJSON(data []byte) error {
	type plain EmbeddingConfig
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
	*c = EmbeddingConfig(value)
	return nil
}
func (c OrganizerConfig) MarshalJSON() ([]byte, error) {
	type plain OrganizerConfig
	state := c.automatic
	c.automatic = nil
	if state != nil {
		c = state.manual(c)
	}
	return json.Marshal(plain(c))
}
func (cfg *Config) resetAutomaticServices() {
	if state := cfg.Image.automatic; state != nil {
		cfg.Image.automatic = nil
		cfg.Image = state.manual(cfg.Image)
	}
	cfg.Memory.Embedding = cfg.Memory.Embedding.manual()
	cfg.Jev = cfg.Jev.manual()
	if state := cfg.Memory.Organizer.automatic; state != nil {
		cfg.Memory.Organizer.automatic = nil
		cfg.Memory.Organizer = state.manual(cfg.Memory.Organizer)
	}
}

type automaticCandidate struct {
	provider ProviderConfig
	model    ModelConfig
}

func modelPreference(id string) int {
	id = strings.ToLower(id)
	for _, word := range []string{"free", "auto"} {
		if strings.Contains(id, word) {
			return 0
		}
	}
	for i, word := range []string{"deepseek", "glm", "kimi", "gpt", "qwen", "claude", "gemini"} {
		if strings.Contains(id, word) {
			return i + 1
		}
	}
	return 8
}

func (cfg *Config) automaticCandidates() []automaticCandidate {
	providers := cfg.Providers
	if len(providers) == 0 {
		models := append([]ModelConfig(nil), cfg.legacyModels...)
		found := false
		for _, m := range models {
			if m.ID == cfg.Model {
				found = true
			}
		}
		if !found && cfg.Model != "" {
			models = append(models, ModelConfig{ID: cfg.Model})
		}
		providers = []ProviderConfig{{BaseURL: cfg.BaseURL, APIKey: cfg.APIKey, APIFormat: cfg.APIFormat, Models: models}}
	}
	var candidates []automaticCandidate
	for _, p := range providers {
		if strings.TrimSpace(p.APIKey) == "" {
			continue
		}
		if p.APIFormat == "" {
			p.APIFormat = cfg.defaultAPIFormat
		}
		endpoint, err := providerModelsEndpoint(p.BaseURL, p.APIFormat)
		if err != nil {
			continue
		}
		u, _ := url.Parse(endpoint)
		u.Path = strings.TrimSuffix(u.Path, "/models")
		p.BaseURL = u.String()
		for _, m := range p.Models {
			if m.ID != "" {
				candidates = append(candidates, automaticCandidate{p, m})
			}
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		am, bm := a.model.remoteMetadata, b.model.remoteMetadata
		ap, bp := am != nil && am.price != nil, bm != nil && bm.price != nil
		if ap != bp {
			return ap
		}
		if ap && *am.price != *bm.price {
			return *am.price < *bm.price
		}
		ar, br := modelPreference(a.model.ID), modelPreference(b.model.ID)
		if ar != br {
			return ar < br
		}
		if a.model.ID != b.model.ID {
			return a.model.ID < b.model.ID
		}
		return a.provider.Name < b.provider.Name
	})
	return candidates
}

func (cfg *Config) normalizeAutomaticServices() {
	candidates := cfg.automaticCandidates()
	cfg.normalizeAutomaticJev(candidates)
	imageOriginal, embOriginal, orgOriginal := cfg.Image, cfg.Memory.Embedding, cfg.Memory.Organizer
	imageAuto := cfg.Image.Model == "" && cfg.Image.BaseURL == "" && cfg.Image.BaseURLEnv == "" && cfg.Image.APIKey == "" && cfg.Image.APIKeyEnv == "" && cfg.Image.EditModel == ""
	embAuto := automaticEmbedding(embOriginal)
	if embAuto {
		cfg.Memory.Embedding.Enabled = false
	}
	orgAuto := orgOriginal.Runtime == "" && orgOriginal.Model == "" && orgOriginal.ModelPath == "" && orgOriginal.BaseURL == "" && orgOriginal.BaseURLEnv == "" && orgOriginal.APIKey == "" && orgOriginal.APIKeyEnv == ""
	for _, c := range candidates {
		m, p := c.model, c.provider
		meta := m.remoteMetadata
		nonAnthropic := anthropic.NormalizeFormat(p.APIFormat) != anthropic.FormatAnthropic
		img := &cfg.Image
		if imageAuto && img.Model == "" && nonAnthropic && meta != nil && meta.image && (img.Enabled == nil || *img.Enabled) {
			img.Model, img.BaseURL, img.APIKey = m.ID, p.BaseURL, p.APIKey
		}
		emb := &cfg.Memory.Embedding
		if embAuto && nonAnthropic && meta != nil && meta.embedding {
			verified := cfg.embeddingVerified.matches(c, embOriginal.Dimensions)
			if emb.Model == "" || verified {
				emb.Model, emb.BaseURL, emb.APIKey = m.ID, p.BaseURL, p.APIKey
				emb.Enabled = verified && (!embOriginal.enabledSet || embOriginal.Enabled)
			}
		}
		org := &cfg.Memory.Organizer
		if orgAuto && org.Model == "" && org.Enabled && (meta == nil || !meta.nonChat) {
			org.Runtime, org.Model, org.BaseURL, org.APIKey, org.APIFormat = OrganizerRuntimeAPI, m.ID, p.BaseURL, p.APIKey, p.APIFormat
		}
	}
	cfg.normalizeImage()
	cfg.normalizeEmbedding()
	cfg.normalizeOrganizer()
	if imageAuto {
		cfg.Image.automatic = &automaticConfig[ImageConfig]{imageOriginal, cfg.Image}
	}
	if embAuto {
		cfg.Memory.Embedding.automatic = &automaticConfig[EmbeddingConfig]{embOriginal, cfg.Memory.Embedding}
	}
	if orgAuto {
		cfg.Memory.Organizer.automatic = &automaticConfig[OrganizerConfig]{orgOriginal, cfg.Memory.Organizer}
	}
}
