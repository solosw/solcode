package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	cpanthropic "github.com/solosw/solcode/internal/anthropic"
	"github.com/solosw/solcode/internal/contextcompression"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/session"
	"github.com/solosw/solcode/internal/tool"
)

func TestMandatoryCompressContinuesOriginalTask(t *testing.T) {
	for _, failure := range []string{"", "api", "checkpoint", "nonreducing", "ignored", "other tool", "stale once", "nil message", "truncated"} {
		t.Run(failure, func(t *testing.T) {
			reg := tool.NewRegistry()
			reg.Register(tool.ContextTools(nil)...)
			evidence := strings.Repeat("ARCHIVED_EXACT_EVIDENCE ", 5000) + "END_EXACT_EVIDENCE"
			history := []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock("stable prefix")), sdk.NewAssistantMessage(sdk.NewTextBlock(evidence)), sdk.NewUserMessage(sdk.NewTextBlock("previous task")), sdk.NewAssistantMessage(sdk.NewTextBlock("previous task done"))}
			committed, resumed, forced := false, false, 0
			client := &persistentClient{respond: func(index int, req cpanthropic.MessageRequest) (*sdk.Message, error) {
				if req.ForceTool == "" {
					resumed = true
					if !committed || !req.Stream || !req.Thinking || req.Effort != "high" {
						t.Fatal("task resumed before commit or lost original model settings")
					}
					if !strings.Contains(session.Transcript(req.Messages), "CURRENT_REQUEST") || strings.Contains(session.Transcript(req.Messages), evidence) {
						t.Fatal("continuation lost task or kept folded history")
					}
					return &sdk.Message{Role: "assistant", StopReason: sdk.StopReasonEndTurn, Content: []sdk.ContentBlockUnion{{Type: "text", Text: "Original task completed"}}}, nil
				}
				forced++
				if req.ForceTool != "compress" || !req.Stream || req.Thinking || req.Effort != "" {
					t.Fatal("compression must force compress and preserve streaming without thinking")
				}
				if failure == "nil message" {
					return nil, nil
				}
				if failure == "truncated" {
					return &sdk.Message{Role: "assistant", StopReason: sdk.StopReasonMaxTokens}, nil
				}
				if failure == "api" {
					return nil, errors.New("endpoint unavailable")
				}
				if failure == "ignored" {
					return backgroundMessage(t), nil
				}
				if failure == "other tool" {
					return backgroundMessage(t, backgroundCall("wrong", "acp_status", map[string]any{})), nil
				}
				summary := "Previous investigation complete; exact evidence is archived. Continue the active task."
				start := "m2"
				if failure == "nonreducing" {
					start, summary = "m3", strings.Repeat("cannot reduce ", 100)
				}
				revision := 0
				if failure == "stale once" && forced == 1 {
					revision = 99
				}
				return backgroundMessage(t, backgroundCall("fold", "compress", map[string]any{"start": start, "end": "m4", "summary": summary, "revision": revision})), nil
			}}
			eng := NewEngine(Config{Client: client, Tools: reg, ModelName: "chat", SystemPrompt: "stable system", MaxTokens: 1024, MaxTurns: 1, MaxContextTokens: 120000, CompactionTriggerPercent: 10, Stream: true, Thinking: true, Effort: "high", Permissions: permission.NewService(permission.ModeBypass)})
			state := contextcompression.New()
			_ = state.Sync(history)
			result := eng.RunWithHistory(t.Context(), RunRequest{AgentConfig: agent.AgentConfig{ID: "main", WorkDir: t.TempDir(), Prompt: "CURRENT_REQUEST", MaxTurns: 1}, Messages: history, Compression: state, Checkpoint: func(cp agent.Checkpoint) error {
				if cp.Stage == "context_compress" {
					if failure == "checkpoint" {
						return errors.New("disk unavailable")
					}
					if cp.Compression.Revision != 1 {
						t.Fatal("missing archive checkpoint")
					}
					committed = true
				}
				return nil
			}})
			if state.Revision != 0 {
				t.Fatal("caller state changed")
			}
			if failure != "" && failure != "stale once" {
				if result.AgentResult.Error == "" || !result.AgentResult.NoRetry || committed || resumed {
					t.Fatalf("failure not preserved: %+v", result.AgentResult)
				}
				if !strings.Contains(session.Transcript(result.Messages), evidence) || result.Compression.Revision != 0 {
					t.Fatalf("failure lost history: revision=%d evidence=%v error=%s", result.Compression.Revision, strings.Contains(session.Transcript(result.Messages), evidence), result.AgentResult.Error)
				}
				want := 1
				if failure == "checkpoint" || failure == "nonreducing" {
					want = 3
				}
				if forced != want {
					t.Fatalf("forced calls=%d want %d", forced, want)
				}
				return
			}
			if result.AgentResult.Error != "" || result.AgentResult.Output != "Original task completed" || !resumed || !committed {
				t.Fatalf("no task continuation: %+v forced=%d", result.AgentResult, forced)
			}
			if failure == "stale once" && forced != 2 {
				t.Fatal("invalid compress was not retried")
			}
			found, err := result.Compression.Search("ARCHIVED_EXACT_EVIDENCE", 0, 10)
			if err != nil || found["total"].(int) == 0 {
				t.Fatal("original evidence lost", err)
			}
			first, last := client.requests[0], client.requests[len(client.requests)-1]
			a, _ := json.Marshal(first.Tools)
			b, _ := json.Marshal(last.Tools)
			if string(a) != string(b) || first.System != last.System {
				t.Fatal("stable tool/system prefix changed")
			}
		})
	}
}

