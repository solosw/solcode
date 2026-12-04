package agentsession

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand"
	"reflect"
	"strings"
	"testing"

	"github.com/solosw/solcode/internal/agent"
)

type mailboxFixture struct {
	Subagent struct {
		Config         struct{ ID agent.AgentID }
		Status         agent.AgentStatus
		ParentRequests []agent.ParentRequest `json:"parent_requests"`
		Archived       bool
	} `json:"subagent"`
}

func compareMailboxJSON(t testing.TB, data string) {
	t.Helper()
	var want, got mailboxFixture
	wantErr := json.Unmarshal([]byte(data), &want)
	p := mailboxJSON{ctx: context.Background(), r: strings.NewReader(data)}
	gotErr := p.decode(&got)
	if (wantErr == nil) != (gotErr == nil) || wantErr == nil && !reflect.DeepEqual(want, got) {
		t.Fatalf("input %.200q\nstream %+v, %v\nstandard %+v, %v", data, got, gotErr, want, wantErr)
	}
}

func TestMailboxJSONMatchesUnmarshal(t *testing.T) {
	cases := []string{
		`null`, `{}`, `[]`, `0`, `"text"`, `true`,
		`{"subagent":null}`,
		`{"SubAgent":{"Config":{"id":"one"},"Status":{"agent_id":"one"},"archived":true}}`,
		`{"sub\u0061gent":{"Confi\u0067":{"I\u0044":"one"},"ſtatus":{"agent_id":"one","run_id":"r\u0075n"}}}`,
		`{"subagent":{"config":{"id":"one"},"status":{"agent_id":"one","run_id":"run"},"archived":true,"parent_requests":[{"id":"first"}]},"subagent":{"config":null,"status":{"parent_id":"parent"},"archived":null,"parent_requests":null}}`,
		`{"subagent":{"config":{"id":"one","ID":null},"status":null,"archived":false},"SUBAGENT":null}`,
		`{"subagent":{"config":{"ID":"one"},"config":{"ID":"two"},"archived":true,"Archived":false,"parent_requests":[{}],"Parent_Requests":[]}}`,
		`{"subagent":{"messages":[{"text":"legacy"}],"compression":{"archive":[[{},true,null,0,-12.34e+5]]},"config":{"id":"one","prompt":"ignored"}}}`,
		`{"subagent":{"config":5}}`, `{"subagent":{"config":[]}}`,
		`{"subagent":"wrong"}`, `{"subagent":[{}]}`,
		`{"subagent":{"archived":"true"}}`,
		`{"subagent":{"status":{"agent_id":2}}}`,
		`{"subagent":{"parent_requests":{}}}`,
		`{"padding":"\uD800\uDC00\uffff\/\\\"\b\f\n\r\t"}`,
	}
	for _, data := range cases {
		compareMailboxJSON(t, data)
	}
	for _, n := range []int{32760, 32761, 32762, 32763, 32764, 32765, 32766, 32767, 32768, 32769, 1 << 20} {
		compareMailboxJSON(t, `{"`+strings.Repeat("x", n)+`":"ignored","padding":[{"text":"`+strings.Repeat("h", n)+`\u0061"}],"subagent":{"config":{"id":"one"}}}`)
	}
	compareMailboxJSON(t, `{"padding":"`+string([]byte{0xff, 0xfe})+`"}`)
	// encoding/json's maximum nesting depth applies to skipped data too.
	for _, n := range []int{9998, 9999, 10000} {
		compareMailboxJSON(t, `{"ignored":`+strings.Repeat("[", n)+"0"+strings.Repeat("]", n)+"}")
	}
}

func TestMailboxJSONRejectsInvalidSkippedValues(t *testing.T) {
	for _, value := range []string{
		`"\x"`, `"\u000g"`, "\"control\x01\"", `[1,]`, `{"x":}`,
		`{"x":1,}`, `[,1]`, `{"x" 1}`, `{true:1}`, `[}`,
		`01`, `-01`, `+1`, `.`, `1.`, `1e`, `1e+`, `--1`,
		`truefalse`, `nul`, `NaN`, `Infinity`,
	} {
		compareMailboxJSON(t, `{"skip":`+value+`,"subagent":{}}`)
	}
	data := `{"skip":[{"text":"long\"string\u0000","nums":[0,-1,2.4e-9,true,false,null]}],"subagent":{"config":{"id":"one"}}}`
	for i := range len(data) {
		compareMailboxJSON(t, data[:i])
	}
	compareMailboxJSON(t, data+" false")
	compareMailboxJSON(t, data+"{}")
	compareMailboxJSON(t, data+" \n\r\t")
}

func FuzzMailboxJSON(f *testing.F) {
	for _, data := range []string{
		"{}", "null", "{\"ignored\":[1,true,null,{}]}",
		"{\"subagent\":{\"config\":{\"id\":\"one\"},\"status\":{\"agent_id\":\"one\"}}}",
		"{\"subagent\":{},\"SUBAGENT\":null}",
	} {
		f.Add(data)
	}
	f.Fuzz(func(t *testing.T, data string) { compareMailboxJSON(t, data) })
}

func TestMailboxJSONRandomDifferential(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	alphabet := []byte(`{}[],:"\u0123456789-.e+ falsetrn`)
	for range 4000 {
		data := make([]byte, 1+r.Intn(100))
		for i := range data {
			data[i] = alphabet[r.Intn(len(alphabet))]
		}
		compareMailboxJSON(t, `{"ignored":`+string(data)+"}")
	}
}

type cancelMailboxReader struct {
	r      io.Reader
	cancel context.CancelFunc
}

func (r *cancelMailboxReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.cancel()
	return n, err
}

func TestMailboxJSONCancelWhileSkipping(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &cancelMailboxReader{r: strings.NewReader(`{"ignored":"` + strings.Repeat("x", 1<<20) + `"}`), cancel: cancel}
	p := mailboxJSON{ctx: ctx, r: r}
	var dst mailboxFixture
	if err := p.decode(&dst); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
}

func BenchmarkMailboxJSONHugeString(b *testing.B) {
	for _, size := range []int{1 << 10, 1 << 20, 16 << 20} {
		b.Run(stringSize(size), func(b *testing.B) {
			data := `{"ignored":"` + strings.Repeat("x", size) + `","subagent":{"config":{"id":"one"},"status":{"agent_id":"one"}}}`
			p := mailboxJSON{ctx: context.Background()}
			b.ReportAllocs()
			b.SetBytes(int64(len(data)))
			b.ResetTimer()
			for b.Loop() {
				p.r = strings.NewReader(data)
				p.pos, p.end, p.offset, p.readErr = 0, 0, 0, nil
				p.out = p.out[:0]
				var dst mailboxFixture
				if err := p.decode(&dst); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
func stringSize(size int) string {
	switch size {
	case 1 << 10:
		return "1KiB"
	case 1 << 20:
		return "1MiB"
	default:
		return "16MiB"
	}
}
