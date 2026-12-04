package tool

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
)

func TestHashBytesStable(t *testing.T) {
	a := HashBytes([]byte("hello"))
	b := HashBytes([]byte("hello"))
	c := HashBytes([]byte("world"))
	if a == "" || a != b {
		t.Fatalf("hash unstable: %q vs %q", a, b)
	}
	if a == c {
		t.Fatal("different content produced same hash")
	}
}

func TestSnapshotAndDiffFingerprints(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "node_modules"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "node_modules", "x.js"), []byte("skip"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "bin.dat"), []byte{0, 1, 2, 3}, 0o644); err != nil {
		t.Fatal(err)
	}

	before, err := SnapshotWorkDir(root, FingerprintOptions{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := before["a.txt"]; !ok {
		t.Fatalf("missing a.txt in %#v", before)
	}
	if _, ok := before["node_modules/x.js"]; ok {
		t.Fatal("node_modules should be skipped")
	}
	if _, ok := before["bin.dat"]; ok {
		t.Fatal("binary should be skipped")
	}

	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "b.txt"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	cPath := filepath.Join(root, "c.txt")
	if err := os.WriteFile(cPath, []byte("soon-gone"), 0o644); err != nil {
		t.Fatal(err)
	}
	mid, err := SnapshotWorkDir(root, FingerprintOptions{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(cPath); err != nil {
		t.Fatal(err)
	}
	after, err := SnapshotWorkDir(root, FingerprintOptions{}, false)
	if err != nil {
		t.Fatal(err)
	}

	changes := DiffFingerprints(before, mid)
	byPath := map[string]*string{}
	for _, ch := range changes {
		byPath[ch.Path] = ch.Content
	}
	if content, ok := byPath["a.txt"]; !ok || content == nil || *content != "v1" {
		t.Fatalf("a.txt change = %v ok=%v", content, ok)
	}
	if content, ok := byPath["b.txt"]; !ok || content != nil {
		t.Fatalf("b.txt should be created (nil content), got %v ok=%v", content, ok)
	}

	del := DiffFingerprints(mid, after)
	foundDel := false
	for _, ch := range del {
		if ch.Path == "c.txt" {
			foundDel = true
			if ch.Content == nil || *ch.Content != "soon-gone" {
				t.Fatalf("c.txt delete content = %#v", ch.Content)
			}
		}
	}
	if !foundDel {
		t.Fatalf("expected c.txt delete in %#v", del)
	}
}

func TestSnapshotWorkDirPreservesContentsAndBinaryProbe(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"a-large.txt":     strings.Repeat("large file content\n", 4096),
		"b-small.txt":     "independent small file",
		"c-empty.txt":     "",
		"d-binary.dat":    strings.Repeat("a", 7999) + "\x00" + "skip",
		"e-late-null.dat": strings.Repeat("a", 8000) + "\x00" + "still text by the existing probe",
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, keepContent := range []bool{true, false} {
		snapshot, err := SnapshotWorkDir(root, FingerprintOptions{}, keepContent)
		if err != nil {
			t.Fatal(err)
		}
		if len(snapshot) != len(files)-1 {
			t.Fatalf("snapshot has %d files", len(snapshot))
		}
		if _, ok := snapshot["d-binary.dat"]; ok {
			t.Fatal("NUL in first 8000 bytes must be rejected")
		}
		for name, text := range files {
			if name == "d-binary.dat" {
				continue
			}
			fp := snapshot[name]
			if !fp.Exists || fp.Hash != HashBytes([]byte(text)) {
				t.Fatalf("incorrect fingerprint for %s", name)
			}
			if keepContent {
				if fp.Content == nil || *fp.Content != text {
					t.Fatalf("original content lost for %s", name)
				}
			} else if fp.Content != nil {
				t.Fatalf("hash-only snapshot retained %s", name)
			}
		}
	}
}

func TestSnapshotWorkDirContentSink(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"a.txt": strings.Repeat("large first value\n", 10000),
		"b.txt": "small",
		"c.txt": "",
		"d.txt": strings.Repeat("a", 7999) + "\x00",
		"e.txt": strings.Repeat("a", 8000) + "\x00",
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	saved := map[string]string{}
	snapshot, err := SnapshotWorkDir(root, FingerprintOptions{ContentSink: func(path string, body io.Reader) error {
		data, err := io.ReadAll(body)
		saved[path] = string(data)
		return err
	}}, true)
	if err != nil || len(snapshot) != len(files)-1 {
		t.Fatalf("snapshot=%+v err=%v", snapshot, err)
	}
	if _, ok := saved["d.txt"]; ok {
		t.Fatal("binary probe sent rejected content to sink")
	}
	for path, fp := range snapshot {
		if !fp.Exists || fp.Hash != HashBytes([]byte(files[path])) || saved[path] != files[path] {
			t.Fatalf("streamed bytes or hash incorrect for %s", path)
		}
		if fp.Content != nil {
			t.Fatal("disk-backed snapshot retained file contents")
		}
	}
	failure := errors.New("disk full")
	calls := 0
	snapshot, err = SnapshotWorkDir(root, FingerprintOptions{ContentSink: func(_ string, body io.Reader) error {
		calls++
		if calls == 2 {
			_, err := io.Copy(fingerprintErrorWriter{failure}, body)
			return err
		}
		_, err := io.Copy(io.Discard, body)
		return err
	}}, true)
	if !errors.Is(err, failure) || len(snapshot) != 0 {
		t.Fatalf("failed sink produced valid snapshot: %+v err=%v", snapshot, err)
	}
}

type fingerprintErrorWriter struct{ err error }

func (w fingerprintErrorWriter) Write([]byte) (int, error) { return 0, w.err }

func TestFingerprintReaderDistinguishesReadAndWriteErrors(t *testing.T) {
	failure := errors.New("read failed")
	source := fingerprintReader{Reader: io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(failure))}
	if _, err := io.Copy(io.Discard, &source); !errors.Is(err, failure) || !errors.Is(source.err, failure) {
		t.Fatalf("source failure lost: copy=%v source=%v", err, source.err)
	}
	source = fingerprintReader{Reader: strings.NewReader("content")}
	if _, err := io.Copy(fingerprintErrorWriter{failure}, &source); !errors.Is(err, failure) || source.err != nil {
		t.Fatalf("sink failure misclassified: copy=%v source=%v", err, source.err)
	}
}

func TestSnapshotWorkDirReportsUnavailablePaths(t *testing.T) {
	root := t.TempDir()
	for name, body := range map[string]string{"a.txt": "small", "binary.txt": "\x00", "large.txt": strings.Repeat("x", 1025), ".hidden": "hidden"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{"node_modules", "checkpoint"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(root, "missing"), filepath.Join(root, "broken.txt")); err != nil {
		t.Fatal(err)
	}
	unknown, ignored := map[string]bool{}, map[string]bool{}
	snapshot, err := SnapshotWorkDir(root, FingerprintOptions{MaxBytes: 1024, ExcludeDir: filepath.Join(root, "checkpoint"), Unavailable: func(path string) { unknown[path] = true }, Ignored: func(path string) { ignored[path] = true }}, false)
	if err != nil || len(snapshot) != 1 || !snapshot["a.txt"].Exists {
		t.Fatalf("snapshot=%v err=%v", snapshot, err)
	}
	for _, path := range []string{".hidden", "binary.txt", "large.txt", "node_modules", "checkpoint"} {
		if !ignored[path] || unknown[path] {
			t.Fatalf("ignored path misclassified %q: ignored=%v unknown=%v", path, ignored, unknown)
		}
	}
	if !unknown["broken.txt"] || ignored["broken.txt"] {
		t.Fatalf("scan error misclassified: ignored=%v unknown=%v", ignored, unknown)
	}
	unknown = map[string]bool{}
	if _, err := SnapshotWorkDir(root, FingerprintOptions{MaxFiles: 1, Unavailable: func(path string) { unknown[path] = true }}, false); err != nil {
		t.Fatal(err)
	}
	if !unknown["."] {
		t.Fatalf("capped scan claims missing paths are known: %v", unknown)
	}
}

func TestFingerprintPathIgnoredWithoutExistingFiles(t *testing.T) {
	root := t.TempDir()
	store := filepath.Join(root, "sessions", "main.ckpt")
	for _, path := range []string{".gitignore", ".github/workflows/ci.yml", "node_modules/new.js", "src/build/new.txt", "image.png", "sessions/main.ckpt/new.txt"} {
		if !FingerprintPathIgnored(root, path, store) {
			t.Errorf("not ignored: %s", path)
		}
	}
	for _, path := range []string{"src/main.go", "fixtures/example.ckpt/config.txt", "new.txt"} {
		if FingerprintPathIgnored(root, path, store) {
			t.Errorf("unexpectedly ignored: %s", path)
		}
	}
}

func BenchmarkSnapshotWorkDir(b *testing.B) {
	root := b.TempDir()
	content := []byte(strings.Repeat("file content\n", 10000))
	for i := 0; i < 8; i++ {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("file-%d.txt", i)), content, 0o600); err != nil {
			b.Fatal(err)
		}
	}
	for _, keepContent := range []bool{false, true} {
		b.Run(fmt.Sprintf("keepContent=%t", keepContent), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := SnapshotWorkDir(root, FingerprintOptions{}, keepContent); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestFingerprintCheckpointToolBashOnly(t *testing.T) {
	if !FingerprintCheckpointTool(BashToolName) {
		t.Fatal("Bash should use fingerprint checkpoints")
	}
	if FingerprintCheckpointTool(WriteToolName) {
		t.Fatal("Write should stay on path-based capture")
	}
	if CheckpointableFileTool(BashToolName) {
		t.Fatal("Bash must not be path-checkpointable")
	}
}
