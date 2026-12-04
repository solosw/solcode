package checkpoint

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
)

func TestStoreCaptureDedupAndRestore(t *testing.T) {
	work := t.TempDir()
	sessionDir := t.TempDir()
	store, err := NewStore(sessionDir, "main", work, 10)
	if err != nil {
		t.Fatal(err)
	}

	turn0, err := store.BeginTurn("first edit")
	if err != nil || turn0 != 0 {
		t.Fatalf("BeginTurn = %d, %v", turn0, err)
	}
	original := "hello"
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	content := original
	if err := store.Capture("a.txt", &content); err != nil {
		t.Fatal(err)
	}
	// Second capture same path in same turn must be ignored.
	changed := "ignored"
	if err := store.Capture("a.txt", &changed); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("mutated"), 0o644); err != nil {
		t.Fatal(err)
	}

	turn1, err := store.BeginTurn("create file")
	if err != nil || turn1 != 1 {
		t.Fatalf("BeginTurn = %d, %v", turn1, err)
	}
	if err := store.Capture("b.txt", nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "b.txt"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}

	cp, err := store.Load(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(cp.Files) != 1 || cp.Files[0].Content == nil || *cp.Files[0].Content != original {
		t.Fatalf("turn0 files = %#v", cp.Files)
	}

	result, err := store.RestoreFiles(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Restored) != 1 || result.Restored[0] != "a.txt" {
		t.Fatalf("restored = %#v", result.Restored)
	}
	if len(result.Deleted) != 1 || result.Deleted[0] != "b.txt" {
		t.Fatalf("deleted = %#v", result.Deleted)
	}
	got, err := os.ReadFile(filepath.Join(work, "a.txt"))
	if err != nil || string(got) != original {
		t.Fatalf("a.txt = %q err=%v", got, err)
	}
	if _, err := os.Stat(filepath.Join(work, "b.txt")); !os.IsNotExist(err) {
		t.Fatalf("b.txt should be deleted, err=%v", err)
	}
}

func TestStoreDiskBaselineLifecycle(t *testing.T) {
	work := t.TempDir()
	store, err := NewStore(t.TempDir(), "main", work, 1)
	if err != nil {
		t.Fatal(err)
	}
	turn, err := store.BeginTurn("first")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"a.txt", "b.txt", "c.txt"} {
		if err := store.SaveBaseline(turn, path, strings.NewReader("original "+path)); err != nil {
			t.Fatal(err)
		}
	}
	if files := store.TurnFiles(turn); len(files) != 0 {
		t.Fatal("unchanged baseline files were captured")
	}
	for _, path := range []string{"a.txt", "b.txt"} {
		if err := store.CaptureBaseline(turn, path, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Uncapture("a.txt"); err != nil {
		t.Fatal(err)
	}
	if err := store.CaptureBaseline(turn, "c.txt", true); err != nil {
		t.Fatal(err)
	}
	if err := store.EndTurn(turn); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(store.turnDir(turn), "baseline")); !os.IsNotExist(err) {
		t.Fatalf("baseline not cleaned: %v", err)
	}
	cp, err := store.Load(turn)
	if err != nil || len(cp.Files) != 2 {
		t.Fatalf("checkpoint=%+v err=%v", cp, err)
	}
	for _, file := range cp.Files {
		if file.Content == nil || *file.Content != "original "+file.Path {
			t.Fatalf("payload lost or overwritten after uncapture: %+v", file)
		}
	}
	next, err := store.BeginTurn("next")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveBaseline(next, "next.txt", strings.NewReader("next")); err != nil {
		t.Fatal(err)
	}
	if err := store.EndTurn(turn); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(store.baselinePath(next, "next.txt")); err != nil {
		t.Fatalf("old cleanup deleted new baseline: %v", err)
	}
	if _, err := os.Stat(store.turnDir(turn)); !os.IsNotExist(err) {
		t.Fatalf("retention did not prune old turn: %v", err)
	}
	if err := store.CaptureBaseline(turn, "a.txt", true); err == nil {
		t.Fatal("stale turn captured into newer checkpoint")
	}
	if err := store.EndTurn(next); err != nil {
		t.Fatal(err)
	}
}

