package acp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/app"
	"github.com/solosw/solcode/internal/attach"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/media"
)

func TestPromptMedia(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := t.TempDir()
	video := "\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isommp42"
	data := base64.StdEncoding.EncodeToString([]byte(video))
	path := filepath.Join(dir, "test video.mp4")
	if err := os.WriteFile(path, []byte(video), 0600); err != nil {
		t.Fatal(err)
	}
	uri := (&url.URL{Scheme: "file", Path: path}).String()
	resource, _ := json.Marshal(map[string]string{"uri": "memory:video", "mimeType": "video/mp4", "blob": data})
	for _, block := range []ContentBlock{
		{Type: "video", Data: data, MimeType: "video/mp4", Name: "../../test.mp4"},
		{Type: "resource", Resource: resource},
		{Type: "resource_link", URI: uri},
		{Type: "resource_link", URI: "data:video/mp4;base64," + data},
	} {
		prompt := promptToText([]ContentBlock{block}, dir)
		expanded := attach.Expand(prompt, dir)
		if strings.Contains(expanded.Text, data) || !strings.Contains(expanded.Text, "attached video:") {
			t.Fatal(expanded.Text)
		}
		lines := strings.Split(expanded.Text, "\n")
		ref, ok := media.Parse(lines[len(lines)-1])
		if !ok || ref.Kind != "video" {
			t.Fatal(expanded.Text)
		}
		info, err := os.Stat(ref.Path)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("%v %v", info, err)
		}
	}
}

func TestInvalidPromptMedia(t *testing.T) {
	dir := t.TempDir()
	for _, block := range []ContentBlock{
		{Type: "audio", MimeType: "audio/wav", Data: "invalid!"},
		{Type: "audio", MimeType: "video/mp4", Data: "YWJj"},
		{Type: "resource_link", URI: "file://otherhost/test.wav"},
		{Type: "video", URI: "https://example.org/test.mp4"},
	} {
		if got := promptToText([]ContentBlock{block}, dir); !strings.Contains(got, "failed to attach") {
			t.Fatal(got)
		}
	}
	if files, _ := os.ReadDir(filepath.Join(dir, ".solcode", "acp-uploads")); len(files) > 0 {
		t.Fatal(files)
	}
	outside := t.TempDir()
	root := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, ".solcode")); err != nil {
		t.Fatal(err)
	}
	if _, err := writePromptMedia(root, ".wav", "YWJj"); err == nil {
		t.Fatal("accepted upload outside project")
	}
}

func TestV2MediaRecord(t *testing.T) {
	dir, store := t.TempDir(), t.TempDir()
	client := newACPHarnessWithConfig(t, func(cfg config.Config) config.Config {
		cfg.WorkDir, cfg.Session.Dir = dir, store
		return cfg
	}, func(context.Context, *app.App, string, string, string, int, StreamEmitter) (agent.AgentResult, error) {
		return agent.AgentResult{}, nil
	})
	initializeV2Test(t, client, false)
	session := createV2TestSession(t, client, dir)
	data := base64.StdEncoding.EncodeToString([]byte("RIFF\x00\x00\x00\x00WAVEfmt "))
	v2TestPrompt(t, client, map[string]any{"sessionId": session.SessionID, "prompt": []ContentBlock{{Type: "audio", MimeType: "audio/wav", Data: data}}})
	records, err := readV2Prompts(store, session.SessionID)
	if err != nil || len(records) != 1 || len(records[0].Content) != 1 {
		t.Fatalf("records=%v err=%v", records, err)
	}
	raw := string(records[0].Content[0])
	if strings.Contains(raw, data) || !strings.Contains(raw, "acp-uploads") {
		t.Fatal(raw)
	}
}