func TestCompressionNetProgressAndOlderFold(t *testing.T) {
	for _, tc := range []struct {
		name           string
		voluntary      bool
		summaryRepeats int
	}{
		{"mandatory overhead", false, 1300},
		{"mandatory small positive savings", false, 500},
		{"voluntary", true, 1300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			voluntary := tc.voluntary
			reg := tool.NewRegistry()
			reg.Register(tool.ContextTools(nil)...)
			original := strings.Repeat("ARCHIVED_GIANT_EVIDENCE ", 20000)
			history := []sdk.MessageParam{
				sdk.NewUserMessage(sdk.NewTextBlock("Compacted project knowledge: " + strings.Repeat("protected knowledge ", 15000))),
				sdk.NewAssistantMessage(sdk.NewTextBlock(original)),
				sdk.NewUserMessage(sdk.NewTextBlock("old completed requirement")),
				sdk.NewAssistantMessage(sdk.NewTextBlock(strings.Repeat("recent evidence ", 1500))),
			}
			state := contextcompression.New()
			if err := state.Sync(history); err != nil {
				t.Fatal(err)
			}
			if _, err := state.Compress(contextcompression.Request{Start: "m2", End: "m3", Summary: strings.Repeat("older folded evidence ", 10000)}); err != nil {
				t.Fatal(err)
			}
			history, _ = state.Messages()
			var firstTokens int64
			commits := 0
			builder := ContextBuilder{SystemPrompt: "stable system"}
			client := &persistentClient{respond: func(index int, req cpanthropic.MessageRequest) (*sdk.Message, error) {
				if index > 2 {
					t.Fatal("mandatory compression loop")
				}
				if index == 0 {
					firstTokens = builder.EstimateContextTokens(BuildRequest{Messages: req.Messages, Tools: reg.All()})
					if !voluntary {
						o := budgetSnapshot(t, req.Messages)
						if o.RecommendedRange == nil || o.RecommendedRange.Start != "b1" {
							t.Fatalf("recommended %+v", o)
						}
					}
					return backgroundMessage(t, backgroundCall("tiny", "compress", map[string]any{"start": "m4", "end": "m4", "summary": strings.Repeat("recent summary ", tc.summaryRepeats), "revision": 1})), nil
				}
				texts := backgroundResultTexts(req.Messages, "tiny")
				if len(texts) != 1 {
					t.Fatal(texts)
				}
				if voluntary {
					if req.ForceTool != "" || commits != 1 || !strings.Contains(texts[0], "request_saved_tokens") {
						t.Fatal("small voluntary fold rejected", texts)
					}
					return backgroundMessage(t), nil
				}
				if index == 1 {
					if !strings.Contains(texts[0], "insufficient net progress") || !strings.Contains(texts[0], "recommended_range") || commits != 0 {
						t.Fatal("small mandatory fold committed", texts)
					}
					if tc.summaryRepeats == 500 {
						_, savedText, _ := strings.Cut(texts[0], "saved=")
						var saved int
						if _, err := fmt.Sscanf(savedText, "%d;", &saved); err != nil || saved <= 0 {
							t.Fatalf("fixture must save a positive but insufficient amount: %s", texts[0])
						}
					}
					return backgroundMessage(t, backgroundCall("large", "compress", map[string]any{"start": "b1", "end": "m4", "summary": "Completed older investigation; current request remains active.", "revision": 1})), nil
				}
				if req.ForceTool != "" || commits != 1 {
					t.Fatal("mandatory maintenance repeated instead of resuming")
				}
				texts = backgroundResultTexts(req.Messages, "large")
				var receipt struct {
					ActiveBefore int   `json:"active_before_tokens"`
					ActiveAfter  int   `json:"active_after_tokens"`
					Saved        int64 `json:"request_saved_tokens"`
					Before       int64 `json:"request_before_tokens"`
					After        int64 `json:"request_after_tokens"`
				}
				if len(texts) != 1 || json.Unmarshal([]byte(texts[0]), &receipt) != nil {
					t.Fatal(texts)
				}
				actual := builder.EstimateContextTokens(BuildRequest{Messages: req.Messages, Tools: reg.All()})
				if actual < 200000*10/100 {
					t.Fatal("fixture must remain above trigger to exercise anti-loop suppression")
				}
				if receipt.Saved < forcedCompressionMinSavings(receipt.Before) || receipt.Before-receipt.After != receipt.Saved || receipt.ActiveAfter >= receipt.ActiveBefore || actual >= firstTokens {
					t.Fatalf("no meaningful next-request reduction: %+v actual=%d active=%d first=%d receipt=%s", receipt, actual, contextcompression.Tokens(req.Messages), firstTokens, texts[0])
				}
				return backgroundMessage(t), nil
			}}
			budget := int64(200000)
			if voluntary {
				budget = 0
			}
			eng := NewEngine(Config{Client: client, Tools: reg, ModelName: "chat", SystemPrompt: "stable system", MaxContextTokens: budget, CompactionTriggerPercent: 10, Permissions: permission.NewService(permission.ModeBypass), MaxTurns: 3})
			result := eng.RunWithHistory(t.Context(), RunRequest{AgentConfig: agent.AgentConfig{ID: "main", WorkDir: t.TempDir(), Prompt: "CURRENT request"}, Messages: history, Compression: state, Checkpoint: func(cp agent.Checkpoint) error {
				if cp.Stage == "context_compress" {
					commits++
				}
				if cp.Stage == "tool_result" {
					texts := backgroundResultTexts(cp.Messages, "large")
					if len(texts) == 1 {
						var receipt struct {
							After int `json:"active_after_tokens"`
						}
						if err := json.Unmarshal([]byte(texts[0]), &receipt); err != nil {
							t.Fatal(err)
						}
						delta := receipt.After - contextcompression.Tokens(cp.Messages)
						if delta < -8 || delta > 8 {
							t.Fatalf("receipt omitted tool overhead: delta=%d", delta)
						}
					}
				}
				return nil
			}})
			if result.AgentResult.Error != "" {
				t.Fatal(result.AgentResult.Error)
			}
			if commits != 1 || result.Compression.Revision != 2 {
				t.Fatalf("commits=%d revision=%d", commits, result.Compression.Revision)
			}
			raw, _ := json.Marshal(result.Compression)
			var loaded contextcompression.State
			if err := json.Unmarshal(raw, &loaded); err != nil {
				t.Fatal(err)
			}
			found, err := loaded.Search("ARCHIVED_GIANT_EVIDENCE", 0, 10)
			if err != nil || found["total"].(int) == 0 {
				t.Fatal("archive lost", err)
			}
			if !voluntary {
				if err := loaded.Restore("b2", true, 0); err != nil {
					t.Fatal(err)
				}
				restored, _ := loaded.Messages()
				if len(restored) < 2 || contextcompression.Text(restored[1]) != contextcompression.Text(sdk.NewAssistantMessage(sdk.NewTextBlock(original))) {
					t.Fatal("deep archive restore lost evidence")
				}
			}
		})
	}
}

