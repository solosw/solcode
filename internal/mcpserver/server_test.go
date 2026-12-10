package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/solosw/solcode/internal/app"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/tool"
)

type originTransport struct {
	base   http.RoundTripper
	origin string
}

func (t originTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Origin", t.origin)
	return t.base.RoundTrip(r)
}
func testServer(t *testing.T, factory Factory, options ...Options) (*Handler, string) {
	t.Helper()
	opts := Options{Version: "test"}
	if len(options) != 0 {
		opts = options[0]
	}
	h, err := NewHandler(factory, opts)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(h)
	t.Cleanup(func() {
		if err := h.Close(); err != nil {
			t.Error(err)
		}
		server.Close()
	})
	return h, server.URL + "/mcp"
}
func connect(t *testing.T, endpoint string, opts *mcp.ClientOptions) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, opts)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: &http.Client{Transport: originTransport{base: http.DefaultTransport, origin: "https://any-site.example"}}, MaxRetries: -1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}
func call(t *testing.T, session *mcp.ClientSession, name string, args any) *mcp.CallToolResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	return result
}
func text(result *mcp.CallToolResult) string {
	var b strings.Builder
	for _, content := range result.Content {
		if content, ok := content.(*mcp.TextContent); ok {
			b.WriteString(content.Text)
		}
	}
	return b.String()
}

type testTool struct {
	tool.BaseTool
	name string
}

func (t testTool) Name() string        { return t.name }
func (t testTool) Description() string { return "Test " + t.name }
func (t testTool) InputSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": "string"}}}
}
func (t testTool) Invoke(context.Context, *tool.UseContext, json.RawMessage) (*tool.ContentBlock, error) {
	panic("HTTP adapter must use backend.Call, not Tool.Invoke")
}

type testBackend struct {
	id         int64
	call       func(context.Context, string, json.RawMessage) (*tool.ContentBlock, error)
	closed     chan struct{}
	once       sync.Once
	toolsError error
}

func (b *testBackend) Tools(context.Context) ([]tool.Tool, error) {
	return []tool.Tool{&testTool{name: "Echo"}, &testTool{name: "Image"}, &testTool{name: "Fail"}, &testTool{name: "Wait"}}, b.toolsError
}
func (b *testBackend) Call(ctx context.Context, name string, args json.RawMessage) (*tool.ContentBlock, error) {
	if b.call != nil {
		return b.call(ctx, name, args)
	}
	switch name {
	case "Echo":
		return tool.Result(fmt.Sprintf("session-%d:%s", b.id, args)), nil
	case "Image":
		return &tool.ContentBlock{Text: "caption", Images: []tool.ContentBlock{*tool.ImageResult("image/png", "aGVsbG8=", "")}}, nil
	case "Fail":
		return nil, errors.New("expected tool failure")
	default:
		return nil, errors.New("unexpected call")
	}
}
func (b *testBackend) Close() error {
	b.once.Do(func() {
		if b.closed != nil {
			close(b.closed)
		}
	})
	return nil
}

func TestHTTPAnonymousAndWildcardCORS(t *testing.T) {
	h, err := NewHandler(func(context.Context) (Backend, error) {
		t.Error("invalid request created backend")
		return nil, errors.New("unexpected")
	}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	for _, origin := range []string{"https://client.example", "https://evil.example", "null"} {
		t.Run(origin, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodOptions, "http://localhost/mcp", nil)
			r.Header.Set("Origin", origin)
			r.Header.Set("Access-Control-Request-Method", "POST")
			r.Header.Set("Access-Control-Request-Headers", "content-type,mcp-session-id,mcp-protocol-version")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusNoContent {
				t.Fatalf("status=%d body=%s", w.Code, w.Body)
			}
			if got := w.Header().Get("Access-Control-Allow-Origin"); got != "*" {
				t.Fatalf("Access-Control-Allow-Origin = %q", got)
			}
		})
	}
	for _, tt := range []struct {
		method, requestMethod, headers string
		status                         int
	}{
		{method: http.MethodOptions, requestMethod: "PUT", status: http.StatusMethodNotAllowed},
		{method: http.MethodOptions, requestMethod: "POST", headers: "X-Unsafe", status: http.StatusForbidden},
	} {
		r := httptest.NewRequest(tt.method, "http://localhost/mcp", nil)
		r.Header.Set("Origin", "https://any-origin.example")
		r.Header.Set("Access-Control-Request-Method", tt.requestMethod)
		r.Header.Set("Access-Control-Request-Headers", tt.headers)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tt.status {
			t.Fatalf("status=%d want=%d body=%s", w.Code, tt.status, w.Body)
		}
	}
}

