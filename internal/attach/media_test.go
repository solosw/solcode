package attach

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/solosw/solcode/internal/media"
)

func TestMediaAttachment(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := t.TempDir()
	audio := "RIFF\x26\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x40\x1f\x00\x00\x80\x3e\x00\x00\x02\x00\x10\x00data\x02\x00\x00\x00\x00\x00"
	if err := os.WriteFile(filepath.Join(dir, "test clip.WAV"), []byte(audio), 0600); err != nil {
		t.Fatal(err)
	}
	expanded := Expand(`describe @"test clip.WAV" @"test clip.WAV"`, dir)
	msg := UserMessage(expanded)
	if len(msg.Content) != 1 || msg.Content[0].OfText == nil || !strings.Contains(expanded.Text, "attached audio:") {
		t.Fatal(expanded.Text)
	}
	count := 0
	for _, line := range strings.Split(msg.Content[0].OfText.Text, "\n") {
		ref, ok := media.Parse(line)
		if !ok {
			continue
		}
		count++
		data, err := media.Read(ref)
		if err != nil || string(data) != audio || ref.Kind != "audio" {
			t.Fatalf("bad reference: %+v %v", ref, err)
		}
	}
	if count != 1 {
		t.Fatal(expanded.Text)
	}
}

func TestMediaSizeLimit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "large.wav")
	if err := os.WriteFile(path, []byte("RIFF....WAVE"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, media.MaxBytes+1); err != nil {
		t.Fatal(err)
	}
	if got := Expand("@large.wav", dir).Text; !strings.Contains(got, "failed to attach audio") {
		t.Fatal(got)
	}
}

func TestMediaOutsideProject(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "clip.mp4")
	if err := os.WriteFile(outside, []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "linked.mp4")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{outside, "linked.mp4"} {
		got := Expand("@\""+path+"\"", dir).Text
		if !strings.Contains(got, "outside the working directory") {
			t.Fatal(got)
		}
	}
}
