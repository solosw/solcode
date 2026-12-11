package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestSubagentWorkerCommandDispatchAndPrivateStdout(t *testing.T) {
	if !isSubagentWorkerCommand([]string{"--subagent-worker"}) || isSubagentWorkerCommand([]string{"--native-worker"}) || isSubagentWorkerCommand([]string{"--subagent-worker", "extra"}) {
		t.Fatal("worker dispatch accepted unrelated commands")
	}
	t.Setenv("SOLCODE_PPROF_ADDR", "invalid-unused-address")
	var output, diagnostics bytes.Buffer
	code := runSubagentWorkerCommand(strings.NewReader("invalid protocol"), &output, &diagnostics)
	if code != 1 || output.Len() != 0 || !strings.Contains(diagnostics.String(), "worker") {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, output.String(), diagnostics.String())
	}
}