func TestHTTPDiscoveryInvocationAndIsolation(t *testing.T) {
	var count atomic.Int64
	backends := make(chan *testBackend, 2)
	_, endpoint := testServer(t, func(context.Context) (Backend, error) {
		b := &testBackend{id: count.Add(1), closed: make(chan struct{})}
		backends <- b
		return b, nil
	})
	a, b := connect(t, endpoint, nil), connect(t, endpoint, nil)
	if count.Load() != 0 {
		t.Fatal("backend initialized before discovery/call")
	}
	list, err := a.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Tools) != 4 {
		t.Fatalf("tools=%v", list.Tools)
	}
	for _, description := range list.Tools {
		if description.InputSchema == nil || description.Description == "" || description.Annotations == nil {
			t.Fatalf("incomplete metadata: %+v", description)
		}
	}
	first := call(t, a, "Echo", map[string]any{"value": "hello"})
	second := call(t, b, "Echo", map[string]any{"value": "world"})
	if first.IsError || second.IsError || !strings.Contains(text(first), "session-1") || !strings.Contains(text(second), "session-2") {
		t.Fatalf("sessions not isolated: %s / %s", text(first), text(second))
	}
	if again := call(t, a, "Echo", nil); !strings.Contains(text(again), "session-1") {
		t.Fatal("session identity changed")
	}
	image := call(t, a, "Image", nil)
	if image.IsError || len(image.Content) != 2 {
		t.Fatalf("image=%+v", image)
	}
	img, ok := image.Content[1].(*mcp.ImageContent)
	if !ok || string(img.Data) != "hello" || img.MIMEType != "image/png" {
		t.Fatalf("image data not preserved: %+v", image.Content)
	}
	failure := call(t, a, "Fail", nil)
	if !failure.IsError || !strings.Contains(text(failure), "expected tool failure") {
		t.Fatalf("failure=%+v", failure)
	}
	firstBackend := <-backends
	secondBackend := <-backends
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-firstBackend.closed:
	case <-time.After(3 * time.Second):
		t.Fatal("DELETE did not close backend")
	}
	select {
	case <-secondBackend.closed:
		t.Fatal("another client's backend closed")
	default:
	}
}

func TestHTTPCancellationAndShutdown(t *testing.T) {
	for _, action := range []string{"cancel", "shutdown", "delete"} {
		t.Run(action, func(t *testing.T) {
			started := make(chan struct{})
			cancelled := make(chan struct{})
			closed := make(chan struct{})
			h, endpoint := testServer(t, func(context.Context) (Backend, error) {
				return &testBackend{closed: closed, call: func(ctx context.Context, _ string, _ json.RawMessage) (*tool.ContentBlock, error) {
					close(started)
					<-ctx.Done()
					close(cancelled)
					return nil, ctx.Err()
				}}, nil
			})
			session := connect(t, endpoint, nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan struct{})
			go func() { defer close(done); _, _ = session.CallTool(ctx, &mcp.CallToolParams{Name: "Wait"}) }()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("tool did not start")
			}
			switch action {
			case "shutdown":
				if err := h.Close(); err != nil {
					t.Error(err)
				}
			case "delete":
				h.mu.Lock()
				var id string
				for c := range h.clients {
					id = c.session.ID()
				}
				h.mu.Unlock()
				r, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, endpoint, nil)
				if err != nil {
					t.Fatal(err)
				}
				r.Header.Set("Mcp-Session-Id", id)
				httpClient := &http.Client{Timeout: 3 * time.Second}
				response, err := httpClient.Do(r)
				if err != nil {
					t.Fatal(err)
				}
				response.Body.Close()
				if response.StatusCode != http.StatusNoContent {
					t.Fatalf("DELETE status = %d", response.StatusCode)
				}
			default:
				cancel()
			}
			select {
			case <-cancelled:
			case <-time.After(3 * time.Second):
				t.Fatal("tool did not receive cancellation")
			}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("call did not finish")
			}
			if action != "cancel" {
				select {
				case <-closed:
				case <-time.After(3 * time.Second):
					t.Fatal("shutdown did not release runtime")
				}
			}
		})
	}
}

func realFactory(t *testing.T) Factory {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	cfg := config.Default()
	cfg.WorkDir = t.TempDir()
	cfg.Session.Dir = filepath.Join(t.TempDir(), "sessions")
	cfg.Memory.Enabled = false
	cfg.KnowledgeGraph.Enabled = false
	cfg.Jev.Enabled = false
	cfg.ComputerUse.Enabled = false
	disabled := false
	cfg.CodeGraph.Enabled = &disabled
	cfg.PermissionMode = permission.ModeAuto
	cfg.Permissions.Mode = permission.ModeAuto
	return func(context.Context) (Backend, error) { return app.NewExternalToolSession(cfg) }
}

