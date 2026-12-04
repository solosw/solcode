package contextcompression

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
)

type countingArchive struct {
	io.ReaderAt
	reads int
}

func (r *countingArchive) ReadAt(p []byte, off int64) (int, error) {
	r.reads++
	return r.ReaderAt.ReadAt(p, off)
}

func TestDiskEntryDecodesOnlyRequestedEvidence(t *testing.T) {
	raw := `{"ref":"m1","message":{"role":"user","content":[{"type":"text","text":"archived"}]}}`
	reader := &countingArchive{ReaderAt: strings.NewReader(raw)}
	state := New()
	state.Sources = []Entry{DiskEntry("m1", reader, 0, int64(len(raw)))}
	state.Blocks = []Block{{Ref: "b1", Summary: "summary", Children: []string{"m1"}}}
	state.Active = []string{"b1"}
	if _, e := state.Messages(); e != nil {
		t.Fatal(e)
	}
	if reader.reads != 0 {
		t.Fatal("summary decoded cold evidence")
	}
	if _, e := state.Read("m1", false, 0, 100); e != nil {
		t.Fatal(e)
	}
	reads := reader.reads
	if reads == 0 {
		t.Fatal("did not read evidence")
	}
	if _, e := state.Read("m1", false, 0, 100); e != nil {
		t.Fatal(e)
	}
	if reader.reads == reads {
		t.Fatal("retained decoded payload cache")
	}
	var eager Entry
	if e := json.Unmarshal([]byte(raw), &eager); e != nil {
		t.Fatal(e)
	}
	want, e := json.Marshal(eager)
	if e != nil {
		t.Fatal(e)
	}
	got, e := json.Marshal(state.Sources[0])
	if e != nil {
		t.Fatal(e)
	}
	if string(got) != string(want) {
		t.Fatalf("canonical JSON differs: %s != %s", got, want)
	}
	if empty := state.Fork(nil); len(empty.Sources) != 0 {
		t.Fatal("empty fork retains disk entry")
	}
}
