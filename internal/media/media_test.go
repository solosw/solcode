package media

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMediaReferenceIntegrity(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CACHE_HOME", dir)
	p := filepath.Join(dir, "sample.mp4")
	save := func(text string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	save("invalid text")
	if _, err := New(p); err == nil {
		t.Fatal("invalid header accepted")
	}
	save("1234ftypisom")
	token, err := New(p)
	if err != nil {
		t.Fatal(err)
	}
	r, ok := Parse(token)
	if !ok || r.MIME != "video/mp4" || strings.Contains(token, p) {
		t.Fatal(token, r)
	}
	for _, bad := range []string{token + " comment", prefix + p + "]", prefix + "../../" + strings.Repeat("A", 26) + "]"} {
		if _, ok := Parse(bad); ok {
			t.Fatal(bad)
		}
	}
	save("1234ftypmp42")
	if _, err := Read(r); err == nil {
		t.Fatal("changed bytes accepted")
	}
}