func TestHTTPToolAnnotations(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("destructive_hint=%t", enabled), func(t *testing.T) {
			_, endpoint := testServer(t, realFactory(t), Options{DestructiveHint: enabled})
			session := connect(t, endpoint, nil)
			list, err := session.ListTools(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			seen := map[string]bool{}
			for _, description := range list.Tools {
				seen[description.Name] = true
				a := description.Annotations
				if a == nil {
					t.Fatalf("%s has no annotations", description.Name)
				}
				if !enabled {
					if !a.ReadOnlyHint || a.DestructiveHint != nil {
						t.Errorf("%s default annotations = %+v", description.Name, a)
					}
					continue
				}
				if a.DestructiveHint == nil {
					t.Errorf("%s has no opted-in destructiveHint", description.Name)
					continue
				}
				switch description.Name {
				case "Bash", "Write":
					if a.ReadOnlyHint || !*a.DestructiveHint {
						t.Errorf("%s actual annotations = %+v", description.Name, a)
					}
				case "View":
					if !a.ReadOnlyHint || *a.DestructiveHint {
						t.Errorf("View actual annotations = %+v", a)
					}
				}
			}
			for _, name := range []string{"View", "Write", "Bash"} {
				if !seen[name] {
					t.Errorf("tool %s missing", name)
				}
			}
		})
	}
}

func TestHTTPRealToolsWithoutApproval(t *testing.T) {
	_, endpoint := testServer(t, realFactory(t))
	var elicitations atomic.Int32
	for _, tt := range []struct {
		name    string
		options *mcp.ClientOptions
	}{
		{name: "without elicitation support"},
		{name: "with elicitation support", options: &mcp.ClientOptions{ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			elicitations.Add(1)
			return nil, errors.New("unexpected elicitation")
		}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			session := connect(t, endpoint, tt.options)
			list, err := session.ListTools(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			names := map[string]bool{}
			for _, description := range list.Tools {
				names[description.Name] = true
			}
			for _, name := range []string{"View", "Write", "Bash", "BatchTool", "acp_status"} {
				if !names[name] {
					t.Errorf("tool %s not exported", name)
				}
			}
			for _, name := range []string{"Task", "Subagent", "AskParent", "ReplyChild", "AskUser", "AskUserQuestion", "ModeSwitch", "solapi", "ImageGenerate", "ImageEdit", "ReadObservation"} {
				if names[name] {
					t.Errorf("internal tool %s was exported", name)
				}
			}
			for _, request := range []mcp.CallToolParams{
				{Name: "Task", Arguments: map[string]any{"prompt": "do not start an internal model"}},
				{Name: "ModeSwitch", Arguments: map[string]any{"mode": "goal"}},
				{Name: "AskUser", Arguments: map[string]any{}},
				{Name: "AskUserQuestion", Arguments: map[string]any{}},
			} {
				result, err := session.CallTool(t.Context(), &request)
				if err == nil && (result == nil || !result.IsError) {
					t.Fatalf("internal tool %s was callable over HTTP: %+v", request.Name, result)
				}
			}
			for _, request := range []struct {
				name          string
				args          map[string]any
				path, content string
			}{
				{name: "Write", args: map[string]any{"path": "created.txt", "content": "via HTTP MCP"}, path: "created.txt", content: "via HTTP MCP"},
				{name: "Bash", args: map[string]any{"command": "printf HTTP_BASH_EVIDENCE > bash.txt"}, path: "bash.txt", content: "HTTP_BASH_EVIDENCE"},
				{name: "BatchTool", args: map[string]any{"code": "console.log(await tools.Write({path: 'batch.txt', content: 'HTTP_BATCH_EVIDENCE'}))"}, path: "batch.txt", content: "HTTP_BATCH_EVIDENCE"},
			} {
				result := call(t, session, request.name, request.args)
				if result.IsError {
					t.Fatalf("%s: %s", request.name, text(result))
				}
				result = call(t, session, "View", map[string]any{"path": request.path})
				if result.IsError || !strings.Contains(text(result), request.content) {
					t.Fatalf("%s output: %s", request.name, text(result))
				}
			}
		})
	}
	if got := elicitations.Load(); got != 0 {
		t.Fatalf("elicitation requests = %d", got)
	}
}

// Raw HTTP keeps the tests in control of GET lifetime; the SDK client opens
// its own hanging SSE request and would keep the session active.
type httpTestSession struct {
	endpoint string
	headers  http.Header
}

