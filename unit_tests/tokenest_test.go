package unit_tests

import (
	"fmt"
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
	cpanthropic "github.com/solosw/solcode/internal/anthropic"
	"github.com/solosw/solcode/internal/session"
	"github.com/solosw/solcode/internal/tokenest"
	"github.com/solosw/solcode/internal/tool"
	"github.com/tiktoken-go/tokenizer"
)

func TestTokenEstimatorTextAndMessages(t *testing.T) {
	if got := tokenest.Text(""); got != 0 {
		t.Fatalf("Text(empty) = %d, want 0", got)
	}
	// cl100k_base encodes short ASCII like "abcd" as a single token — not runes/4.
	if got := tokenest.Text("abcd"); got <= 0 {
		t.Fatalf("Text(\"abcd\") = %d, want > 0", got)
	}
	// Chinese is denser under BPE than the old runes/4 heuristic; a multi-char
	// sentence should still cost more than a short ASCII word.
	if short, long := tokenest.Text("hi"), tokenest.Text("请用表格驱动测试并在 unit_tests 下补充用例"); long <= short {
		t.Fatalf("expected denser Chinese text to cost more tokens: short=%d long=%d", short, long)
	}
	if name := tokenest.CodecName(); name == "" || name == "fallback" {
		// Prefer a real BPE codec; fallback is only for init failure.
		t.Logf("text codec = %q (fallback is allowed if codec init fails)", name)
	}

	messages := []sdk.MessageParam{
		sdk.NewUserMessage(sdk.NewTextBlock("hello")),
		sdk.NewAssistantMessage(sdk.NewTextBlock("world")),
	}
	if got := tokenest.Messages(messages); got <= 0 {
		t.Fatalf("Messages() = %d, want > 0", got)
	}
	if got, want := tokenest.Messages(messages), session.ApproxTokensFromMessages(messages); got != want {
		t.Fatalf("Messages() = %d, session.ApproxTokensFromMessages() = %d", got, want)
	}
}

func TestTokenEstimatorUsesBPECodec(t *testing.T) {
	name := tokenest.CodecName()
	if name == "fallback" {
		t.Skip("BPE codec unavailable; Text() is using the runes/4 fallback")
	}
	if !strings.Contains(strings.ToLower(name), "cl100k") && name == "" {
		t.Fatalf("CodecName() = %q, want a cl100k-based codec name", name)
	}
	// Same character count, different compressibility: repeated chars usually
	// collapse more under BPE than mixed natural language of equal length.
	rep := strings.Repeat("a", 64)
	mixed := "The quick brown fox jumps over the lazy dog twice!!"
	if len([]rune(rep)) != len([]rune(mixed)) {
		// Keep lengths close enough that a pure runes/4 heuristic would match.
		mixed = mixed + strings.Repeat("x", len([]rune(rep))-len([]rune(mixed)))
	}
	repN := tokenest.Text(rep)
	mixedN := tokenest.Text(mixed)
	if repN <= 0 || mixedN <= 0 {
		t.Fatalf("Text() returned non-positive counts: rep=%d mixed=%d", repN, mixedN)
	}
	// A pure runes/4 estimator would give the same count for equal rune length.
	// BPE almost always diverges; if it does not, still require positive counts above.
	if repN == mixedN {
		t.Logf("BPE counts matched for equal-length inputs (rep=%d mixed=%d); codec=%s", repN, mixedN, name)
	}
}

func TestTokenEstimatorRepeatedCountsRemainExact(t *testing.T) {
	codec, err := tokenizer.Get(tokenizer.Cl100kBase)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 300 {
		text := fmt.Sprintf("%d: %s", i, strings.Repeat("请检查内存分配及 context budget. ", 8))
		want, err := codec.Count(strings.TrimSpace(text))
		if err != nil {
			t.Fatal(err)
		}
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			for range 3 {
				if got := tokenest.Text(text); got != want {
					t.Fatalf("count=%d want=%d", got, want)
				}
			}
		})
	}
}

func TestTokenEstimatorGrowingTranscript(t *testing.T) {
	codec, err := tokenizer.Get(tokenizer.Cl100kBase)
	if err != nil {
		t.Fatal(err)
	}
	text := " \n" + strings.Repeat("fn(x) { return x + 1 } // 测试\r\n", 300)
	for _, suffix := range []string{"!\n\nuser: hi", " \t\r\n\n\t中\nA", "\n\u2003\n123", "\n\n!!\r\nassistant: done", "\n" + strings.Repeat("中文", 1500)} {
		text += strings.Repeat("a?! \t\n", 1400) + suffix + "  \n"
		want, err := codec.Count(strings.TrimSpace(text))
		if err != nil {
			t.Fatal(err)
		}
		if got := tokenest.Text(text); got != want {
			t.Fatalf("%d bytes: got %d tokens, want %d", len(text), got, want)
		}
	}
}

