package ollama

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/consolidate"
	"github.com/solosw/gomemory/extract"
)

// Inspect the actual schema sent to the provider, rather than only exercising
// rejection after generation. Previously attributed requests allowed [] here.
func TestExtractConstrainsSourcesFromEachRequest(t *testing.T) {
	partition := testPartition()
	existing := memory.Memory{Ref: memory.MemoryRef{Partition: partition, ID: "existing"}, Version: 7, Content: "Existing fact", Sources: []memory.SourceRef{{ID: "message"}}}
	for _, tc := range []struct {
		name        string
		sources     []memory.SourceRef
		existing    []memory.Memory
		count       int
		emptyDrafts bool
	}{
		{name: "attributed", sources: []memory.SourceRef{{ID: "message"}}, count: 1},
		{name: "unattributed", count: 0},
		{name: "existing-only", existing: []memory.Memory{existing}, count: 2},
		{name: "deduplicated-message-and-existing", sources: []memory.SourceRef{{ID: "message"}, {ID: "message"}}, existing: []memory.Memory{existing}, count: 2},
		{name: "multiple-sources", sources: []memory.SourceRef{{ID: "one"}, {ID: "two"}, {ID: "three"}}, count: 3},
		{name: "no-reusable-facts", sources: []memory.SourceRef{{ID: "message"}}, count: 1, emptyDrafts: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Format struct {
						Properties struct {
							Drafts struct {
								Items struct {
									Properties struct {
										Sources sourceSchema `json:"source_indices"`
									}
								}
							}
						}
					}
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
				}
				assertSourceSchema(t, request.Format.Properties.Drafts.Items.Properties.Sources, tc.count)
				if tc.emptyDrafts {
					chatReply(w, `{"drafts":[]}`)
					return
				}
				indices := []int{}
				if tc.count > 0 {
					indices = []int{tc.count - 1}
				}
				output, _ := json.Marshal(map[string]any{"drafts": []any{map[string]any{"content": "Supported fact", "kind": "fact", "source_indices": indices}}})
				chatReply(w, string(output))
			})
			result, err := client.Extract(context.Background(), extract.Request{Partition: partition, Messages: []extract.Message{{Content: "Input fact", Sources: tc.sources}}, Existing: tc.existing})
			if err != nil {
				t.Fatal(err)
			}
			if tc.emptyDrafts {
				if len(result.Drafts) != 0 {
					t.Fatal("empty extraction rejected")
				}
				return
			}
			if len(result.Drafts) != 1 {
				t.Fatalf("unexpected output %+v", result)
			}
			wantSources := 0
			if tc.count > 0 {
				wantSources = 1
			}
			if len(result.Drafts[0].Sources) != wantSources {
				t.Fatalf("wrong provenance %+v", result.Drafts[0].Sources)
			}
		})
	}
}

func TestSummarizeConstrainsSourcesFromEachRequest(t *testing.T) {
	for _, count := range []int{0, 1, 3} {
		t.Run(string(rune('0'+count)), func(t *testing.T) {
			t.Parallel()
			sources := []memory.SourceRef{{ID: "one"}, {ID: "two"}, {ID: "three"}}[:count]
			client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Format struct {
						Properties struct {
							Sources sourceSchema `json:"source_indices"`
						}
					}
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
				}
				assertSourceSchema(t, request.Format.Properties.Sources, count)
				indices := []int{}
				if count > 0 {
					indices = []int{count - 1}
				}
				output, _ := json.Marshal(map[string]any{"content": "Supported summary", "source_indices": indices})
				chatReply(w, string(output))
			})
			_, err := client.Summarize(context.Background(), consolidate.SummaryRequest{Partition: testPartition(), MaxOutputTokens: 64, Items: []consolidate.SummaryItem{{Content: "Input fact", Sources: sources}}})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

type sourceSchema struct {
	Type        string
	MinItems    *int
	MaxItems    *int
	UniqueItems bool
	Items       struct {
		Type    string
		Minimum *int
		Maximum *int
	}
}

func assertSourceSchema(t *testing.T, schema sourceSchema, count int) {
	t.Helper()
	if schema.Type != "array" || schema.Items.Type != "integer" || !schema.UniqueItems || schema.Items.Minimum == nil || *schema.Items.Minimum != 0 {
		t.Errorf("invalid source index type/bounds: %+v", schema)
	}
	if schema.MaxItems == nil || *schema.MaxItems != count {
		t.Errorf("schema must bound the number of citations to %d: %+v", count, schema)
	}
	if count > 0 {
		if schema.MinItems == nil || *schema.MinItems != 1 {
			t.Errorf("attributed output must require at least one source: %+v", schema)
		}
		if schema.Items.Maximum == nil || *schema.Items.Maximum != count-1 {
			t.Errorf("schema allows invented indices: %+v", schema)
		}
	} else if schema.MinItems != nil && *schema.MinItems != 0 {
		t.Errorf("unattributed output cannot require a source: %+v", schema)
	}
}