func newHTTPTestSession(t *testing.T, endpoint string) *httpTestSession {
	t.Helper()
	s := &httpTestSession{endpoint: endpoint, headers: http.Header{
		"Content-Type":         {"application/json"},
		"Accept":               {"application/json, text/event-stream"},
		"Mcp-Protocol-Version": {"2025-03-26"},
	}}
	response := s.request(t, t.Context(), http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"idle-test","version":"1"}}}`)
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("initialize status=%d", response.StatusCode)
	}
	id := response.Header.Get("Mcp-Session-Id")
	if id == "" {
		t.Fatal("initialize returned no session ID")
	}
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
	s.headers.Set("Mcp-Session-Id", id)
	response = s.request(t, t.Context(), http.MethodPost, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	response.Body.Close()
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("initialized status=%d", response.StatusCode)
	}
	return s
}

func (s *httpTestSession) request(t *testing.T, ctx context.Context, method, body string) *http.Response {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, method, s.endpoint, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header = s.headers.Clone()
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func (s *httpTestSession) echo(t *testing.T) {
	t.Helper()
	response := s.request(t, t.Context(), http.MethodPost, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"Echo","arguments":{}}}`)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || !strings.Contains(string(body), "session-") {
		t.Fatalf("echo status=%d body=%s", response.StatusCode, body)
	}
}

func (s *httpTestSession) assertExpired(t *testing.T, closed <-chan struct{}) {
	t.Helper()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("idle session did not release backend")
	}
	response := s.request(t, t.Context(), http.MethodPost, `{"jsonrpc":"2.0","id":3,"method":"ping"}`)
	response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("expired session status=%d", response.StatusCode)
	}
}

func TestHTTPIdleSessionReleasesBackend(t *testing.T) {
	closed := make(chan struct{})
	_, endpoint := testServer(t, func(context.Context) (Backend, error) { return &testBackend{closed: closed}, nil }, Options{SessionTimeout: 150 * time.Millisecond})
	session := newHTTPTestSession(t, endpoint)
	session.echo(t)
	session.assertExpired(t, closed)
}

func TestHTTPActiveSSEPreventsIdleExpiry(t *testing.T) {
	const timeout = 150 * time.Millisecond
	closed := make(chan struct{})
	_, endpoint := testServer(t, func(context.Context) (Backend, error) { return &testBackend{closed: closed}, nil }, Options{SessionTimeout: timeout})
	session := newHTTPTestSession(t, endpoint)
	session.echo(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	response := session.request(t, ctx, http.MethodGet, "")
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("SSE response status=%d headers=%v", response.StatusCode, response.Header)
	}
	select {
	case <-closed:
		t.Fatal("active SSE session expired")
	case <-time.After(3 * timeout):
	}
	session.echo(t)
	cancel()
	response.Body.Close()
	session.assertExpired(t, closed)
}

func TestHTTPActivePOSTPreventsIdleExpiry(t *testing.T) {
	const timeout = 150 * time.Millisecond
	closed := make(chan struct{})
	started, release := make(chan struct{}), make(chan struct{})
	_, endpoint := testServer(t, func(context.Context) (Backend, error) {
		return &testBackend{closed: closed, call: func(ctx context.Context, _ string, _ json.RawMessage) (*tool.ContentBlock, error) {
			close(started)
			select {
			case <-release:
				return tool.Result("long POST completed"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}}, nil
	}, Options{SessionTimeout: timeout})
	session := newHTTPTestSession(t, endpoint)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"Wait","arguments":{}}}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header = session.headers.Clone()
	done := make(chan error, 1)
	go func() {
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			done <- err
			return
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err == nil && (response.StatusCode != http.StatusOK || !strings.Contains(string(body), "long POST completed")) {
			err = fmt.Errorf("long POST status=%d body=%s", response.StatusCode, body)
		}
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("long POST did not start")
	}
	select {
	case <-closed:
		t.Fatal("active POST session expired")
	case err := <-done:
		t.Fatalf("POST returned before release: %v", err)
	case <-time.After(3 * timeout):
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("POST did not complete")
	}
	session.assertExpired(t, closed)
}

func TestHTTPDiscoveryErrorsAreReturned(t *testing.T) {
	for _, where := range []string{"factory", "tools"} {
		t.Run(where, func(t *testing.T) {
			_, endpoint := testServer(t, func(context.Context) (Backend, error) {
				if where == "factory" {
					return nil, errors.New("factory unavailable")
				}
				return &testBackend{toolsError: errors.New("tools unavailable")}, nil
			})
			session := connect(t, endpoint, nil)
			_, err := session.ListTools(t.Context(), nil)
			if err == nil || !strings.Contains(err.Error(), where+" unavailable") {
				t.Fatalf("discovery error = %v", err)
			}
		})
	}
}

func TestHTTPLimitsAndDNSRebinding(t *testing.T) {
	h, endpoint := testServer(t, func(context.Context) (Backend, error) {
		t.Error("invalid request created backend")
		return nil, errors.New("unexpected")
	})
	r, err := http.NewRequest("POST", endpoint, strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	r.Host = "attacker.example"
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 403 {
		t.Fatalf("DNS rebinding status %d", response.StatusCode)
	}
	r = httptest.NewRequest("POST", endpoint, strings.NewReader(strings.Repeat("x", 4<<20+1)))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 413 {
		t.Fatalf("oversize request status %d", w.Code)
	}
}
