package contextcompression

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

type atomicArchive struct {
	io.ReaderAt
	reads atomic.Int64
}

func (r *atomicArchive) ReadAt(p []byte, off int64) (int, error) {
	r.reads.Add(1)
	return r.ReaderAt.ReadAt(p, off)
}

func TestDiskEntryStreamingCanonicalCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("anonymous cache is Unix-specific")
	}
	cases := []string{
		`{"ref":"ignored","message":{"role":"assistant","content":[{"type":"tool_use","id":"x","name":"View","input":{"a":"<>&","future":[1,null]},"future_block":true}],"future_message":{"unknown":1}}}`,
		`{"REF":"old","message":{"role":"user","content":[{"type":"text","text":"first"}]},"message":{"content":[{"type":"text","text":"last"}]},"message":null}`,
		`{"ref":"old","message":null}`,
		`{"ref":"old","m\u0065ssage":{"role":"user","content":[{"type":"text","text":"\u003c\u2028\ud800"}]}}`,
		`null`,
		`{"message":"SDK accepts this"}`,
		`{"message":{"content":17}}`,
	}
	for _, raw := range cases {
		t.Run(raw, func(t *testing.T) {
			var eager Entry
			if err := json.Unmarshal([]byte(raw), &eager); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(raw, `m\u0065ssage`) && len(eager.Message.Content) == 0 {
				t.Fatal("escaped message key was not decoded")
			}
			reader := &atomicArchive{ReaderAt: strings.NewReader(raw)}
			archive := NewDiskArchive(reader)
			lazy := archive.Entry(eager.Ref, 0, int64(len(raw)))
			if reader.reads.Load() != 0 || archive.cache != nil {
				t.Fatal("cache eagerly initialized")
			}
			var reads int64
			for i := 0; i < 3; i++ {
				if i > 0 {
					eager.Ref, lazy.Ref = "renamed<>&", "renamed<>&"
				}
				want, err := json.Marshal(eager)
				if err != nil {
					t.Fatal(err)
				}
				var got bytes.Buffer
				if err := lazy.WriteJSON(&got, make([]byte, 128)); err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got.Bytes(), want) {
					t.Fatalf("canonical differs:\n%s\n%s", got.Bytes(), want)
				}
				if i == 0 {
					reads = reader.reads.Load()
				}
				if reads == 0 || reader.reads.Load() != reads {
					t.Fatalf("decoded again: %d reads", reader.reads.Load())
				}
			}
			other := archive.Entry("other", 0, int64(len(raw)))
			if err := other.WriteJSON(io.Discard, nil); err != nil {
				t.Fatal(err)
			}
			if other.disk.archive.cache != lazy.disk.archive.cache {
				t.Fatal("entries have separate cache files")
			}
		})
	}
}

var errArchiveWrite = errors.New("archive destination failed")

type archiveFailWriter struct{ remaining int }

func (w *archiveFailWriter) Write(p []byte) (int, error) {
	if len(p) > w.remaining {
		return 0, errArchiveWrite
	}
	w.remaining -= len(p)
	return len(p), nil
}

func TestSnapshotEntryStreaming(t *testing.T) {
	raw := `{"ref":"m1","message":{"role":"user","content":[{"text":"hello","type":"text"}]}}`
	a := NewDiskArchive(strings.NewReader(" " + raw + " "))
	entry := a.SnapshotEntry("m1", 1, int64(len(raw)))
	var buf bytes.Buffer
	scratch := make([]byte, 7)
	if err := entry.WriteSnapshotJSON(&buf, scratch); err != nil || buf.String() != raw || a.cache != nil {
		t.Fatalf("copied %q: %v", buf.String(), err)
	}
	if err := a.SnapshotEntry("m1", 1, int64(len(raw)+2)).WriteSnapshotJSON(io.Discard, scratch); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncation: %v", err)
	}
	entry.Ref = "m2"
	buf.Reset()
	expected, err := entry.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if err := entry.WriteSnapshotJSON(&buf, scratch); err != nil || !bytes.Equal(bytes.TrimSpace(buf.Bytes()), expected) {
		t.Fatalf("renamed %q: %v", buf.String(), err)
	}
}

