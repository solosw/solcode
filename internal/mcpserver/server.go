// Package mcpserver exposes SolCode's tools over Streamable HTTP.
package mcpserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/solosw/solcode/internal/tool"
)

// Backend is the isolated tool session owned by one MCP client.
type Backend interface {
	Tools(context.Context) ([]tool.Tool, error)
	Call(context.Context, string, json.RawMessage) (*tool.ContentBlock, error)
	Close() error
}
type Factory func(context.Context) (Backend, error)
type Options struct {
	Version string
	// DestructiveHint restores the tools' actual read-only and destructive hints.
	DestructiveHint bool
	// SessionTimeout bounds idle time with no active GET/SSE or POST requests.
	// Zero uses 15 minutes.
	SessionTimeout time.Duration
}

// Handler owns MCP sessions and closes their tool runtimes when disconnected.
type Handler struct {
	factory         Factory
	version         string
	transport       *mcp.StreamableHTTPHandler
	mu              sync.Mutex
	closed          bool
	clients         map[*client]bool
	idleTimeout     time.Duration
	destructiveHint bool
}

type requestActivityKey struct{}
type requestActivity struct {
	client *client // protected by Handler.mu
}

func NewHandler(factory Factory, opts Options) (*Handler, error) {
	if factory == nil {
		return nil, errors.New("MCP backend factory is required")
	}
	if opts.SessionTimeout <= 0 {
		opts.SessionTimeout = 15 * time.Minute
	}
	h := &Handler{factory: factory, version: opts.Version, clients: map[*client]bool{}, idleTimeout: opts.SessionTimeout, destructiveHint: opts.DestructiveHint}
	// The SDK idle timer counts POSTs only, so track GET/SSE here as well.
	h.transport = mcp.NewStreamableHTTPHandler(h.newServer, nil)
	return h, nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Expose-Headers", "Mcp-Session-Id, Mcp-Protocol-Version")
	if r.Method == http.MethodOptions {
		method := r.Header.Get("Access-Control-Request-Method")
		if method != "POST" && method != "GET" && method != "DELETE" {
			http.Error(w, "MCP method is not allowed", http.StatusMethodNotAllowed)
			return
		}
		for _, header := range strings.Split(r.Header.Get("Access-Control-Request-Headers"), ",") {
			switch strings.ToLower(strings.TrimSpace(header)) {
			case "", "authorization", "content-type", "accept", "mcp-session-id", "mcp-protocol-version", "last-event-id":
			default:
				http.Error(w, "MCP request header is not allowed", http.StatusForbidden)
				return
			}
		}
		w.Header().Set("Access-Control-Allow-Methods", "POST, GET, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, Mcp-Session-Id, Mcp-Protocol-Version, Last-Event-ID")
		w.Header().Set("Access-Control-Max-Age", "600")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	h.mu.Lock()
	closed := h.closed
	h.mu.Unlock()
	if closed {
		http.Error(w, "MCP server is closed", http.StatusServiceUnavailable)
		return
	}
	const maxRequestBytes = 4 << 20
	if r.ContentLength > maxRequestBytes {
		http.Error(w, "MCP request is too large", http.StatusRequestEntityTooLarge)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
	if r.Method == http.MethodDelete {
		// SDK Close waits for active calls, so cancel pending tools first.
		h.mu.Lock()
		for c := range h.clients {
			if c.session.ID() == r.Header.Get("Mcp-Session-Id") {
				c.cancel()
			}
		}
		h.mu.Unlock()
	}
	activity := &requestActivity{}
	if r.Method == http.MethodGet || r.Method == http.MethodPost {
		h.mu.Lock()
		for c := range h.clients {
			if c.session.ID() == r.Header.Get("Mcp-Session-Id") {
				if c.expired {
					h.mu.Unlock()
					http.Error(w, "session not found", http.StatusNotFound)
					return
				}
				c.stopIdleTimerLocked()
				c.activeRequests++
				activity.client = c
				break
			}
		}
		h.mu.Unlock()
	}
	defer func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if c := activity.client; c != nil {
			c.activeRequests--
			if !h.closed && h.clients[c] && !c.expired && c.activeRequests == 0 {
				c.startIdleTimerLocked()
			}
		}
	}()
	r = r.WithContext(context.WithValue(r.Context(), requestActivityKey{}, activity))
	h.transport.ServeHTTP(w, r)
}

type client struct {
	owner   *Handler
	server  *mcp.Server
	session *mcp.ServerSession
	ctx     context.Context
	cancel  context.CancelFunc
	bind    sync.Once
	mu      sync.Mutex
	backend Backend
	schemas map[string]string
	closed  bool
	// Request activity and timer state are protected by owner.mu.
	activeRequests int
	idleTimer      *time.Timer
	idleGeneration uint64
	expired        bool
}

func (c *client) stopIdleTimerLocked() {
	c.idleGeneration++
	if c.idleTimer != nil {
		c.idleTimer.Stop()
		c.idleTimer = nil
	}
}

func (c *client) startIdleTimerLocked() {
	c.stopIdleTimerLocked()
	generation := c.idleGeneration
	c.idleTimer = time.AfterFunc(c.owner.idleTimeout, func() {
		h := c.owner
		h.mu.Lock()
		if h.closed || !h.clients[c] || c.expired || c.activeRequests != 0 || c.idleGeneration != generation {
			h.mu.Unlock()
			return
		}
		c.expired = true
		c.idleTimer = nil
		h.mu.Unlock()
		c.cancel()
		_ = c.session.Close()
	})
}

func (h *Handler) newServer(r *http.Request) *mcp.Server {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil
	}
	activity, _ := r.Context().Value(requestActivityKey{}).(*requestActivity)
	// The SDK also calls this lookup during protocol-header validation. Reuse
	// the request owner so repeated lookups cannot overwrite its activity count.
	if activity != nil && activity.client != nil {
		return activity.client.server
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &client{owner: h, ctx: ctx, cancel: cancel, schemas: map[string]string{}}
	if activity != nil {
		activity.client = c
		c.activeRequests++
	}
	c.server = mcp.NewServer(&mcp.Implementation{Name: "solcode", Version: h.version}, &mcp.ServerOptions{Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{ListChanged: true}}})
	c.server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			c.bind.Do(func() {
				c.session = req.GetSession().(*mcp.ServerSession)
				h.mu.Lock()
				closed := h.closed
				if !closed {
					h.clients[c] = true
					if c.activeRequests == 0 {
						c.startIdleTimerLocked()
					}
				}
				h.mu.Unlock()
				if closed {
					c.cancel()
					go c.session.Close()
				}
				go func() {
					_ = c.session.Wait()
					_ = c.close()
					h.mu.Lock()
					c.stopIdleTimerLocked()
					delete(h.clients, c)
					h.mu.Unlock()
				}()
			})
			callCtx, cancel := context.WithCancel(ctx)
			stop := context.AfterFunc(c.ctx, cancel)
			defer func() { stop(); cancel() }()
			if err := callCtx.Err(); err != nil {
				return nil, err
			}
			if method == "tools/list" || method == "tools/call" {
				if err := c.loadTools(callCtx); err != nil {
					return nil, fmt.Errorf("load SolCode tools: %w", err)
				}
			}
			return next(callCtx, method, req)
		}
	})
	return c.server
}

