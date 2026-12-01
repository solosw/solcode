// Package openai implements optional model capabilities using the OpenAI
// Embeddings and Chat Completions HTTP APIs. No SDK dependencies are required.
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/embedding"
)

const maxResponseBytes = 16 << 20

// StructuredOutputMode controls the wire format of extraction and summary calls.
// It never changes local output validation and never enables automatic fallback.
type StructuredOutputMode string

const (
	StructuredJSONSchema StructuredOutputMode = "json_schema"
	StructuredJSONObject StructuredOutputMode = "json_object"
)

// TokenLimitField selects an explicitly supported provider parameter.
type TokenLimitField string

const (
	TokenLimitCompletion TokenLimitField = "max_completion_tokens"
	TokenLimitLegacy     TokenLimitField = "max_tokens"
)

// Config pins model selection and the embedding space. BaseURL includes the API
// version prefix, e.g. https://api.openai.com/v1. Empty BaseURL uses that endpoint.
// Empty APIKey omits Authorization for unauthenticated compatible local services;
// hosted OpenAI requires a key supplied by the caller. No environment is read.
type Config struct {
	BaseURL        string
	APIKey         string
	Organization   string
	Project        string
	ChatModel      string
	EmbeddingModel string
	Space          embedding.Space
	HTTPClient     *http.Client
	DocumentPrefix string
	QueryPrefix    string
	// SendDimensions sends Space.Dimensions in the embedding request. Enable only
	// for models supporting the dimensions parameter; response dimensions are
	// always validated, even when the parameter is omitted.
	SendDimensions bool
	// StructuredOutput defaults to strict json_schema. Select json_object only
	// for services/models that support JSON mode but not structured output.
	StructuredOutput StructuredOutputMode
	// TokenLimitField defaults to max_completion_tokens; legacy services may
	// explicitly select max_tokens. Never silently retry with a different field.
	TokenLimitField TokenLimitField
	// MaxOutputTokens optionally caps all chat outputs, including reasoning and
	// the structured JSON envelope. Summary requests may impose a smaller cap.
	MaxOutputTokens int
	// Temperature is optional. Nil omits the parameter for models that do not
	// support it. The pointed value is copied at construction.
	Temperature *float64
}

// Client is immutable after New. It does not own models, storage or the caller's
// HTTP client. Construction performs no network I/O and starts no background work.
type Client struct {
	baseURL          string
	apiKey           string
	organization     string
	project          string
	chatModel        string
	embeddingModel   string
	space            embedding.Space
	httpClient       *http.Client
	documentPrefix   string
	queryPrefix      string
	sendDimensions   bool
	structuredOutput StructuredOutputMode
	tokenLimitField  TokenLimitField
	maxOutputTokens  int
	temperature      *float64
}

