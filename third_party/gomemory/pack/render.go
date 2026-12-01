package pack

import (
	"encoding/json"
	"fmt"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/consolidate"
)

// RenderContext serializes memory as JSON data, without assigning message roles.
// TokenCount is deliberately excluded: it describes this text and must not
// recursively change it. Count the returned text with the target tokenizer;
// system messages, questions, chat templates and reply reserves are additional.
// Empty context renders as an empty string. No content is truncated or inferred.
func RenderContext(bundle Bundle) (string, error) {
	if len(bundle.Items) == 0 && bundle.Summary == nil {
		return "", nil
	}
	for _, item := range bundle.Items {
		if err := item.Snapshot.Validate(); err != nil {
			return "", err
		}
	}
	data, err := json.Marshal(struct {
		Type    string                     `json:"type"`
		Items   []Item                     `json:"items,omitempty"`
		Summary *consolidate.SummaryResult `json:"summary,omitempty"`
		Sources []memory.SourceRef         `json:"sources,omitempty"`
	}{"memory_context", bundle.Items, bundle.Summary, bundle.Sources})
	if err != nil {
		return "", fmt.Errorf("%w: render context: %v", memory.ErrInvalid, err)
	}
	return string(data), nil
}
