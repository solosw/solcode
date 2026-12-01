package tool

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/solosw/solcode/internal/contextcompression"
)

type searchMemoryReader struct {
	req    MemoryReadRequest
	result MemoryReadResult
	err    error
	calls  int
}

func (r *searchMemoryReader) ReadMemory(_ context.Context, req MemoryReadRequest) (MemoryReadResult, error) {
	r.req = req
	r.calls++
	return r.result, r.err
}

func invokeSearch(t *testing.T, search Tool, u *UseContext, input string) map[string]struct {
	Status string          `json:"status"`
	Data   json.RawMessage `json:"data"`
	Error  string          `json:"error"`
} {
	t.Helper()
	block, err := search.Invoke(t.Context(), u, json.RawMessage(input))
	if err != nil {
		t.Fatal(err)
	}
	if block.IsError {
		t.Fatalf("search failed: %s", block.Text)
	}
	var out struct {
		Sources map[string]struct {
			Status string          `json:"status"`
			Data   json.RawMessage `json:"data"`
			Error  string          `json:"error"`
		} `json:"sources"`
	}
	if err := json.Unmarshal([]byte(block.Text), &out); err != nil {
		t.Fatal(err)
	}
	return out.Sources
}

func TestSearchContextCombinesContextAndMemory(t *testing.T) {
	memory := &searchMemoryReader{result: MemoryReadResult{Entries: []MemoryEntry{{Text: "remember build command", OtherSession: true}}, CrossSessionAllowed: true}}
	var contextReq contextcompression.Request
	u := &UseContext{SessionID: "child-session", WorkDir: "/work/project", ContextControl: func(_ context.Context, name string, req contextcompression.Request) (any, error) {
		contextReq = req
		return map[string]any{"matches": []map[string]any{{"ref": "m12"}}}, nil
	}}
	out := invokeSearch(t, NewSearchContextTool(memory), u, "{\"query\":\"build command\",\"kind\":\"fact\",\"scope\":\"project\",\"offset\":2,\"limit\":50}")
	if len(out) != 2 || out["context"].Status != "ok" || out["memory"].Status != "ok" {
		t.Fatalf("sources=%+v", out)
	}
	if contextReq.Query != "build command" || contextReq.Offset != 2 || contextReq.Limit != 50 || !strings.Contains(string(out["context"].Data), "m12") {
		t.Fatalf("context=%+v", contextReq)
	}
	if memory.req.SessionID != u.SessionID || memory.req.WorkDir != u.WorkDir || memory.req.Kind != "fact" || memory.req.Scope != "project" || memory.req.Limit != 25 {
		t.Fatalf("memory request=%+v", memory.req)
	}
}

func TestSearchContextEmptyQuerySkipsContextAndReportsMemoryErrors(t *testing.T) {
	memory := &searchMemoryReader{err: errors.New("store unavailable")}
	u := &UseContext{ContextControl: func(context.Context, string, contextcompression.Request) (any, error) {
		t.Fatal("empty query searched context")
		return nil, nil
	}}
	out := invokeSearch(t, NewSearchContextTool(memory), u, "{}")
	if out["context"].Status != "skipped" || out["memory"].Status != "error" || !strings.Contains(out["memory"].Error, "store unavailable") {
		t.Fatalf("sources=%+v", out)
	}
	if memory.req.Limit != 8 {
		t.Fatalf("default limit=%d", memory.req.Limit)
	}
}

func TestSearchContextSourceSelection(t *testing.T) {
	for _, source := range []string{"context", "memory"} {
		t.Run(source, func(t *testing.T) {
			memory := &searchMemoryReader{}
			contextCalls := 0
			u := &UseContext{ContextControl: func(context.Context, string, contextcompression.Request) (any, error) {
				contextCalls++
				return map[string]any{}, nil
			}}
			input, _ := json.Marshal(map[string]string{"query": "command", "source": source})
			out := invokeSearch(t, NewSearchContextTool(memory), u, string(input))
			if len(out) != 1 || out[source].Status != "ok" {
				t.Fatalf("sources=%+v", out)
			}
			if (source == "memory" && contextCalls != 0) || (source == "context" && memory.calls != 0) {
				t.Fatalf("unexpected calls context=%d memory=%d", contextCalls, memory.calls)
			}
		})
	}
}

func TestSearchContextRejectsLegacyAndInvalidParameters(t *testing.T) {
	for _, input := range []string{"{\"source\":\"session_memory\"}", "{\"source\":\"foreign-session\"}", "{\"source\":\"context\"}", "{\"kind\":\"invalid\"}", "{\"scope\":\"invalid\"}", "{\"query\":\"q\",\"offset\":-1}", "{\"limit\":-1}", "{\"source\":\"memory\",\"offset\":1}", "{\"source\": "} {
		memory := &searchMemoryReader{}
		b, err := NewSearchContextTool(memory).Invoke(t.Context(), nil, json.RawMessage(input))
		if err != nil || !b.IsError {
			t.Fatalf("input=%s result=%+v err=%v", input, b, err)
		}
		if memory.calls != 0 {
			t.Fatal("invalid params triggered a read")
		}
	}
}
