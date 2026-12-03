package agent

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/contextcompression"
)

func TestCloneRecordIsolatesCheckpointAndMetadata(t *testing.T) {
	now := time.Now().UTC()
	original := &Record{
		Config:            AgentConfig{AllowedTools: []string{"View"}, ParentContext: Snapshot{WorkingSet: json.RawMessage(`{}`)}, RecoveryNote: "transient"},
		Status:            AgentStatus{EndedAt: &now},
		Runs:              []RunRecord{{AllowedTools: []string{"View"}, EndedAt: &now}},
		ParentRequests:    []ParentRequest{{Answer: "original", AnsweredAt: &now, CancelledAt: &now}},
		Messages:          []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock("original request"))},
		MessageTimestamps: []time.Time{now}, Context: []int{0}, WorkingSet: json.RawMessage(`{"goal":"original"}`),
		Events: []SessionEvent{{Kind: "original"}}, Compression: contextcompression.New(),
	}
	if err := original.Compression.Sync(original.Messages); err != nil {
		t.Fatal(err)
	}
	copy, err := cloneRecord(original)
	if err != nil {
		t.Fatal(err)
	}
	copy.Config.AllowedTools[0] = "Write"
	copy.Runs[0].AllowedTools[0] = "Write"
	*copy.Status.EndedAt = now.Add(time.Hour)
	*copy.Runs[0].EndedAt = now.Add(time.Hour)
	*copy.ParentRequests[0].AnsweredAt = now.Add(time.Hour)
	*copy.ParentRequests[0].CancelledAt = now.Add(time.Hour)
	copy.ParentRequests[0].Answer = "changed"
	copy.MessageTimestamps[0] = now.Add(time.Hour)
	copy.WorkingSet[2] = 'X'
	copy.Events[0].Kind = "changed"
	updated := []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock("replacement request")), sdk.NewAssistantMessage(sdk.NewTextBlock("response"))}
	if err := copy.apply(Checkpoint{Snapshot: Snapshot{Messages: updated, Compression: copy.Compression}}, Snapshot{}); err != nil {
		t.Fatal(err)
	}
	if original.Config.AllowedTools[0] != "View" || original.Runs[0].AllowedTools[0] != "View" || original.ParentRequests[0].Answer != "original" || original.Events[0].Kind != "original" {
		t.Fatal("clone changed original metadata")
	}
	if !original.Status.EndedAt.Equal(now) || !original.Runs[0].EndedAt.Equal(now) || !original.ParentRequests[0].AnsweredAt.Equal(now) || !original.ParentRequests[0].CancelledAt.Equal(now) || !original.MessageTimestamps[0].Equal(now) {
		t.Fatal("clone changed original timestamps")
	}
	if string(original.WorkingSet) != `{"goal":"original"}` || len(original.Messages) != 1 || len(original.Context) != 1 || original.Context[0] != 0 || messageKey(original.Messages[0]) != messageKey(sdk.NewUserMessage(sdk.NewTextBlock("original request"))) {
		t.Fatal("checkpoint changed original audit or working set")
	}
	if len(original.Compression.Sources) != 1 || len(original.Compression.Active) != 1 {
		t.Fatal("checkpoint changed original archive")
	}
	if len(copy.Config.ParentContext.WorkingSet) != 0 || copy.Config.RecoveryNote != "" {
		t.Fatal("clone retained execution-only configuration")
	}
}

func BenchmarkCloneRecord(b *testing.B) {
	record := &Record{Messages: []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock(strings.Repeat("large immutable evidence\n", 1<<20)))}, Context: []int{0}}
	record.Compression = contextcompression.New()
	if err := record.Compression.Sync(record.Messages); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		result, err := cloneRecord(record)
		if err != nil || len(result.Messages) != 1 {
			b.Fatal(err)
		}
	}
}
