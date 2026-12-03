package session

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestFileStoreExistsChecksPathWithoutDecoding(t *testing.T) {
	store := NewFileStore(t.TempDir())
	if exists, err := store.Exists(t.Context(), "missing"); err != nil || exists {
		t.Fatalf("missing: %v %v", exists, err)
	}
	saved := NewSession("existing", "/project", "model")
	if err := store.Save(t.Context(), saved); err != nil {
		t.Fatal(err)
	}
	if exists, err := store.Exists(t.Context(), "existing"); err != nil || !exists {
		t.Fatalf("existing: %v %v", exists, err)
	}
	loaded, err := store.Load(t.Context(), "existing")
	if err != nil || loaded.Metadata.ID != "existing" {
		t.Fatalf("load valid session: %+v %v", loaded, err)
	}
	if err := os.WriteFile(store.pathFor("existing"), []byte("invalid JSON"), 0600); err != nil {
		t.Fatal(err)
	}
	if exists, err := store.Exists(t.Context(), "existing"); err != nil || !exists {
		t.Fatalf("existing invalid contents: %v %v", exists, err)
	}
	if _, err := store.Load(t.Context(), "existing"); err == nil {
		t.Fatal("actual load must reject invalid JSON")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if exists, err := store.Exists(ctx, "existing"); exists || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: %v %v", exists, err)
	}
	if exists, err := store.Exists(ctx, "missing"); exists || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled missing: %v %v", exists, err)
	}
}

func TestFileStoreExistsReturnsStatErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(path, []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	if exists, err := NewFileStore(path).Exists(t.Context(), "main"); exists || err == nil {
		t.Fatalf("invalid directory: %v %v", exists, err)
	}
}
