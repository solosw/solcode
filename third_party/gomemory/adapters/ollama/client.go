// Package ollama implements optional local-model capabilities over Ollama's native
// HTTP API. It never downloads models or creates storage. Callers pin the model
// revision, prefixes and dimensions in an immutable embedding.Space ID.
package ollama

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/embedding"
)

const maxResponseBytes = 16 << 20

// Config selects already available models. Space.ID must identify the exact
// embedding model revision and both prefixes; dimensions alone are insufficient.
// A Client reports the configured space without probing or changing the server.
type Config struct {
	BaseURL        string
	ChatModel      string
	EmbeddingModel string
	Space          embedding.Space
	HTTPClient     *http.Client
	DocumentPrefix string
	QueryPrefix    string
	// ContextWindow sets Ollama num_ctx; zero keeps the server default.
	ContextWindow int
}

// Client is safe for concurrent use when the supplied HTTPClient is. Its
// configuration is immutable after New. The caller owns the HTTP client.
type Client struct {
	baseURL        string
	chatModel      string
	embeddingModel string
	space          embedding.Space
	httpClient     *http.Client
	documentPrefix string
	queryPrefix    string
	contextWindow  int
}

// New validates configuration without connecting to Ollama. Empty BaseURL uses
// the standard local Ollama service. Models are always explicitly configured.
func New(config Config) (*Client, error) {
	if config.ContextWindow < 0 {
		return nil, fmt.Errorf("%w: context window must be nonnegative", memory.ErrInvalid)
	}
	if strings.TrimSpace(config.ChatModel) == "" || strings.TrimSpace(config.EmbeddingModel) == "" {
		return nil, fmt.Errorf("%w: chat and embedding models are required", memory.ErrInvalid)
	}
	if err := config.Space.Validate(); err != nil {
		return nil, err
	}
	base := config.BaseURL
	if base == "" {
		base = "http://127.0.0.1:11434"
	}
	parsed, err := url.Parse(base)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return nil, fmt.Errorf("%w: base URL must be an HTTP(S) service URL without credentials, query or fragment", memory.ErrInvalid)
	}
	client := config.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	return &Client{baseURL: strings.TrimRight(base, "/"), chatModel: config.ChatModel,
		embeddingModel: config.EmbeddingModel, space: config.Space, httpClient: client,
		documentPrefix: config.DocumentPrefix, queryPrefix: config.QueryPrefix, contextWindow: config.ContextWindow}, nil
}

func (c *Client) Space(ctx context.Context) (embedding.Space, error) {
	if err := ctx.Err(); err != nil {
		return embedding.Space{}, err
	}
	return c.space, nil
}

func (c *Client) Embed(ctx context.Context, req embedding.Request) (embedding.Result, error) {
	if err := ctx.Err(); err != nil {
		return embedding.Result{}, err
	}
	if err := req.Validate(); err != nil {
		return embedding.Result{}, err
	}
	if req.Space != c.space {
		return embedding.Result{}, fmt.Errorf("%w: embedding space mismatch", memory.ErrInvalid)
	}
	prefix := c.documentPrefix
	if req.Purpose == embedding.PurposeQuery {
		prefix = c.queryPrefix
	}
	texts := make([]string, len(req.Texts))
	for i, text := range req.Texts {
		texts[i] = prefix + text
	}
	request := struct {
		Model    string   `json:"model"`
		Input    []string `json:"input"`
		Truncate bool     `json:"truncate"`
	}{c.embeddingModel, texts, false}
	var response struct {
		Embeddings [][]float32 `json:"embeddings"`
	}
	if err := c.post(ctx, "/api/embed", request, &response); err != nil {
		return embedding.Result{}, err
	}
	result := embedding.Result{Space: c.space, Vectors: response.Embeddings}
	if err := result.ValidateFor(req); err != nil {
		return embedding.Result{}, err
	}
	return result, nil
}