func New(config Config) (*Client, error) {
	if strings.TrimSpace(config.ChatModel) == "" || strings.TrimSpace(config.EmbeddingModel) == "" {
		return nil, fmt.Errorf("%w: chat and embedding models are required", memory.ErrInvalid)
	}
	if err := config.Space.Validate(); err != nil {
		return nil, err
	}
	base := config.BaseURL
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	parsed, err := url.Parse(base)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return nil, fmt.Errorf("%w: base URL must be HTTP(S) without credentials, query or fragment", memory.ErrInvalid)
	}
	for _, value := range []string{config.APIKey, config.Organization, config.Project} {
		if strings.ContainsAny(value, "\r\n") {
			return nil, fmt.Errorf("%w: invalid authentication header", memory.ErrInvalid)
		}
	}
	mode := config.StructuredOutput
	if mode == "" {
		mode = StructuredJSONSchema
	}
	if mode != StructuredJSONSchema && mode != StructuredJSONObject {
		return nil, fmt.Errorf("%w: unsupported structured output mode", memory.ErrInvalid)
	}
	field := config.TokenLimitField
	if field == "" {
		field = TokenLimitCompletion
	}
	if field != TokenLimitCompletion && field != TokenLimitLegacy {
		return nil, fmt.Errorf("%w: unsupported token limit field", memory.ErrInvalid)
	}
	if config.MaxOutputTokens < 0 {
		return nil, fmt.Errorf("%w: negative chat token limit", memory.ErrInvalid)
	}
	var temperature *float64
	if config.Temperature != nil {
		value := *config.Temperature
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 2 {
			return nil, fmt.Errorf("%w: temperature must be finite and between 0 and 2", memory.ErrInvalid)
		}
		temperature = &value
	}
	client := &http.Client{Timeout: 2 * time.Minute}
	if config.HTTPClient != nil {
		copyClient := *config.HTTPClient
		client = &copyClient
	}
	// Do not forward bearer credentials or input data through redirects. Copy the
	// supplied client so its redirect policy and transport ownership stay intact.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{baseURL: strings.TrimRight(base, "/"), apiKey: config.APIKey, organization: config.Organization, project: config.Project,
		chatModel: config.ChatModel, embeddingModel: config.EmbeddingModel, space: config.Space, httpClient: client,
		documentPrefix: config.DocumentPrefix, queryPrefix: config.QueryPrefix, sendDimensions: config.SendDimensions,
		structuredOutput: mode, tokenLimitField: field, maxOutputTokens: config.MaxOutputTokens, temperature: temperature}, nil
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
	input := map[string]any{"model": c.embeddingModel, "input": texts, "encoding_format": "float"}
	if c.sendDimensions {
		input["dimensions"] = c.space.Dimensions
	}
	var response struct {
		Data []struct {
			Index     *int
			Embedding []json.RawMessage
		}
	}
	if err := c.post(ctx, "/embeddings", input, &response); err != nil {
		return embedding.Result{}, err
	}
	if len(response.Data) != len(texts) {
		return embedding.Result{}, fmt.Errorf("%w: embedding batch size mismatch", memory.ErrInvalid)
	}
	result := embedding.Result{Space: c.space, Vectors: make([][]float32, len(texts))}
	seen := make([]bool, len(texts))
	for _, entry := range response.Data {
		if entry.Index == nil || *entry.Index < 0 || *entry.Index >= len(texts) || seen[*entry.Index] {
			return embedding.Result{}, fmt.Errorf("%w: invalid or repeated embedding index", memory.ErrInvalid)
		}
		seen[*entry.Index] = true
		if len(entry.Embedding) != c.space.Dimensions {
			return embedding.Result{}, fmt.Errorf("%w: embedding dimensions mismatch", memory.ErrInvalid)
		}
		vector := make([]float32, len(entry.Embedding))
		for i, number := range entry.Embedding {
			if bytes.Equal(bytes.TrimSpace(number), []byte("null")) {
				return embedding.Result{}, fmt.Errorf("%w: embedding coordinates must be numbers", memory.ErrInvalid)
			}
			if err := json.Unmarshal(number, &vector[i]); err != nil {
				return embedding.Result{}, fmt.Errorf("%w: invalid float32 embedding coordinate", memory.ErrInvalid)
			}
		}
		result.Vectors[*entry.Index] = vector
	}
	if err := result.ValidateFor(req); err != nil {
		return embedding.Result{}, err
	}
	return result, nil
}

type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type outputSchema struct {
	Name   string
	Schema json.RawMessage
}
type chatResponse struct{ Content string }

// Chat performs a non-streaming text-only completion. Tools, images and streaming
// are not part of this adapter. Refusals and truncated outputs are errors.
func (c *Client) Chat(ctx context.Context, messages []Message) (string, error) {
	response, err := c.chat(ctx, messages, nil, 0)
	return response.Content, err
}

