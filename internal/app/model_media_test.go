package app

import (
	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/anthropic"
	"github.com/solosw/solcode/internal/attach"
	"github.com/solosw/solcode/internal/config"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMediaInputModelScope(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CACHE_HOME", dir)
	if err := os.WriteFile(filepath.Join(dir, "clip.wav"), []byte("RIFF1234WAVEfmt "), 0600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s := string(b)
		if strings.Contains(s, "solcode-media:") || strings.Contains(s, "input_audio") != strings.Contains(s, `"model":"custom"`) {
			t.Errorf("wrong capability: %s", s)
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	cfg := config.Config{APIFormat: "openai", BaseURL: srv.URL, Model: "custom", Providers: []config.ProviderConfig{{Name: "local", Models: []config.ModelConfig{{ID: "custom", AudioInput: true}, {ID: "text-only"}}}}}
	c := modelClient(cfg)
	msg := attach.UserMessage(attach.Expand("summarize @clip.wav", dir))
	for _, m := range []string{"custom", "text-only"} {
		if _, err := c.Create(t.Context(), anthropic.MessageRequest{Model: m, Messages: []sdk.MessageParam{msg}}); err != nil {
			t.Fatal(err)
		}
	}
}
