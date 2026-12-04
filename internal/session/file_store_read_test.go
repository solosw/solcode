package session

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/contextcompression"
)

func loadJSON(t *testing.T, data string) (*FileStore, *Session, error) {
	t.Helper()
	store := NewFileStore(t.TempDir())
	if e := os.WriteFile(store.pathFor("test"), []byte(data), 0600); e != nil {
		t.Fatal(e)
	}
	saved, e := store.Load(t.Context(), "test")
	return store, saved, e
}
func canonicalJSON(t *testing.T, v any) string {
	t.Helper()
	b, e := json.Marshal(v)
	if e != nil {
		t.Fatal(e)
	}
	return string(b)
}

func TestLazySessionMatchesEager(t *testing.T) {
	message := `{"role":"user","content":[{"type":"text","text":"old evidence <>& 中文","future":true}],"future":123}`
	cases := []string{
		`null`, `{}`, `{"compression":null}`,
		`{"metadata":{"title":"a"},"metadata":{"model":"b"},"messages":[` + message + `]}`,
		`{"compression":{"version":1,"sources":[{"ref":"m1","message":` + message + `}],"active":["m1"]}}`,
		`{"COMPRESSION":{"version":1,"SOURCES":[{"ref":"discard","message":null}]},"compression":{"sources":[{"ref":"m1","message":` + message + `}]}}`,
		`{"compression":{"sources":[{"ref":"m1","message":` + message + `}]},"compression":{"revision":4}}`,
		`{"compression":{"sources":[{"ref":"m1","message":` + message + `}],"sources":[{}]}}`,
		`{"compression":{"sources":[{"ref":"m1","message":` + message + `}]},"compression":{"sources":[{}]}}`,
		`{"compression":{"sources":[{"ref":"m1","message":` + message + `}],"sources":[],"sources":[{}]}}`,
		`{"compression":{"sources":[{"ref":"m1","message":` + message + `}]},"compression":null,"compression":{"version":1}}`,
		`{"compression":{"sources":[{"ref":"m1","message":` + message + `}],"sources":null}}`,
		`{"compression":{"sources":[null,{"ref":"m1","ref":null,"message":` + message + `,"message":null}]}}`,
		`{"compression":{"sources":[{"ref":"m1","message":null,"message":` + message + `}],"active":["m1"]}}`,
		`{"compression":{"sources":[{"r\u0065f":"m1","message":` + message + `},{"ref":"m1","message":{"role":"assistant","content":[{"type":"text","text":"last"}]}}],"active":["m1"]}}`,
	}
	for i, data := range cases {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			var eager Session
			if e := json.Unmarshal([]byte(data), &eager); e != nil {
				t.Fatal(e)
			}
			eager.Metadata.ID = "test"
			_, lazy, e := loadJSON(t, data)
			if e != nil {
				t.Fatal(e)
			}
			if a, b := canonicalJSON(t, &eager), canonicalJSON(t, lazy); a != b {
				t.Fatalf("eager %s\nlazy %s", a, b)
			}
			if eager.Compression != nil {
				for _, query := range []string{"old", "last"} {
					a, e := eager.Compression.Search(query, 0, 10)
					if e != nil {
						t.Fatal(e)
					}
					b, e := lazy.Compression.Search(query, 0, 10)
					if e != nil {
						t.Fatal(e)
					}
					if !reflect.DeepEqual(a, b) {
						t.Fatalf("search mismatch %v != %v", a, b)
					}
				}
				if a, b := canonicalJSON(t, eager.Compression.Clone()), canonicalJSON(t, lazy.Compression.Clone()); a != b {
					t.Fatal("clone mismatch")
				}
			}
		})
	}
}

func TestLazyArchiveRetainsSnapshotAcrossSaveDeleteAndGC(t *testing.T) {
	state := contextcompression.New()
	messages := []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock("old task")), sdk.NewAssistantMessage(sdk.NewTextBlock("evidence")), sdk.NewUserMessage(sdk.NewTextBlock("keep"))}
	if e := state.Sync(messages); e != nil {
		t.Fatal(e)
	}
	// Build a completed fold without relying on protection of active user input.
	state.Blocks = []contextcompression.Block{{Ref: "b1", Summary: "summary", Children: []string{"m1", "m2"}, Level: 1}}
	state.Active = []string{"b1", "m3"}
	saved := NewSession("test", "/project", "")
	saved.Compression = state
	saved.Messages, _ = state.Messages()
	store := NewFileStore(t.TempDir())
	if e := store.Save(t.Context(), saved); e != nil {
		t.Fatal(e)
	}
	lazy, e := store.Load(t.Context(), "test")
	if e != nil {
		t.Fatal(e)
	}
	for _, entry := range lazy.Compression.Sources {
		if len(entry.Message.Content) != 0 {
			t.Fatal("load retained cold decoded payload")
		}
	}
	clone := lazy.Compression.Clone()
	fork := clone.Fork(saved.Messages[:1])
	empty := clone.Fork(nil)
	if len(empty.Sources) != 0 {
		t.Fatal("empty fork retained sources")
	}
	replacement := NewSession("test", "/other", "")
	replacement.Messages = []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock("replacement"))}
	if e := store.Save(t.Context(), replacement); e != nil {
		t.Fatal(e)
	}
	if e := store.Delete(t.Context(), "test"); e != nil {
		t.Fatal(e)
	}
	lazy = nil
	runtime.GC()
	if e := clone.Restore("b1", true, 0); e != nil {
		t.Fatal(e)
	}
	got, e := clone.Messages()
	if e != nil {
		t.Fatal(e)
	}
	if canonicalJSON(t, got) != canonicalJSON(t, messages) {
		t.Fatal("old inode changed")
	}
	if e := fork.Restore("b1", true, 0); e != nil {
		t.Fatal(e)
	}
	got, e = fork.Messages()
	if e != nil {
		t.Fatal(e)
	}
	if canonicalJSON(t, got) != canonicalJSON(t, messages[:2]) {
		t.Fatal("fork lost cold evidence")
	}
	saved.Compression = clone
	if e := store.Save(t.Context(), saved); e != nil {
		t.Fatal(e)
	}
	again, e := store.Load(t.Context(), "test")
	if e != nil {
		t.Fatal(e)
	}
	if canonicalJSON(t, again.Compression) != canonicalJSON(t, clone) {
		t.Fatal("resave lost archive")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 4 {
				_, e := fork.Clone().Search("task", 0, 10)
				if e != nil {
					t.Error(e)
				}
			}
		}()
	}
	wg.Wait()
}

