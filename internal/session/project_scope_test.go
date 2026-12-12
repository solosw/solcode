package session

import (
	"os"
	"path/filepath"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
)

func TestManagerLoadOrCreateRejectsOtherProject(t *testing.T) {
	for _, original := range []string{"known", "unknown", "relative"} {
		t.Run(original, func(t *testing.T) {
			store := NewFileStore(t.TempDir())
			project := t.TempDir()
			owner := project
			if original == "unknown" {
				owner = ""
			}
			if original == "relative" {
				owner = "project"
			}
			saved := NewSession("main", owner, "original-model")
			saved.Append(sdk.NewUserMessage(sdk.NewTextBlock("private project history")))
			if err := store.Save(t.Context(), saved); err != nil {
				t.Fatal(err)
			}
			manager := NewManager(store, "main")
			other := t.TempDir()
			for _, load := range []func() (*Session, bool, error){
				func() (*Session, bool, error) {
					return manager.LoadOrCreateWithStatus(t.Context(), "main", other, "changed-model")
				},
				func() (*Session, bool, error) {
					return manager.LoadOrCreateAndAcquire(t.Context(), "main", other, "changed-model")
				},
				func() (*Session, bool, error) {
					return manager.LoadOrCreateAndAcquireIgnoringExisting(t.Context(), "main", other, "changed-model")
				},
			} {
				if got, _, err := load(); err == nil || got != nil {
					t.Fatalf("foreign project load returned session=%v error=%v", got, err)
				}
			}
			unchanged, err := store.Load(t.Context(), "main")
			if err != nil || unchanged.Metadata.WorkDir != owner || unchanged.Metadata.Model != "original-model" || len(unchanged.Messages) != 1 {
				t.Fatalf("foreign load changed saved session: %+v, %v", unchanged, err)
			}
			if original == "known" {
				if _, err := manager.LoadOrCreate(t.Context(), "main", project, "original-model"); err != nil {
					t.Fatalf("owner cannot continue: %v", err)
				}
			}
		})
	}
}

func TestSameWorkDirResolvesSymlinksAndRejectsUnknown(t *testing.T) {
	project, alias := t.TempDir(), filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(project, alias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if !SameWorkDir(project, alias) || !SameWorkDir(filepath.Join(alias, "."), project) {
		t.Fatal("symlink alias is not the same project")
	}
	for _, path := range []string{"", ".", "relative", t.TempDir()} {
		if SameWorkDir(project, path) || SameWorkDir(path, project) {
			t.Fatalf("unrelated path %q matched project", path)
		}
	}
	store := NewFileStore(t.TempDir())
	if err := store.Save(t.Context(), NewSession("main", project, "model")); err != nil {
		t.Fatal(err)
	}
	got, err := NewManager(store, "main").LoadOrCreate(t.Context(), "main", alias, "model")
	if err != nil || got.Metadata.WorkDir != project {
		t.Fatalf("alias load=%+v error=%v", got, err)
	}
}
