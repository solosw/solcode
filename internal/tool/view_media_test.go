package tool

import (
	"context"
	"encoding/json"
	"github.com/solosw/solcode/internal/media"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestViewMediaBatch(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CACHE_HOME", dir)
	if err := os.WriteFile(filepath.Join(dir, "clip.wav"), []byte("RIFF1234WAVEfmt "), 0600); err != nil {
		t.Fatal(err)
	}
	view := NewViewTool()
	u := &UseContext{WorkDir: dir, BatchLookup: func(string) Tool { return view }}
	u.BatchDispatch = func(ctx context.Context, name string, in json.RawMessage) (*ContentBlock, error) {
		return view.Invoke(ctx, u, in)
	}
	for _, tc := range []struct {
		tool  Tool
		input string
	}{
		{view, `{"path":"clip.wav"}`},
		{NewBatchToolWithPTC(DefaultBatchLimits, false), `{"operations":[{"tool":"View","input":{"path":"clip.wav"}}]}`},
		{NewBatchToolWithPTC(DefaultBatchLimits, true), `{"code":"console.log(await tools.View({path:'clip.wav'}))"}`},
	} {
		b, err := tc.tool.Invoke(t.Context(), u, json.RawMessage(tc.input))
		if err != nil || b == nil || b.IsError {
			t.Fatalf("%v %+v", err, b)
		}
		lines := strings.Split(b.Text, "\n")
		ref, ok := media.Parse(lines[len(lines)-1])
		if !ok || ref.Kind != "audio" || strings.Count(b.Text, "[solcode-media:") != 1 {
			t.Fatal(b.Text)
		}
	}
}
