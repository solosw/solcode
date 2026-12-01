package config

import (
	"encoding/json"
	"testing"
)

func TestImageDiscoveryRequiresCompatibleEndpoint(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "chat-env-key")
	t.Setenv("OPENAI_BASE_URL", "https://chat.invalid/v1")
	t.Setenv("OPENAI_IMAGE_BASE_URL", "")
	for _, tc := range []struct {
		name, raw, id string
		want          bool
	}{
		{"no positive capability", `{}`, "gpt-chat", false},
		{"output images", `{"output_modalities":["image"]}`, "private", false},
		{"chat image generation", `{"tasks":["image_generation"],"supported_endpoints":["chat/completions"],"architecture":{"output_modalities":["image"]}}`, "private", false},
		{"Images API", `{"supported_endpoints":["/v1/images/generations"]}`, "private", true},
		{"known GPT image", `{}`, "gpt-image-2", true},
		{"known DALL-E", `{}`, "dall-e-3", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Default()
			cfg.Provider, cfg.Model = "p", "main"
			cfg.Providers = []ProviderConfig{{Name: "p", APIFormat: "openai", APIKey: "catalog-key", BaseURL: "https://catalog.invalid/v1", Models: []ModelConfig{
				{Name: "main", ID: "main"}, {Name: "candidate", ID: tc.id, remoteMetadata: parseCatalogMetadata(json.RawMessage(tc.raw), tc.id)},
			}}}
			for range 2 {
				if err := cfg.Normalize(); err != nil {
					t.Fatal(err)
				}
				if cfg.ImageEnabled() != tc.want {
					t.Fatalf("ImageEnabled=%v, want %v", cfg.ImageEnabled(), tc.want)
				}
				if !tc.want && (cfg.Image.Model != "" || cfg.Image.APIKey != "" || cfg.Image.BaseURL != "") {
					t.Fatal("empty automatic image config inherited chat credentials")
				}
			}
		})
	}
}

func TestExplicitImageConfigKeepsConventionalEnvironmentFallback(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "chat-env-key")
	t.Setenv("OPENAI_BASE_URL", "https://chat.invalid/v1")
	t.Setenv("OPENAI_IMAGE_BASE_URL", "")
	cfg := Default()
	cfg.Image.Model = "manual-model"
	cfg.normalizeImage()
	if !cfg.ImageEnabled() || cfg.Image.APIKey != "chat-env-key" || cfg.Image.BaseURL != "https://chat.invalid/v1" {
		t.Fatal("manual image fallback changed")
	}
}

func TestAutomaticImageExplicitFalsePointerSurvivesNormalize(t *testing.T) {
	for _, initialPointer := range []bool{false, true} {
		cfg := Default()
		cfg.Provider, cfg.Model = "p", "main"
		cfg.Providers = []ProviderConfig{{Name: "p", APIFormat: "openai", APIKey: "key", Models: []ModelConfig{{Name: "main", ID: "main"}, {Name: "image", ID: "gpt-image-2", remoteMetadata: parseCatalogMetadata(json.RawMessage(`{}`), "gpt-image-2")}}}}
		if initialPointer {
			enabled := true
			cfg.Image.Enabled = &enabled
		}
		if err := cfg.Normalize(); err != nil {
			t.Fatal(err)
		}
		if cfg.Image.Enabled == nil {
			disabled := false
			cfg.Image.Enabled = &disabled
		} else {
			*cfg.Image.Enabled = false
		}
		if err := cfg.Normalize(); err != nil {
			t.Fatal(err)
		}
		if cfg.ImageEnabled() || cfg.Image.Enabled == nil || *cfg.Image.Enabled {
			t.Fatal("explicit false pointer was undone")
		}
	}
}