func TestMandatoryCompressionSkipsLowBenefitAndWaitsForGrowth(t *testing.T) {
	builder := ContextBuilder{SystemPrompt: strings.Repeat("fixed policy ", 20000)}
	messages := []sdk.MessageParam{sdk.NewAssistantMessage(sdk.NewTextBlock(strings.Repeat("old evidence ", 200))), sdk.NewUserMessage(sdk.NewTextBlock("current request"))}
	req := BuildRequest{Messages: messages}
	tokens := builder.EstimateContextTokens(req)
	e := NewEngine(Config{MaxContextTokens: tokens * 100 / 90})
	state := contextcompression.New()
	if _, forced, err := e.prepareForcedCompression(state, messages, builder, req, false); err != nil || forced {
		t.Fatalf("fixed-dominated low benefit forced=%v err=%v", forced, err)
	}
	messages[0] = sdk.NewAssistantMessage(sdk.NewTextBlock(strings.Repeat("old evidence ", 6000)))
	req.Messages = messages
	tokens = builder.EstimateContextTokens(req)
	e.config.MaxContextTokens = tokens * 100 / 90
	state.Forced = contextcompression.ForcedState{Budget: int(e.config.MaxContextTokens), BaselineTokens: int(tokens)}
	raw, _ := json.Marshal(state)
	var loaded contextcompression.State
	if err := json.Unmarshal(raw, &loaded); err != nil {
		t.Fatal(err)
	}
	for _, explicit := range []bool{false, true} {
		_, forced, err := e.prepareForcedCompression(&loaded, messages, builder, req, explicit)
		if err != nil || forced != explicit {
			t.Fatalf("post-compression explicit=%v forced=%v err=%v", explicit, forced, err)
		}
	}
	messages = append(messages, sdk.NewUserMessage(sdk.NewTextBlock(strings.Repeat("new work ", 2000))))
	req.Messages = messages
	if _, forced, err := e.prepareForcedCompression(&loaded, messages, builder, req, false); err != nil || !forced {
		t.Fatalf("growth did not rearm mandatory compression: forced=%v err=%v", forced, err)
	}
}

func TestMandatoryCompressHonorsTriggerAndExplicitRequest(t *testing.T) {
	messages := []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock("old request")), sdk.NewAssistantMessage(sdk.NewTextBlock(strings.Repeat("completed evidence ", 3000))), sdk.NewUserMessage(sdk.NewTextBlock("CURRENT_REQUEST")), sdk.NewAssistantMessage(sdk.NewTextBlock("working"))}
	builder := ContextBuilder{}
	req := BuildRequest{Messages: messages}
	estimate := builder.EstimateContextTokens(req)
	for _, tc := range []struct {
		percent        int
		explicit, want bool
	}{{80, false, true}, {95, false, false}, {95, true, true}} {
		eng := NewEngine(Config{MaxContextTokens: estimate * 100 / 90, CompactionTriggerPercent: tc.percent})
		state := contextcompression.New()
		state.Nudge = contextcompression.NudgeState{Initialized: true, LastLevel: "compressed", BaselineTokens: int(estimate)}
		_, forced, err := eng.prepareForcedCompression(state, messages, builder, req, tc.explicit)
		if err != nil || forced != tc.want {
			t.Fatalf("case=%+v forced=%v error=%v", tc, forced, err)
		}
	}
}
