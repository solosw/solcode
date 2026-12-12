package anthropic

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/media"
)

const testAudio = "RIFF1234WAVEfmt 12345678"
const testVideo = "\x00\x00\x00\x18ftypisom123456789012"
const testVideoResponse = `{"status":"completed","usage":{"input_tokens":10,"output_tokens":2},"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"scene details"}]}]}`

func isolateMediaCache(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	for _, key := range []string{"HOME", "XDG_CACHE_HOME", "LocalAppData"} {
		t.Setenv(key, dir)
	}
}

func newMediaToken(t *testing.T, name, data string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	token, err := media.New(path)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func TestChatMediaTransport(t *testing.T) {
	isolateMediaCache(t)
	audio := newMediaToken(t, "test.wav", testAudio)
	video := newMediaToken(t, "test.mp4", testVideo)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		for _, fragment := range []string{
			`"role":"tool","content":"caption\nend"`,
			`"input_audio":{"data":"` + base64.StdEncoding.EncodeToString([]byte(testAudio)) + `","format":"wav"}`,
			`"video_url":{"url":"data:video/mp4;base64,` + base64.StdEncoding.EncodeToString([]byte(testVideo)) + `"}`,
			`"text":"before"`, `"text":"after"`,
		} {
			if !strings.Contains(body, fragment) {
				t.Errorf("missing %q in %s", fragment, body)
			}
		}
		if strings.Contains(body, mediaPrefix) || strings.Count(body, `"type":"input_audio"`) != 2 || strings.Count(body, `"type":"video_url"`) != 2 {
			t.Errorf("media mapping: %s", body)
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	client := NewClient(Options{BaseURL: srv.URL, Format: FormatOpenAI})
	_, err := client.Create(t.Context(), MessageRequest{Model: "google/gemini-2.5-pro", Messages: []sdk.MessageParam{
		sdk.NewUserMessage(sdk.NewTextBlock("before\n" + audio + "\n" + video + "\nafter")),
		ToolResultMessage("call_1", "caption\n"+video+"\n"+audio+"\nend", false),
	}})
	if err != nil {
		t.Fatal(err)
	}
}

func TestResponsesMediaTransport(t *testing.T) {
	isolateMediaCache(t)
	audio := newMediaToken(t, "test.wav", testAudio)
	video := newMediaToken(t, "test.mp4", testVideo)
	var uploads, reads, main atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test" {
			t.Error("missing authorization")
		}
		if r.URL.Path == "/v1/files" {
			uploads.Add(1)
			file, _, err := r.FormFile("file")
			if err != nil {
				t.Error(err)
				return
			}
			defer file.Close()
			data, _ := io.ReadAll(file)
			if string(data) != testVideo || r.FormValue("purpose") != "user_data" || r.FormValue("expires_after[seconds]") != "3600" || r.ContentLength <= 0 {
				t.Error("invalid upload")
			}
			io.WriteString(w, `{"id":"file-test"}`)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body responsesRequest
		if err := json.Unmarshal(raw, &body); err != nil || strings.Contains(string(raw), mediaPrefix) || len(body.Tools) != 1 {
			t.Errorf("invalid body %s", raw)
			return
		}
		if body.Tools[0].Type == "video_read" {
			reads.Add(1)
			if !strings.Contains(string(raw), `"tools":[{"type":"video_read","execution":"server"}]`) || !strings.Contains(string(raw), `{"type":"input_video_reference","file_id":"file-test","execution":"server"}`) {
				t.Errorf("invalid video input %s", raw)
			}
		} else {
			main.Add(1)
			if strings.Contains(string(raw), "file-test") || !strings.Contains(string(raw), "scene details") {
				t.Errorf("unexpected summary input %s", raw)
			}
		}
		if body.Stream {
			if strings.Count(string(raw), `"type":"input_audio"`) != 2 || !strings.Contains(string(raw), base64.StdEncoding.EncodeToString([]byte(testAudio))) || !strings.Contains(string(raw), `"output":"caption"`) {
				t.Errorf("invalid audio/tool result %s", raw)
			}
			fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":%s}\n\n", testVideoResponse)
		} else {
			io.WriteString(w, testVideoResponse)
		}
	}))
	defer srv.Close()
	c := NewClient(Options{BaseURL: srv.URL + "/v1/responses", Format: FormatResponses, APIKey: "test"})
	req := MessageRequest{Model: "gpt-6.3-astra", Stream: true, Messages: []sdk.MessageParam{
		sdk.NewUserMessage(sdk.NewTextBlock("inspect\n" + audio + "\n" + video)), ToolResultMessage("call_1", "caption\n"+video+"\n"+audio, false),
	}}
	for i := range 4 {
		if i == 1 {
			req.Tools = []sdk.ToolUnionParam{{OfTool: &sdk.ToolParam{Name: "View", InputSchema: sdk.ToolInputSchemaParam{Properties: map[string]any{}}}}}
		}
		if i == 3 {
			req.Messages = append(req.Messages, sdk.NewUserMessage(sdk.NewTextBlock("what timestamp?")))
		}
		result, err := c.Create(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		want := int64(10)
		if i == 1 || i == 3 {
			want = 20
		}
		if result.Usage.InputTokens != want || result.Usage.OutputTokens != want/5 {
			t.Errorf("turn %d usage: %+v", i, result.Usage)
		}
	}
	if uploads.Load() != 1 || reads.Load() != 3 || main.Load() != 3 {
		t.Fatalf("uploads %d, reads %d, main %d", uploads.Load(), reads.Load(), main.Load())
	}
}

