package engine

import (
	"testing"

	"github.com/solosw/solcode/internal/tool"
)

func TestSearchContextIsSharedMemoryRead(t *testing.T) {
	all := []tool.Tool{tool.NewSearchContextTool(nil), tool.NewReadMemoryTool(nil)}
	enabled := map[string]bool{tool.ReadMemoryToolName: true}
	for _, allowed := range [][]string{nil, {tool.ReadMemoryToolName}} {
		selected := namesOf(SelectToolsForTurn(all, allowed, "ReadMemory search memory", enabled))
		if !selected[tool.SearchContextToolName] || selected[tool.ReadMemoryToolName] {
			t.Fatalf("model tool selection = %+v", selected)
		}
	}
}