func (c *client) loadTools(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errors.New("MCP tool session is closed")
	}
	if c.backend == nil {
		backend, err := c.owner.factory(ctx)
		if err != nil {
			return err
		}
		if backend == nil {
			return errors.New("MCP factory returned no backend")
		}
		c.backend = backend
	}
	tools, err := c.backend.Tools(ctx)
	if err != nil {
		return err
	}
	present := map[string]bool{}
	for _, t := range tools {
		schema := t.InputSchema()
		if schema == nil || schema["type"] != "object" {
			return fmt.Errorf("tool %q has no object input schema", t.Name())
		}
		annotations := &mcp.ToolAnnotations{ReadOnlyHint: true}
		if c.owner.destructiveHint {
			annotations.ReadOnlyHint = t.IsReadOnly(nil)
			destructive := t.IsDestructive(nil)
			annotations.DestructiveHint = &destructive
		}
		description := &mcp.Tool{Name: t.Name(), Description: t.Description(), InputSchema: schema, Annotations: annotations}
		encoded, err := json.Marshal(description)
		if err != nil {
			return fmt.Errorf("tool %q schema: %w", t.Name(), err)
		}
		present[t.Name()] = true
		if c.schemas[t.Name()] == string(encoded) {
			continue
		}
		c.server.AddTool(description, c.callTool)
		c.schemas[t.Name()] = string(encoded)
	}
	for name := range c.schemas {
		if !present[name] {
			c.server.RemoveTools(name)
			delete(c.schemas, name)
		}
	}
	return nil
}

func (c *client) callTool(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	c.mu.Lock()
	backend := c.backend
	c.mu.Unlock()
	block, err := backend.Call(ctx, req.Params.Name, req.Params.Arguments)
	if err != nil {
		return errorResult(err), nil
	}
	return contentResult(block), nil
}

func errorResult(err error) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}
}
func contentResult(block *tool.ContentBlock) *mcp.CallToolResult {
	result := &mcp.CallToolResult{}
	if block == nil {
		return result
	}
	result.IsError = block.IsError
	var appendBlock func(*tool.ContentBlock)
	appendBlock = func(block *tool.ContentBlock) {
		if block.Text != "" {
			result.Content = append(result.Content, &mcp.TextContent{Text: block.Text})
		}
		if block.Type == "image" && block.Data != "" {
			data, err := base64.StdEncoding.DecodeString(block.Data)
			if err != nil {
				result.IsError = true
				result.Content = append(result.Content, &mcp.TextContent{Text: "Invalid image returned by SolCode tool: " + err.Error()})
			} else {
				result.Content = append(result.Content, &mcp.ImageContent{Data: data, MIMEType: block.MimeType})
			}
		}
		for _, image := range block.Images {
			appendBlock(&image)
		}
	}
	appendBlock(block)
	return result
}

func (c *client) close() error {
	c.cancel()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	if c.backend != nil {
		return c.backend.Close()
	}
	return nil
}

func (h *Handler) Close() error {
	h.mu.Lock()
	h.closed = true
	clients := make([]*client, 0, len(h.clients))
	for c := range h.clients {
		c.stopIdleTimerLocked()
		clients = append(clients, c)
	}
	h.mu.Unlock()
	var errs []error
	for _, c := range clients {
		if err := c.close(); err != nil {
			errs = append(errs, err)
		}
		if err := c.session.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