func TestVideoUploadFailureIsNotCached(t *testing.T) {
	isolateMediaCache(t)
	video := newMediaToken(t, "test.mp4", testVideo)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "upload denied", 403)
	}))
	defer srv.Close()
	c := NewClient(Options{Format: FormatResponses, BaseURL: srv.URL})
	c.SetMediaInputs("custom", false, true)
	for range 2 {
		_, err := c.Create(t.Context(), MessageRequest{Model: "custom", Messages: []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock(video))}})
		if err == nil || !strings.Contains(err.Error(), "upload denied") {
			t.Fatalf("unexpected error %v", err)
		}
	}
	if calls.Load() != 2 {
		t.Fatal("wrong request count")
	}
}

func TestMediaRequiresStandaloneReferenceAndCapableModel(t *testing.T) {
	isolateMediaCache(t)
	token := newMediaToken(t, "example.wav", testAudio)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		if strings.Contains(string(data), "input_audio") || strings.Contains(string(data), mediaPrefix) || !strings.Contains(string(data), "unavailable") {
			t.Errorf("unexpected media in %s", data)
		}
		io.WriteString(w, testVideoResponse)
	}))
	defer srv.Close()
	c := NewClient(Options{Format: FormatResponses, BaseURL: srv.URL})
	for _, test := range []struct{ model, text string }{{"text-only", token}, {"gpt-6.3-astra", "inline " + token}} {
		if _, err := c.Create(t.Context(), MessageRequest{Model: test.model, Messages: []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock(test.text))}}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUnavailableMedia(t *testing.T) {
	isolateMediaCache(t)
	token := newMediaToken(t, "test.wav", testAudio)
	ref, ok := media.Parse(token)
	if !ok {
		t.Fatal("failed to parse reference")
	}
	if err := os.Remove(ref.Path); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{FormatOpenAI, FormatResponses, FormatAnthropic} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			if strings.Contains(string(raw), mediaPrefix) || strings.Contains(string(raw), "input_audio") || !strings.Contains(string(raw), "unavailable") {
				t.Errorf("unexpected %s request %s", format, raw)
			}
			http.Error(w, "checked", 400)
		}))
		c := NewClient(Options{Format: format, BaseURL: srv.URL})
		_, err := c.Create(t.Context(), MessageRequest{Model: "gpt-6.3-astra", Messages: []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock(token + "\ninline " + token))}})
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), "checked") {
			t.Fatalf("unexpected %s error: %v", format, err)
		}
	}
}