// Message is a plain-text chat message. Content is never interpolated into
// another message's role. Chat accepts system, user and assistant roles.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatResponse struct {
	Message    Message `json:"message"`
	Done       *bool   `json:"done"`
	DoneReason string  `json:"done_reason"`
	EvalCount  int     `json:"eval_count"`
}

// Chat uses deterministic temperature zero and non-streaming responses. It is
// also usable as a common benchmark answerer, independently of Extract.
func (c *Client) Chat(ctx context.Context, messages []Message) (string, error) {
	response, err := c.chat(ctx, messages, nil, 0)
	return response.Message.Content, err
}

func (c *Client) chat(ctx context.Context, messages []Message, format any, maxTokens int) (chatResponse, error) {
	if err := ctx.Err(); err != nil {
		return chatResponse{}, err
	}
	if len(messages) == 0 {
		return chatResponse{}, fmt.Errorf("%w: chat messages required", memory.ErrInvalid)
	}
	for _, message := range messages {
		if (message.Role != "system" && message.Role != "user" && message.Role != "assistant") || strings.TrimSpace(message.Content) == "" {
			return chatResponse{}, fmt.Errorf("%w: chat messages require a supported role and content", memory.ErrInvalid)
		}
	}
	options := map[string]any{"temperature": 0}
	if c.contextWindow > 0 {
		options["num_ctx"] = c.contextWindow
	}
	if maxTokens > 0 {
		options["num_predict"] = maxTokens
	}
	request := struct {
		Model    string         `json:"model"`
		Messages []Message      `json:"messages"`
		Stream   bool           `json:"stream"`
		Format   any            `json:"format,omitempty"`
		Options  map[string]any `json:"options"`
	}{c.chatModel, messages, false, format, options}
	var response chatResponse
	if err := c.post(ctx, "/api/chat", request, &response); err != nil {
		return chatResponse{}, err
	}
	if response.Done == nil || !*response.Done || response.DoneReason == "length" || strings.TrimSpace(response.Message.Content) == "" || (response.Message.Role != "" && response.Message.Role != "assistant") {
		return chatResponse{}, fmt.Errorf("%w: incomplete or empty chat response", memory.ErrInvalid)
	}
	if response.EvalCount < 0 || (maxTokens > 0 && response.EvalCount > maxTokens) {
		return chatResponse{}, fmt.Errorf("%w: chat output exceeds token budget", memory.ErrInvalid)
	}
	return response, nil
}

// HTTPError reports service failure without echoing request/response content.
// Model errors and transport errors are never treated as empty successful output.
type HTTPError struct{ StatusCode int }

func (e *HTTPError) Error() string { return fmt.Sprintf("ollama: HTTP status %d", e.StatusCode) }

func (c *Client) post(ctx context.Context, endpoint string, input, output any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return fmt.Errorf("ollama: encode request: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("ollama: create request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := c.httpClient.Do(request)
	if err != nil {
		return fmt.Errorf("ollama: request: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return &HTTPError{StatusCode: response.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("ollama: read response: %w", err)
	}
	if len(body) > maxResponseBytes {
		return fmt.Errorf("%w: Ollama response exceeds %d bytes", memory.ErrInvalid, maxResponseBytes)
	}
	var envelope struct {
		Error string `json:"error"`
	}
	if err := decodeJSON(body, &envelope, false); err != nil {
		return fmt.Errorf("ollama: decode response: %w", err)
	}
	if envelope.Error != "" {
		return fmt.Errorf("ollama: service returned an error")
	}
	if err := decodeJSON(body, output, false); err != nil {
		return fmt.Errorf("ollama: decode response: %w", err)
	}
	return ctx.Err()
}

func decodeJSON(body []byte, target any, strict bool) error {
	if bytes.Equal(bytes.TrimSpace(body), []byte("null")) {
		return fmt.Errorf("%w: JSON object required", memory.ErrInvalid)
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	if strict {
		decoder.DisallowUnknownFields()
	}
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return fmt.Errorf("%w: trailing JSON data", memory.ErrInvalid)
	}
	return nil
}

var _ embedding.Embedder = (*Client)(nil)
