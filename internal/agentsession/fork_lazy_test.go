package agentsession

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/session"
)

func TestForkIDMatchesLazyArchive(t *testing.T) {
	data := []byte(`{"metadata":{"id":"main"},"compression":{"version":1,"sources":[{"ref":"m1","message":{"role":"user","content":[{"type":"text","text":"escaped \u003carchive\u003e \n \u4e2d","future_field":{"enabled":true}}],"future_message":"retained"}}],"blocks":[{"ref":"b1","summary":"summary","children":["m1"],"level":1}],"active":["b1"]}}`)
	var eager session.Session
	if err := json.Unmarshal(data, &eager); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	lazy, err := session.NewFileStore(dir).Load(t.Context(), "main")
	if err != nil {
		t.Fatal(err)
	}
	want, err := forkID(agent.Snapshot{Messages: eager.Messages, Compression: eager.Compression})
	if err != nil {
		t.Fatal(err)
	}
	got, err := forkID(agent.Snapshot{Messages: lazy.Messages, Compression: lazy.Compression})
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("lazy fork ID %q != eager %q", got, want)
	}
}
