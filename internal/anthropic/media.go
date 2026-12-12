package anthropic

import (
	"bytes"
	"context"
	"encoding/base64"
	"path/filepath"
	"regexp"
	"strings"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/media"
)

type chatAudio struct {
	Data   string `json:"data"`
	Format string `json:"format"`
}

// SetMediaInputs opts additional compatible models into audio or video input.
// Configure it before sharing the client between requests.
func (c *Client) SetMediaInputs(model string, audio, video bool) {
	if c.mediaInputs == nil {
		c.mediaInputs = make(map[string]map[string]bool)
	}
	c.mediaInputs[model] = map[string]bool{"audio": audio, "video": video}
}

func (c *Client) allowsMedia(kind, model, format string) bool {
	return c.mediaInputs[model][kind] || media.Allowed(kind, model, c.baseURL, format)
}

const mediaPrefix = "[solcode-media:v1:"

var mediaToken = regexp.MustCompile(`\[solcode-media:v1:[A-Za-z0-9_=.:+/\-]+\]`)

func redactMediaTokens(body []byte) []byte {
	if !bytes.Contains(body, []byte(mediaPrefix)) {
		return body
	}
	return mediaToken.ReplaceAllLiteral(body, []byte("[media unavailable]"))
}

// Only a complete line may activate a reference. Keep other text contiguous.
func splitMedia(text string) []openAIContentPart {
	if !strings.Contains(text, mediaPrefix) {
		return []openAIContentPart{{Type: "text", Text: text}}
	}
	var parts []openAIContentPart
	var lines []string
	flush := func() {
		if len(lines) > 0 {
			if s := strings.Join(lines, "\n"); s != "" {
				parts = append(parts, openAIContentPart{Type: "text", Text: s})
			}
			lines = nil
		}
	}
	for line := range strings.SplitSeq(text, "\n") {
		token := strings.TrimSpace(line)
		if strings.HasPrefix(token, mediaPrefix) && strings.HasSuffix(token, "]") {
			if ref, ok := media.Parse(token); ok {
				flush()
				parts = append(parts, openAIContentPart{Type: ref.Kind, ref: &ref})
				continue
			}
		}
		lines = append(lines, mediaToken.ReplaceAllLiteralString(line, "[media unavailable]"))
	}
	flush()
	return parts
}

func (c *Client) encodeChatMedia(body *openAIChatRequest) {
	remaining := int64(media.MaxBytes)
	for j := len(body.Messages) - 1; j >= 0; j-- {
		msg := body.Messages[j]
		parts, _ := msg.Content.([]openAIContentPart)
		for i, p := range parts {
			if p.ref == nil {
				continue
			}
			ref := *p.ref
			parts[i] = openAIContentPart{Type: "text", Text: "[" + ref.Kind + " unavailable]"}
			if ref.Size > remaining {
				parts[i].Text = "[media omitted: 32 MiB request limit]"
				continue
			}
			if !c.allowsMedia(ref.Kind, body.Model, FormatOpenAI) {
				continue
			}
			data, err := media.Read(ref)
			if err != nil {
				continue
			}
			remaining -= ref.Size
			encoded := base64.StdEncoding.EncodeToString(data)
			if ref.Kind == "audio" {
				format := strings.TrimPrefix(strings.ToLower(filepath.Ext(ref.Path)), ".")
				parts[i] = openAIContentPart{Type: "input_audio", InputAudio: &chatAudio{Data: encoded, Format: format}}
			} else {
				parts[i] = openAIContentPart{Type: "video_url", VideoURL: &openAIImageURL{URL: "data:" + ref.MIME + ";base64," + encoded}}
			}
		}
	}
}

func videoQuestion(input []responsesInputItem) string {
	for i := len(input) - 1; i >= 0; i-- {
		item := input[i]
		if item.Role != "user" {
			continue
		}
		if len(item.Content) > 0 && strings.HasPrefix(item.Content[0].Text, "[media from tool result") {
			continue
		}
		var text []string
		for _, p := range item.Content {
			if p.Type == "input_text" && p.Text != "" && !strings.HasPrefix(p.Text, "[media from tool result") {
				text = append(text, p.Text)
			}
		}
		if len(text) > 0 {
			return strings.Join(text, "\n")
		}
	}
	return ""
}

func (c *Client) encodeResponsesMedia(ctx context.Context, body *responsesRequest, usage *sdk.Usage) error {
	hasFunctions := len(body.Tools) > 0
	var question string
	remaining := int64(media.MaxBytes)
	for j := len(body.Input) - 1; j >= 0; j-- {
		item := body.Input[j]
		for i, p := range item.Content {
			if p.ref == nil {
				continue
			}
			ref := *p.ref
			item.Content[i] = responsesContentPart{Type: "input_text", Text: "[" + ref.Kind + " unavailable]"}
			if ref.Size > remaining {
				item.Content[i].Text = "[media omitted: 32 MiB request limit]"
				continue
			}
			if !c.allowsMedia(ref.Kind, body.Model, FormatResponses) {
				continue
			}
			if ref.Kind == "audio" {
				data, err := media.Read(ref)
				if err != nil {
					continue
				}
				remaining -= ref.Size
				item.Content[i] = responsesContentPart{Type: "input_audio", AudioURL: "data:" + ref.MIME + ";base64," + base64.StdEncoding.EncodeToString(data)}
				continue
			}
			if hasFunctions && question == "" {
				question = videoQuestion(body.Input)
			}
			part, err := c.videoInputPart(ctx, ref, body.Model, question, hasFunctions, usage)
			if err != nil {
				return err
			}
			if part.Type != "" {
				remaining -= ref.Size
				item.Content[i] = part
			}
			if part.Type == "input_video_reference" && len(body.Tools) == 0 {
				body.Tools = []responsesTool{videoReadTool}
			}
		}
	}
	return nil
}