func TestSessionScannerRejectsInvalidJSON(t *testing.T) {
	for _, data := range []string{`{"compression":{"sources":[{"message":"\q"}]}}`, `{"ignored":[1,]}`, `{"ignored":"truncated}`, `{"ignored":01}`, `{} true`, `{"compression":{"sources":[{"ref":3}]}}`, `{"messages":{}}`, `[]`, `{"compression":3}`, `{"compression":{"sources":{}}}`, `{"ignored":1e}`, `{"ignored":"\u00x0"}`} {
		t.Run(data, func(t *testing.T) {
			_, _, e := loadJSON(t, data)
			if e == nil {
				t.Fatal("accepted invalid session")
			}
		})
	}
}

func TestLazyColdReadErrorIsReported(t *testing.T) {
	store, saved, e := loadJSON(t, `{"compression":{"version":1,"sources":[{"ref":"m1","message":null}]}}`)
	if e != nil {
		t.Fatal(e)
	}
	file, e := os.Open(store.pathFor("test"))
	if e != nil {
		t.Fatal(e)
	}
	file.Close()
	saved.Compression.Sources[0] = contextcompression.DiskEntry("m1", file, 0, 1)
	if _, e := saved.Compression.Read("m1", false, 0, 10); e == nil {
		t.Fatal("cold read error hidden")
	}
	if _, e := saved.Compression.Search("anything", 0, 10); e == nil {
		t.Fatal("search hid read error")
	}
	if e := store.Save(t.Context(), saved); e == nil {
		t.Fatal("save silently discarded unreadable cold payload")
	}
	_, _, e = loadJSON(t, `{"compression":{"version":1,"sources":[{"ref":"m1","message":null}],"active":["missing"]}}`)
	if e == nil {
		t.Fatal("invalid active reference accepted")
	}
}

func TestSessionSummariesProjectOnlyMetadata(t *testing.T) {
	store := NewFileStore(t.TempDir())
	bodies := []string{
		`{"metadata":{"title":"main"},"messages":[{"role":"user","content":[{"type":"text","text":"` + strings.Repeat("x", 1<<20) + `"}]}],"compression":{"sources":[{"ref":"m1","message":null}]}}`,
		`{"metadata":{"id":"child"},"subagent":null,"messages":[],"messages":[null]}`,
		`{"metadata":{"id":"empty"},"messages":[null],"messages":null}`,
	}
	for i, data := range bodies {
		if e := os.WriteFile(store.pathFor(SessionID(fmt.Sprint(i))), []byte(data), 0600); e != nil {
			t.Fatal(e)
		}
	}
	if e := os.WriteFile(store.pathFor("bad"), []byte(`{"ignored":"\q"}`), 0600); e != nil {
		t.Fatal(e)
	}
	summaries, e := store.ListSummaries(t.Context())
	if e != nil {
		t.Fatal(e)
	}
	if len(summaries) != 3 {
		t.Fatalf("got %v", summaries)
	}
	if summaries[0].Metadata.ID != "0" || !summaries[0].HasMessages || summaries[0].HasSubagent || !summaries[1].HasSubagent || !summaries[1].HasMessages || summaries[2].HasMessages {
		t.Fatalf("wrong summaries %+v", summaries)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, e := store.ListSummaries(ctx); e == nil {
		t.Fatal("ignored cancellation")
	}
}

func FuzzSessionJSONSyntax(f *testing.F) {
	for _, s := range []string{`null`, `{}`, `{"compression":{"sources":[{"ref":"m1","message":null}]}}`, `{"ignored":"\u1234"}`, `[[]]`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		p := sessionJSON{ctx: t.Context(), r: nil}
		p.r = bufioReader(data)
		err := p.value("skip", 0)
		if err == nil {
			_, err = p.space()
			if err == io.EOF {
				err = nil
			} else if err == nil {
				err = p.invalid()
			}
		}
		if (err == nil) != json.Valid(data) {
			t.Fatalf("syntax mismatch valid=%v error=%v input=%q", json.Valid(data), err, data)
		}
	})
}

func bufioReader(data []byte) *bufio.Reader {
	return bufio.NewReaderSize(bytes.NewReader(data), 32<<10)
}
