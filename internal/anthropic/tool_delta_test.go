package anthropic

import (
	"slices"
	"strings"
	"testing"
)

func TestToolInputDeltaIdentity(t *testing.T) {
	type fragment struct{ id, name, delta string }
	var got []fragment
	req := MessageRequest{Stream: true, OnToolInputDelta: func(id, name, delta string) { got = append(got, fragment{id, name, delta}) }}
	check := func(err error, want ...fragment) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %#v, want %#v", got, want)
		}
		got = nil
	}
	sse := func(events ...string) *strings.Reader {
		return strings.NewReader("data: " + strings.Join(events, "\n\ndata: ") + "\n\n")
	}
	_, err := decodeAnthropicStream(sse(
		`{"type":"message_start","message":{"type":"message","role":"assistant"}}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"a","name":"View","input":{}}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":""}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{"}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"}"}}`,
	), req)
	check(err, fragment{"a", "View", "{"}, fragment{"a", "View", "}"})
	_, err = (&Client{}).consumeOpenAIStream(sse(
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"a","function":{"name":"View","arguments":"{"}},{"index":0,"id":"b","function":{"name":"LS"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{}"}},{"index":1,"function":{"arguments":"}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":2,"function":{"arguments":"{}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":2,"id":"late","function":{"name":"Grep"}}]}}]}`,
		"[DONE]",
	), req)
	check(err, fragment{"a", "View", "{"}, fragment{"b", "LS", "{}"}, fragment{"a", "View", "}"}, fragment{"late", "Grep", "{}"})
	_, err = consumeResponsesStream(sse(
		`{"type":"response.output_item.added","output_index":2,"item":{"type":"function_call","id":"fc_1","call_id":"a","name":"View"}}`,
		`{"type":"response.function_call_arguments.delta","output_index":2,"delta":"{"}`,
		`{"type":"response.function_call_arguments.delta","output_index":2,"delta":"}"}`,
		`{"type":"response.function_call_arguments.done","output_index":2,"arguments":"{}"}`,
		`{"type":"response.completed","response":{"status":"completed"}}`,
	), req)
	check(err, fragment{"a", "View", "{"}, fragment{"a", "View", "}"})
}
