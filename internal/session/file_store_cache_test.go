package session

import (
	"bytes"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/solosw/solcode/internal/contextcompression"
)

type countedSource struct {
	io.ReaderAt
	reads atomic.Int64
}

func (r *countedSource) ReadAt(p []byte, off int64) (int, error) {
	r.reads.Add(1)
	return r.ReaderAt.ReadAt(p, off)
}

func TestFileStoreRepeatedSaveUsesCanonicalCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("anonymous cache is Unix-specific")
	}
	raw := `{"message":{"role":"user","content":[{"type":"text","text":"archived"}]}}`
	source := &countedSource{ReaderAt: strings.NewReader(raw)}
	saved := NewSession("cache", "", "")
	saved.Compression = contextcompression.New()
	saved.Compression.Sources = []contextcompression.Entry{contextcompression.DiskEntry("m1", source, 0, int64(len(raw)))}
	store := NewFileStore(t.TempDir())
	if err := store.Save(t.Context(), saved); err != nil {
		t.Fatal(err)
	}
	reads := source.reads.Load()
	before, err := os.ReadFile(store.pathFor(saved.Metadata.ID))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		clone := *saved
		clone.Compression = saved.Compression.Clone()
		destination := NewFileStore(t.TempDir())
		wg.Go(func() {
			if err := destination.Save(t.Context(), &clone); err != nil {
				t.Error(err)
				return
			}
			got, err := os.ReadFile(destination.pathFor(clone.Metadata.ID))
			if err != nil {
				t.Error(err)
				return
			}
			if !bytes.Equal(got, before) {
				t.Error("cached snapshot changed")
			}
		})
	}
	wg.Wait()
	if reads == 0 || source.reads.Load() != reads {
		t.Fatalf("sources decoded during repeat save: %d -> %d", reads, source.reads.Load())
	}
}

func TestFileStoreInvalidColdEntryPreservesSnapshot(t *testing.T) {
	store, saved, err := loadJSON(t, `{"compression":{"version":1,"sources":[{"ref":"m1","message":null}]}}`)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(store.pathFor("test"))
	if err != nil {
		t.Fatal(err)
	}
	invalid := `"invalid entry"`
	saved.Compression.Sources[0] = contextcompression.DiskEntry("m1", strings.NewReader(invalid), 0, int64(len(invalid)))
	for range 2 {
		if err := store.Save(t.Context(), saved); err == nil {
			t.Fatal("invalid cold entry saved")
		}
		after, err := os.ReadFile(store.pathFor("test"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(before, after) {
			t.Fatal("invalid cold SDK replaced previous snapshot")
		}
	}
}
