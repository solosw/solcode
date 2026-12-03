package config

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestCatalogJevBoundsClassificationBatch(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var request struct {
			Questions map[string]any `json:"questions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		if len(request.Questions) != catalogClassificationLimit {
			t.Errorf("batch has %d questions", len(request.Questions))
		}
		fmt.Fprint(w, `{"answers":{}}`)
	}))
	defer server.Close()
	cfg := Default()
	cfg.Jev = JevConfig{Enabled: true, APIKey: "key", BaseURL: server.URL}
	provider := ProviderConfig{Name: "p", APIFormat: "openai", APIKey: "key", BaseURL: server.URL}
	for i := 0; i < catalogClassificationLimit+10; i++ {
		provider.Models = append(provider.Models, ModelConfig{ID: fmt.Sprintf("opaque-%d", i)})
	}
	cfg.Providers = []ProviderConfig{provider}
	cfg.classifyCatalogModels(t.Context())
	if calls.Load() != 1 {
		t.Fatalf("classification made %d requests", calls.Load())
	}
	for _, m := range cfg.Providers[0].Models {
		if m.remoteMetadata != nil {
			t.Fatal("unanswered question changed metadata")
		}
	}
}
