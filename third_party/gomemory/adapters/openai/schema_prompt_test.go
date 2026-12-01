package openai

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/consolidate"
	"github.com/solosw/gomemory/extract"
)

func TestStructuredPromptsDescribeOutputInBothModes(t *testing.T) {
	for _, mode := range []StructuredOutputMode{StructuredJSONSchema, StructuredJSONObject} {
		for _, operation := range []string{"extract", "summarize"} {
			t.Run(string(mode)+"/"+operation, func(t *testing.T) {
				expected := extractionSchema.Schema
				output := `{"drafts":[{"content":"Supported fact","kind":"fact","source_indices":[0]}]}`
				if operation == "summarize" {
					expected = summarySchema.Schema
					output = `{"content":"Supported summary","source_indices":[0]}`
				}
				client := modelsClient(t, func(w http.ResponseWriter, r *http.Request) {
					var body struct {
						Messages []Message
						Format   struct{ Type string } `json:"response_format"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					if body.Format.Type != string(mode) {
						t.Errorf("changed response mode: %s", body.Format.Type)
					}
					if len(body.Messages) != 2 {
						t.Errorf("unexpected messages %+v", body.Messages)
					} else {
						if body.Messages[0].Role != "system" || !strings.Contains(body.Messages[0].Content, string(expected)) {
							t.Error("the model cannot see the output schema and allowed values in its instructions")
						}
						if strings.Contains(body.Messages[1].Content, "Required output JSON Schema") {
							t.Error("schema must be processing instructions, not source data")
						}
					}
					modelsReply(t, w, output, 1)
				})
				client.structuredOutput = mode
				sources := []memory.SourceRef{{ID: "source"}}
				var err error
				if operation == "extract" {
					_, err = client.Extract(context.Background(), extract.Request{Partition: modelsPartition(), Messages: []extract.Message{{Content: "Input fact", Sources: sources}}})
				} else {
					_, err = client.Summarize(context.Background(), consolidate.SummaryRequest{Partition: modelsPartition(), MaxOutputTokens: 64, Items: []consolidate.SummaryItem{{Content: "Input fact", Sources: sources}}})
				}
				if err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}