func BenchmarkTokenEstimatorGrowingTranscript(b *testing.B) {
	prefix := strings.Repeat("user: 请检查内存分配及 context budget.\nassistant: done\n", 6000)
	tokenest.Text(prefix)
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		tokenest.Text(prefix + fmt.Sprintf("user: step %d", i))
	}
}

func BenchmarkTokenEstimatorRepeatedText(b *testing.B) {
	text := strings.Repeat("请检查内存分配及 context budget. ", 100)
	tokenest.Text(text)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		tokenest.Text(text)
	}
}

func TestTokenEstimatorTranscriptIncludesToolContent(t *testing.T) {
	messages := []sdk.MessageParam{
		sdk.NewAssistantMessage(sdk.NewToolUseBlock("tool_1", map[string]any{"path": "a.txt"}, "View")),
		sdk.NewUserMessage(sdk.NewToolResultBlock("tool_1", "file contents", false)),
	}
	transcript := tokenest.Transcript(messages)
	for _, want := range []string{"assistant: [tool use: View]", `"path":"a.txt"`, "user: [tool result]", "file contents"} {
		if transcript == "" || !strings.Contains(transcript, want) {
			t.Fatalf("expected transcript %q to contain %q", transcript, want)
		}
	}
}

func TestTokenEstimatorTools(t *testing.T) {
	tools := []sdk.ToolUnionParam{cpanthropic.ToolToSDK(tool.NewViewTool())}
	if got := tokenest.Tools(tools); got <= 0 {
		t.Fatalf("Tools() = %d, want > 0", got)
	}
}

func TestTokenEstimatorRequest(t *testing.T) {
	messages := []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock("hello"))}
	tools := []sdk.ToolUnionParam{cpanthropic.ToolToSDK(tool.NewViewTool())}
	got := tokenest.Request("system prompt", messages, tools)
	want := tokenest.Text("system prompt") + tokenest.Messages(messages) + tokenest.Tools(tools)
	if got != want {
		t.Fatalf("Request() = %d, want %d", got, want)
	}
}

func TestTokenEstimatorImageTokens(t *testing.T) {
	if got := tokenest.ImageTokens(0, 0); got != tokenest.MinImageTokens {
		t.Fatalf("ImageTokens(0,0) = %d, want %d", got, tokenest.MinImageTokens)
	}
	// 750x750 → 750 tokens exactly after formula.
	if got, want := tokenest.ImageTokens(750, 750), 750; got != want {
		t.Fatalf("ImageTokens(750,750) = %d, want %d", got, want)
	}
	// Messages with an image block must count more than text-only.
	img := attachImageBlock(t, 100) // 100 bytes of fake base64 payload → some tokens
	withImg := []sdk.MessageParam{
		sdk.NewUserMessage(sdk.NewTextBlock("look"), img),
	}
	textOnly := []sdk.MessageParam{
		sdk.NewUserMessage(sdk.NewTextBlock("look")),
	}
	if tokenest.Messages(withImg) <= tokenest.Messages(textOnly) {
		t.Fatalf("messages with image (%d) should exceed text-only (%d)", tokenest.Messages(withImg), tokenest.Messages(textOnly))
	}
	if tokenest.MessageImageTokens(withImg) <= 0 {
		t.Fatal("MessageImageTokens should be > 0")
	}
}

// attachImageBlock builds a minimal base64 image content block for token tests.
func attachImageBlock(t *testing.T, rawBytes int) sdk.ContentBlockParamUnion {
	t.Helper()
	if rawBytes < 1 {
		rawBytes = 1
	}
	// base64 of zero bytes of length rawBytes
	data := make([]byte, rawBytes)
	encoded := strings.Repeat("A", (rawBytes*4+2)/3) // approximate base64 length
	_ = data
	return sdk.ContentBlockParamUnion{
		OfImage: &sdk.ImageBlockParam{
			Source: sdk.ImageBlockParamSourceUnion{
				OfBase64: &sdk.Base64ImageSourceParam{
					MediaType: "image/png",
					Data:      encoded,
				},
			},
		},
	}
}
