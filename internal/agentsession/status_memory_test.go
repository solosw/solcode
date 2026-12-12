package agentsession_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/agentsession"
	"github.com/solosw/solcode/internal/tool"
)

func taskListFixture(t testing.TB, n int, transcript string) (*agent.Coordinator, *tool.UseContext) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "subagents"), 0700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("agent-%d", i)
		record := agent.Record{Status: agent.AgentStatus{ID: agent.AgentID(id), State: agent.AgentIdle}, Config: agent.AgentConfig{ID: agent.AgentID(id), WorkDir: dir}}
		meta, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		data := fmt.Sprintf(`{"metadata":{"id":%q},"subagent":%s,"messages":%s}`, id, meta, transcript)
		if err = os.WriteFile(filepath.Join(dir, "subagents", id+".json"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	c := agent.NewCoordinator(nil, agentsession.NewFileStore(dir))
	t.Cleanup(c.Close)
	return c, &tool.UseContext{WorkDir: dir}
}

func TestListStatusesSkipsTranscripts(t *testing.T) {
	c, u := taskListFixture(t, 1, `{"not":"a message list"}`)
	got, err := tool.NewTaskTool(c).Invoke(t.Context(), u, json.RawMessage(`{"action":"list"}`))
	if err != nil || got.IsError || !strings.Contains(got.Text, "agent-0") {
		t.Fatalf("%+v %v", got, err)
	}
	if len(c.List()) != 1 {
		t.Fatal("legacy list decoded unrelated transcript")
	}
}

func BenchmarkTaskListLargeHistory(b *testing.B) {
	c, u := taskListFixture(b, 24, `[{"role":"user","content":[{"type":"text","text":"`+strings.Repeat("x", 2<<20)+`"}]}]`)
	task := tool.NewTaskTool(c)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, err := task.Invoke(b.Context(), u, json.RawMessage(`{"action":"list"}`))
		if err != nil || got.IsError || !strings.Contains(got.Text, "agent-23") {
			b.Fatalf("%+v %v", got, err)
		}
	}
}