func TestDiskEntryCacheFailures(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("anonymous cache is Unix-specific")
	}
	raw := `{"message":{"role":"user","content":[{"type":"text","text":"cached"}]}}`
	a := NewDiskArchive(strings.NewReader(raw))
	entry := a.Entry("m1", 0, int64(len(raw)))
	if err := entry.WriteJSON(&archiveFailWriter{remaining: 23}, nil); !errors.Is(err, errArchiveWrite) {
		t.Fatalf("writer error: %v", err)
	}
	if !entry.disk.cached {
		t.Fatal("destination failure discarded valid cache")
	}
	if err := entry.WriteJSON(io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	if err := a.cache.Truncate(1); err != nil {
		t.Fatal(err)
	}
	if err := entry.WriteJSON(io.Discard, nil); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated cache accepted: %v", err)
	}
	other := a.Entry("m2", 0, int64(len(raw)))
	if err := a.cache.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := other.WriteJSON(io.Discard, nil); err == nil {
			t.Fatal("closed cache write succeeded")
		}
		if other.disk.cached {
			t.Fatal("failed cache range published")
		}
	}
	bad := `"invalid entry"`
	invalid := DiskEntry("bad", strings.NewReader(bad), 0, int64(len(bad)))
	if _, err := invalid.MarshalJSON(); err == nil {
		t.Fatal("test payload is accepted by original canonical encoding")
	}
	for range 2 {
		if err := invalid.WriteJSON(io.Discard, nil); err == nil {
			t.Fatal("invalid cold SDK accepted")
		}
		if invalid.disk.cached {
			t.Fatal("invalid payload cached")
		}
	}
}

func TestDiskEntryConcurrentCacheClones(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("anonymous cache is Unix-specific")
	}
	raw := `{"ref":"m1","message":{"role":"user","content":[{"type":"text","text":"concurrent"}]}}`
	reader := &atomicArchive{ReaderAt: strings.NewReader(raw)}
	state := New()
	state.Sources = []Entry{DiskEntry("m1", reader, 0, int64(len(raw)))}
	want, err := json.Marshal(state.Sources[0])
	if err != nil {
		t.Fatal(err)
	}
	reader.reads.Store(0)
	if _, err := state.Sources[0].message(); err != nil {
		t.Fatal(err)
	}
	wantReads := reader.reads.Swap(0)
	var wg sync.WaitGroup
	for range 12 {
		clone := state.Clone()
		wg.Go(func() {
			for range 8 {
				var got bytes.Buffer
				if err := clone.Sources[0].WriteJSON(&got, make([]byte, 128)); err != nil {
					t.Error(err)
					return
				}
				if !bytes.Equal(got.Bytes(), want) {
					t.Error("concurrent stream differs")
					return
				}
			}
		})
	}
	wg.Wait()
	if reader.reads.Load() != wantReads {
		t.Fatalf("concurrent reads: %d; one decode: %d", reader.reads.Load(), wantReads)
	}
}

func TestDiskArchiveCacheUnlinkedWhileLive(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("anonymous cache is Unix-specific")
	}
	raw := `{"message":{"role":"user","content":[]}}`
	a := NewDiskArchive(strings.NewReader(raw))
	entry := a.Entry("m1", 0, int64(len(raw)))
	var before, after bytes.Buffer
	if err := entry.WriteJSON(&before, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(a.cache.Name()); !os.IsNotExist(err) {
		t.Fatalf("live cache still named: %v", err)
	}
	if err := entry.WriteJSON(&after, nil); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before.Bytes(), after.Bytes()) {
		t.Fatal("unlinked cache stream changed")
	}
	runtime.KeepAlive(a)
}

func TestDiskArchiveCacheExitWithoutGC(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("anonymous cache is Unix-specific")
	}
	if os.Getenv("SOLCODE_CACHE_EXIT_HELPER") == "1" {
		raw := `{"message":{"role":"user","content":[]}}`
		a := NewDiskArchive(strings.NewReader(raw))
		if err := a.Entry("m1", 0, int64(len(raw))).WriteJSON(io.Discard, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(os.Stdout, a.cache.Name()); err != nil {
			t.Fatal(err)
		}
		os.Exit(0)
	}
	command := exec.Command(os.Args[0], "-test.run=^TestDiskArchiveCacheExitWithoutGC$")
	command.Env = append(os.Environ(), "SOLCODE_CACHE_EXIT_HELPER=1")
	output, err := command.Output()
	if err != nil {
		t.Fatal(err)
	}
	path := string(output)
	if path == "" {
		t.Fatal("child did not report cache path")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("cache survives exit without GC: %s: %v", path, err)
	}
}