func TestStoreStreamingBaselineRestoreAndReadFailure(t *testing.T) {
	work := t.TempDir()
	store, err := NewStore(t.TempDir(), "main", work, 10)
	if err != nil {
		t.Fatal(err)
	}
	turn, err := store.BeginTurn("streamed originals")
	if err != nil {
		t.Fatal(err)
	}
	originals := map[string]string{"large.txt": strings.Repeat("original bytes\n", 10000), "empty.txt": ""}
	for path, text := range originals {
		// A plain Reader exercises the streaming copy, including multiple blocks.
		if err := store.SaveBaseline(turn, path, struct{ io.Reader }{strings.NewReader(text)}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work, path), []byte("changed"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := store.CaptureBaseline(turn, path, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SaveBaseline(turn, "failed.txt", strings.NewReader("previous bytes")); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("source read failed")
	partial := io.MultiReader(strings.NewReader("incomplete bytes"), iotest.ErrReader(failure))
	if err := store.SaveBaseline(turn, "failed.txt", partial); !errors.Is(err, failure) {
		t.Fatalf("read error lost: %v", err)
	}
	if _, err := os.Stat(store.baselinePath(turn, "failed.txt")); !os.IsNotExist(err) {
		t.Fatalf("failed copy left a baseline: %v", err)
	}
	if err := store.CaptureBaseline(turn, "failed.txt", true); err == nil {
		t.Fatal("partial baseline promoted into undo")
	}
	if err := store.EndTurn(turn); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RestoreFiles(turn); err != nil {
		t.Fatal(err)
	}
	for path, text := range originals {
		data, err := os.ReadFile(filepath.Join(work, path))
		if err != nil || string(data) != text {
			t.Fatalf("restored content incorrect for %s: err=%v", path, err)
		}
	}
}

func TestStoreBaselineReplacementDoesNotDeleteOtherStore(t *testing.T) {
	dir, work := t.TempDir(), t.TempDir()
	first, err := NewStore(dir, "main", work, 10)
	if err != nil {
		t.Fatal(err)
	}
	turn, err := first.BeginTurn("first")
	if err != nil {
		t.Fatal(err)
	}
	if err := first.SaveBaseline(turn, "a.txt", strings.NewReader("first")); err != nil {
		t.Fatal(err)
	}
	second, err := NewStore(dir, "main", work, 10)
	if err != nil {
		t.Fatal(err)
	}
	next, err := second.BeginTurn("second")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(first.baselinePath(turn, "a.txt")); err != nil {
		t.Fatalf("opening another store removed live baseline: %v", err)
	}
	if err := second.SaveBaseline(next, "b.txt", strings.NewReader("second")); err != nil {
		t.Fatal(err)
	}
	if err := first.EndTurn(turn); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(second.baselinePath(next, "b.txt")); err != nil {
		t.Fatalf("other turn cleanup removed baseline: %v", err)
	}
}

func TestStoreCaptureSkipsUnimportantPaths(t *testing.T) {
	prev := IsUnimportantPath
	IsUnimportantPath = func(relSlashPath string) bool {
		base := filepath.Base(relSlashPath)
		return base == "go.sum" || strings.HasSuffix(relSlashPath, ".log")
	}
	t.Cleanup(func() { IsUnimportantPath = prev })

	work := t.TempDir()
	store, err := NewStore(t.TempDir(), "main", work, 10)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.BeginTurn("noise"); err != nil {
		t.Fatal(err)
	}
	content := "x"
	if err := store.Capture("go.sum", &content); err != nil {
		t.Fatal(err)
	}
	if err := store.Capture("tmp/debug.log", &content); err != nil {
		t.Fatal(err)
	}
	if err := store.Capture("keep.go", &content); err != nil {
		t.Fatal(err)
	}
	files := store.TurnFiles(0)
	if len(files) != 1 || files[0] != "keep.go" {
		t.Fatalf("files = %#v", files)
	}
}

func TestStoreUncaptureRemovesCreate(t *testing.T) {
	work := t.TempDir()
	store, err := NewStore(t.TempDir(), "main", work, 10)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.BeginTurn("temp"); err != nil {
		t.Fatal(err)
	}
	if err := store.Capture("tmp.txt", nil); err != nil {
		t.Fatal(err)
	}
	if files := store.TurnFiles(0); len(files) != 1 || files[0] != "tmp.txt" {
		t.Fatalf("TurnFiles = %#v", files)
	}
	if err := store.Uncapture("tmp.txt"); err != nil {
		t.Fatal(err)
	}
	if files := store.TurnFiles(0); len(files) != 0 {
		t.Fatalf("after Uncapture TurnFiles = %#v", files)
	}
	// Recapture after uncapture must stick again.
	body := "real"
	if err := store.Capture("tmp.txt", &body); err != nil {
		t.Fatal(err)
	}
	cp, err := store.Load(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(cp.Files) != 1 || cp.Files[0].Content == nil || *cp.Files[0].Content != "real" {
		t.Fatalf("recapture = %#v", cp.Files)
	}
}

func TestStoreRejectsPathEscape(t *testing.T) {
	work := t.TempDir()
	store, err := NewStore(t.TempDir(), "main", work, 5)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.BeginTurn("x"); err != nil {
		t.Fatal(err)
	}
	if err := store.Capture("../outside.txt", nil); err == nil {
		t.Fatal("expected escape error")
	}
}

func TestStoreFilesAllTurnsUnion(t *testing.T) {
	work := t.TempDir()
	store, err := NewStore(t.TempDir(), "main", work, 10)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.BeginTurn("first"); err != nil {
		t.Fatal(err)
	}
	a := "a"
	if err := store.Capture("a.txt", &a); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BeginTurn("second"); err != nil {
		t.Fatal(err)
	}
	b := "b"
	if err := store.Capture("b.txt", &b); err != nil {
		t.Fatal(err)
	}
	all := store.FilesAllTurns()
	if len(all) != 2 || all[0] != "a.txt" || all[1] != "b.txt" {
		t.Fatalf("FilesAllTurns = %#v", all)
	}
	if turn, ok := store.LatestTurn(); !ok || turn != 1 {
		t.Fatalf("LatestTurn = %d, %v", turn, ok)
	}
	if files := store.TurnFiles(1); len(files) != 1 || files[0] != "b.txt" {
		t.Fatalf("TurnFiles(1) = %#v", files)
	}
}

func TestStorePruneRetain(t *testing.T) {
	work := t.TempDir()
	store, err := NewStore(t.TempDir(), "main", work, 2)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if _, err := store.BeginTurn("t"); err != nil {
			t.Fatal(err)
		}
	}
	list, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("list len = %d, want 2 after prune", len(list))
	}
}

func TestStoreNameAndFindByName(t *testing.T) {
	work := t.TempDir()
	store, err := NewStore(t.TempDir(), "main", work, 10)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.BeginTurn("first"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BeginTurn("second"); err != nil {
		t.Fatal(err)
	}

	meta, err := store.SetName(-1, "before-refactor")
	if err != nil {
		t.Fatal(err)
	}
	if meta.Turn != 1 || meta.Name != "before-refactor" {
		t.Fatalf("meta = %#v", meta)
	}
	turn, err := store.FindTurnByName("Before-Refactor")
	if err != nil || turn != 1 {
		t.Fatalf("FindTurnByName = %d, %v", turn, err)
	}
	if _, err := store.SetName(0, "before-refactor"); err == nil {
		t.Fatal("expected duplicate name error")
	}
	if _, err := store.SetName(0, "0"); err == nil {
		t.Fatal("expected numeric name rejection")
	}
	list, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[1].Name != "before-refactor" || list[0].Name != "" {
		t.Fatalf("list = %#v", list)
	}
}
