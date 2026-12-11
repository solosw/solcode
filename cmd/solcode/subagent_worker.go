package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/solosw/solcode/internal/app"
)

func isSubagentWorkerCommand(args []string) bool {
	return len(args) == 1 && args[0] == "--subagent-worker"
}
func runSubagentWorkerCommand(input io.Reader, output, errorOutput io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := app.RunSubagentWorker(ctx, input, output); err != nil {
		fmt.Fprintln(errorOutput, "subagent worker:", err)
		return 1
	}
	return 0
}