func (c *Client) chat(ctx context.Context, messages []Message, schema *outputSchema, budget int) (chatResponse, error) {
	if err := ctx.Err(); err != nil {
		return chatResponse{}, err
	}
	if len(messages) == 0 {
		return chatResponse{}, fmt.Errorf("%w: chat messages required", memory.ErrInvalid)
	}
	for _, message := range messages {
		if (message.Role != "system" && message.Role != "user" && message.Role != "assistant") || strings.TrimSpace(message.Content) == "" {
			return chatResponse{}, fmt.Errorf("%w: chat message role/content invalid", memory.ErrInvalid)
		}
	}
	limit := budget
	if c.maxOutputTokens > 0 && (limit == 0 || c.maxOutputTokens < limit) {
		limit = c.maxOutputTokens
	}
	input := map[string]any{"model": c.chatModel, "messages": messages, "stream": false, "n": 1}
	if c.temperature != nil {
		input["temperature"] = *c.temperature
	}
	if limit > 0 {
		input[string(c.tokenLimitField)] = limit
	}
	if schema != nil {
		format := map[string]any{"type": string(c.structuredOutput)}
		if c.structuredOutput == StructuredJSONSchema {
			format["json_schema"] = map[string]any{"name": schema.Name, "strict": true, "schema": schema.Schema}
		}
		input["response_format"] = format
	}
	var response struct {
		Choices []struct {
			Index   *int
			Message struct {
				Role    string
				Content *string
				Refusal *string
			}
			FinishReason string `json:"finish_reason"`
		}
		Usage *struct {
			CompletionTokens *int `json:"completion_tokens"`
		}
	}
	if err := c.post(ctx, "/chat/completions", input, &response); err != nil {
		return chatResponse{}, err
	}
	if len(response.Choices) != 1 {
		return chatResponse{}, fmt.Errorf("%w: exactly one chat choice required", memory.ErrInvalid)
	}
	choice := response.Choices[0]
	if choice.Index == nil || *choice.Index != 0 || choice.FinishReason != "stop" || choice.Message.Content == nil || strings.TrimSpace(*choice.Message.Content) == "" ||
		(choice.Message.Role != "" && choice.Message.Role != "assistant") || (choice.Message.Refusal != nil && *choice.Message.Refusal != "") {
		return chatResponse{}, fmt.Errorf("%w: incomplete, refused or unsupported chat output", memory.ErrInvalid)
	}
	if response.Usage != nil && response.Usage.CompletionTokens != nil {
		used := *response.Usage.CompletionTokens
		if used < 0 || (limit > 0 && used > limit) {
			return chatResponse{}, fmt.Errorf("%w: chat output exceeds token budget", memory.ErrInvalid)
		}
	}
	return chatResponse{Content: *choice.Message.Content}, nil
}

// HTTPError retains status and machine-readable service identifiers while its
// Error string omits request/response bodies, bearer keys and model input.
// A service error envelope in an HTTP 200 response is also returned as HTTPError.
type HTTPError struct {
	StatusCode int
	Code       string
	Type       string
	RequestID  string
}

func (e *HTTPError) Error() string { return fmt.Sprintf("openai: HTTP status %d", e.StatusCode) }

func (c *Client) post(ctx context.Context, endpoint string, input, output any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return fmt.Errorf("openai: encode request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("openai: create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	if c.organization != "" {
		req.Header.Set("OpenAI-Organization", c.organization)
	}
	if c.project != "" {
		req.Header.Set("OpenAI-Project", c.project)
	}
	response, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("openai: request: %w", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("openai: read response: %w", err)
	}
	failure := response.StatusCode < 200 || response.StatusCode >= 300
	if len(body) > maxResponseBytes {
		if failure {
			return &HTTPError{StatusCode: response.StatusCode, RequestID: response.Header.Get("X-Request-ID")}
		}
		return fmt.Errorf("%w: OpenAI response exceeds byte limit", memory.ErrInvalid)
	}
	var envelope struct{ Error json.RawMessage }
	if err := decodeJSON(body, &envelope, false); err != nil {
		if failure {
			return &HTTPError{StatusCode: response.StatusCode, RequestID: response.Header.Get("X-Request-ID")}
		}
		return fmt.Errorf("openai: decode response: %w", err)
	}
	hasError := len(envelope.Error) > 0 && !bytes.Equal(bytes.TrimSpace(envelope.Error), []byte("null"))
	if failure || hasError {
		result := &HTTPError{StatusCode: response.StatusCode, RequestID: response.Header.Get("X-Request-ID")}
		var details struct {
			Code json.RawMessage
			Type string
		}
		if json.Unmarshal(envelope.Error, &details) == nil {
			result.Type = details.Type
			// Services occasionally use numeric/null codes. Preserve string codes only.
			_ = json.Unmarshal(details.Code, &result.Code)
		}
		return result
	}
	if err := decodeJSON(body, output, false); err != nil {
		return fmt.Errorf("openai: decode response: %w", err)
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
