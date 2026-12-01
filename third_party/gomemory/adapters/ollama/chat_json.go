package ollama

import (
	"context"
	"encoding/json"
	"fmt"
	memory "github.com/solosw/gomemory"
	"strings"
)

// ChatJSON requests native JSON/schema-constrained generation. It does not
// replace the caller's domain validation. An empty schema selects JSON mode.
// This is an optional concrete client method, not a new capability interface.
func (c *Client) ChatJSON(ctx context.Context, messages []Message, schema json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var format any = "json"
	if len(schema) > 0 {
		var object map[string]json.RawMessage
		if json.Unmarshal(schema, &object) != nil || object == nil {
			return "", fmt.Errorf("%w: schema must be a JSON object", memory.ErrInvalid)
		}
		// Preserve the schema as an object in the HTTP payload, never as quoted text.
		format = append(json.RawMessage(nil), schema...)
	}
	response, err := c.chat(ctx, messages, format, 0)
	if err != nil {
		return "", err
	}
	var object map[string]json.RawMessage
	if json.Unmarshal([]byte(strings.TrimSpace(response.Message.Content)), &object) != nil || object == nil {
		return "", fmt.Errorf("%w: structured chat must return one JSON object", memory.ErrInvalid)
	}
	return response.Message.Content, nil
}
