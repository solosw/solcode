package config

import (
	"encoding/json"
	"testing"
)

func TestOpenRouterCatalogModalities(t *testing.T) {
	for _, tc := range []struct {
		name, raw                                           string
		input, output, imagesAPI, embedding, nonChat, known bool
	}{
		{name: "vision text output", raw: `{"architecture":{"input_modalities":["text","image"],"output_modalities":["text"]}}`, input: true, known: true},
		{name: "image generation via chat", raw: `{"architecture":{"input_modalities":["text"],"output_modalities":["text","image"]},"supported_endpoints":["chat/completions"]}`, output: true, nonChat: true, known: true},
		{name: "known Images API", raw: `{"architecture":{"input_modalities":["image","text"],"output_modalities":["image"]},"supported_endpoints":["/v1/images/generations"]}`, input: true, output: true, imagesAPI: true, nonChat: true, known: true},
		{name: "embedding vectors", raw: `{"architecture":{"input_modalities":["text"],"output_modalities":["embedding"]}}`, embedding: true, nonChat: true, known: true},
		{name: "normalized modalities", raw: `{"architecture":{"input_modalities":[" Image "],"output_modalities":[" IMAGE "]}}`, input: true, output: true, nonChat: true, known: true},
		{name: "combined top and nested", raw: `{"input_modalities":["image"],"architecture":{"input_modalities":["text"],"output_modalities":["text"]},"output_modalities":["image"]}`, input: true, output: true, nonChat: true, known: true},
		{name: "input only cannot generate", raw: `{"architecture":{"input_modalities":["image"]}}`, input: true},
		{name: "invalid modality types", raw: `{"architecture":{"input_modalities":"image","output_modalities":true}}`},
		{name: "unknown modality", raw: `{"architecture":{"output_modalities":["unsupported"]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := parseCatalogMetadata(json.RawMessage(tc.raw), "private-model")
			if m == nil {
				m = &catalogMetadata{}
			}
			if m.imageInput != tc.input || m.imageOutput != tc.output || m.image != tc.imagesAPI || m.embedding != tc.embedding || m.nonChat != tc.nonChat || m.classificationKnown != tc.known {
				t.Fatalf("unexpected catalog capabilities: %+v", m)
			}
		})
	}
}

func TestCatalogJevIdentification(t *testing.T) {
	for _, tc := range []struct {
		raw, id string
		jev     bool
	}{
		{`{}`, "jev-latest", true},
		{`{"architecture":{"input_modalities":["text"],"output_modalities":["text"]}}`, "typesafe/Jev-1", true},
		{`{"task":"system-one"}`, "private-decision", true},
		{`{"supported_endpoints":["/v1/systemone"]}`, "private-decision", true},
		{`{"capabilities":{"jev":false}}`, "private-decision", false},
		{`{"task":"classification"}`, "bert-classifier", false},
		{`{}`, "not-a-jev-model", false},
	} {
		m := parseCatalogMetadata(json.RawMessage(tc.raw), tc.id)
		if m == nil {
			m = &catalogMetadata{}
		}
		if m.jev != tc.jev {
			t.Fatalf("%s %s: unexpected Jev classification: %+v", tc.id, tc.raw, m)
		}
		if tc.jev && (!m.nonChat || !m.classificationKnown) {
			t.Fatalf("Jev must be excluded from text generation: %+v", m)
		}
	}
}
