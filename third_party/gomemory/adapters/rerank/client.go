// Package rerank adapts an explicitly configured cross-encoder HTTP service to
// rank.Reranker. It starts no service and never downloads model weights.
package rerank

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/rank"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

const maxBody = 8 << 20

type Config struct {
	BaseURL, Model string
	HTTPClient     *http.Client
}
type Client struct {
	endpoint, model string
	client          *http.Client
}

var _ rank.Reranker = (*Client)(nil)

// New validates configuration without I/O. Empty BaseURL selects loopback port
// 8766. Redirects are disabled; the configured HTTP client is copied, not mutated.
func New(config Config) (*Client, error) {
	if config.BaseURL == "" {
		config.BaseURL = "http://127.0.0.1:8766"
	}
	u, err := url.Parse(config.BaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.TrimSpace(config.Model) == "" {
		return nil, fmt.Errorf("%w: HTTP base URL and model required", memory.ErrInvalid)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/rerank"
	u.RawPath = ""
	client := http.Client{Timeout: 2 * time.Minute}
	if config.HTTPClient != nil {
		client = *config.HTTPClient
		if client.Timeout == 0 {
			client.Timeout = 2 * time.Minute
		}
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{endpoint: u.String(), model: config.Model, client: &client}, nil
}

// Rerank requests all input indices, retains the authoritative snapshots locally
// and applies Limit only after scoring. Scores are finite higher-is-better model
// scores, not calibrated probabilities or scores comparable across models.
func (c *Client) Rerank(ctx context.Context, req rank.RerankRequest) (result rank.RerankResult, err error) {
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := req.Query.Validate(); err != nil {
		return result, err
	}
	if req.Limit <= 0 || strings.TrimSpace(req.Query.Text) == "" {
		return result, fmt.Errorf("%w: positive rerank limit and query required", memory.ErrInvalid)
	}
	candidates := make([]memory.Candidate, len(req.Candidates))
	documents := make([]string, len(req.Candidates))
	seen := map[memory.MemoryRef]bool{}
	now := time.Now()
	for i, item := range req.Candidates {
		m := item.Memory
		if m.Ref.Validate() != nil || m.Ref.Partition.Scope != req.Query.Scope || m.Version == 0 || !m.VisibleAt(now) || strings.TrimSpace(m.Content) == "" || math.IsNaN(item.RawScore) || math.IsInf(item.RawScore, 0) || seen[m.Ref] {
			return result, fmt.Errorf("%w: invalid, duplicate or foreign rerank candidate", memory.ErrInvalid)
		}
		seen[m.Ref] = true
		candidates[i] = item
		candidates[i].Memory = m.Clone()
		documents[i] = m.Content
	}
	if len(candidates) == 0 {
		return result, nil
	}
	scores, err := c.scoreDocuments(ctx, req.Query.Text, documents, c.endpoint)
	if err != nil {
		return result, err
	}
	ranked := make([]rank.RankedCandidate, len(candidates))
	for i, item := range candidates {
		ranked[i] = rank.RankedCandidate{Candidate: item, Score: scores[i]}
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].Score > ranked[j].Score })
	now = time.Now()
	for _, item := range ranked {
		if !item.Candidate.Memory.VisibleAt(now) {
			err = errors.Join(err, fmt.Errorf("%w: candidate expired during reranking", memory.ErrInvalid))
			continue
		}
		if len(result.Candidates) < req.Limit {
			result.Candidates = append(result.Candidates, item)
		}
	}
	return result, errors.Join(err, ctx.Err())
}

// Score accepts rendered evidence chains as derived model input; it never writes
// that text into a Memory. Its /score endpoint covers every document token in
// overlapping windows and averages the activated scores; /rerank is unchanged.
// The same strict response parser is used by Rerank.
func (c *Client) Score(ctx context.Context, query string, documents []string) ([]float64, error) {
	return c.scoreDocuments(ctx, query, documents, strings.TrimSuffix(c.endpoint, "/rerank")+"/score")
}

func (c *Client) scoreDocuments(ctx context.Context, query string, documents []string, endpoint string) ([]float64, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(query) == "" {
		return nil, fmt.Errorf("%w: scoring query required", memory.ErrInvalid)
	}
	for _, document := range documents {
		if strings.TrimSpace(document) == "" {
			return nil, fmt.Errorf("%w: empty scoring document", memory.ErrInvalid)
		}
	}
	if len(documents) == 0 {
		return nil, nil
	}
	payload, _ := json.Marshal(struct {
		Model     string   `json:"model"`
		Query     string   `json:"query"`
		Documents []string `json:"documents"`
		TopN      int      `json:"top_n"`
	}{c.model, query, documents, len(documents)})
	if len(payload) > maxBody {
		return nil, fmt.Errorf("%w: rerank request too large", memory.ErrInvalid)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("rerank: create request")
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := c.client.Do(request)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("rerank transport: %w", err), ctx.Err())
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("rerank: HTTP status %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxBody+1))
	if err != nil {
		return nil, errors.Join(fmt.Errorf("rerank response read: %w", err), ctx.Err())
	}
	if len(body) > maxBody {
		return nil, fmt.Errorf("%w: rerank response too large", memory.ErrInvalid)
	}
	scores, err := parseResults(body, len(documents))
	if err != nil {
		return nil, errors.Join(err, ctx.Err())
	}
	return scores, ctx.Err()
}

func parseResults(body []byte, count int) ([]float64, error) {
	invalid := func() ([]float64, error) {
		return nil, fmt.Errorf("%w: cross-encoder must return every input index exactly once with a finite numeric score", memory.ErrInvalid)
	}
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	if err := uniqueValue(d); err != nil {
		return invalid()
	}
	if _, err := d.Token(); err != io.EOF {
		return invalid()
	}
	var root map[string]json.RawMessage
	if json.Unmarshal(body, &root) != nil || len(root) != 1 || root["results"] == nil {
		return invalid()
	}
	var objects []map[string]json.RawMessage
	if json.Unmarshal(root["results"], &objects) != nil || objects == nil || len(objects) != count {
		return invalid()
	}
	scores := make([]float64, count)
	seen := make([]bool, count)
	for _, object := range objects {
		if len(object) != 2 || object["index"] == nil || object["score"] == nil {
			return invalid()
		}
		var index *int
		var score *float64
		if json.Unmarshal(object["index"], &index) != nil || json.Unmarshal(object["score"], &score) != nil || index == nil || score == nil || *index < 0 || *index >= count || seen[*index] || math.IsNaN(*score) || math.IsInf(*score, 0) {
			return invalid()
		}
		seen[*index] = true
		scores[*index] = *score
	}
	return scores, nil
}
func uniqueValue(d *json.Decoder) error {
	token, err := d.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := map[string]bool{}
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return err
			}
			name, ok := key.(string)
			if !ok || seen[name] {
				return fmt.Errorf("duplicate JSON key")
			}
			seen[name] = true
			if err := uniqueValue(d); err != nil {
				return err
			}
		}
	case '[':
		for d.More() {
			if err := uniqueValue(d); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unexpected delimiter")
	}
	_, err = d.Token()
	return err
}
