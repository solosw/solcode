package ollama

import (
	"context"
	"encoding/json"
	"errors"
	memory "github.com/solosw/gomemory"
	"net/http"
	"testing"
)

func TestChatContextWindowOption(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Options map[string]any }
		if json.NewDecoder(r.Body).Decode(&body) != nil || body.Options["num_ctx"] != float64(32768) {
			t.Error("missing configured context window")
		}
		chatReply(w, `{}`)
	})
	config := testConfig(client.baseURL)
	config.ContextWindow = 32768
	configured, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := configured.ChatJSON(context.Background(), []Message{{Role: "user", Content: "select"}}, nil); err != nil {
		t.Fatal(err)
	}
	config.ContextWindow = -1
	if _, err := New(config); !errors.Is(err, memory.ErrInvalid) {
		t.Fatal("negative context accepted")
	}
}
func TestChatJSONNativeFormat(t *testing.T) {
	for _, schema := range []json.RawMessage{nil, json.RawMessage(`{"type":"object","properties":{"scores":{"type":"array"}}}`)} {
		client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			var payload map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			if len(schema) == 0 {
				if string(payload["format"]) != `"json"` {
					t.Errorf("format %s", payload["format"])
				}
			} else {
				var object map[string]any
				if json.Unmarshal(payload["format"], &object) != nil || object["type"] != "object" {
					t.Errorf("not schema object: %s", payload["format"])
				}
			}
			chatReply(w, `{"scores":[]}`)
		})
		got, err := client.ChatJSON(context.Background(), []Message{{Role: "user", Content: "JSON please"}}, schema)
		if err != nil || got != `{"scores":[]}` {
			t.Fatalf("%q %v", got, err)
		}
	}
}
func TestChatJSONRejectsInvalidWithoutRequest(t *testing.T) {
	calls := 0
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { calls++; chatReply(w, `{}`) })
	for _, schema := range []string{"null", "[]", `"json"`, "{", "{} {}"} {
		if _, err := client.ChatJSON(context.Background(), []Message{{Role: "user", Content: "JSON"}}, json.RawMessage(schema)); !errors.Is(err, memory.ErrInvalid) {
			t.Fatal(schema, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.ChatJSON(ctx, []Message{{Role: "user", Content: "JSON"}}, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatal(calls)
	}
}
func TestChatJSONRejectsUnstructuredResponse(t *testing.T) {
	for _, body := range []string{"null", "[]", "text", "{} {}"} {
		client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { chatReply(w, body) })
		if _, err := client.ChatJSON(context.Background(), []Message{{Role: "user", Content: "JSON"}}, nil); !errors.Is(err, memory.ErrInvalid) {
			t.Fatal(body, err)
		}
	}
}
