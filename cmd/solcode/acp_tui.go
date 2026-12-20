package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"time"

	"github.com/solosw/solcode/internal/config"
)

// runInteractiveACP starts the complete upstream Martty client. Its ACP agent is
// this executable's stdio proxy, so terminal and IDE sessions share the backend.
func runInteractiveACP(cfg config.Config, configPath string, timeout time.Duration, maxTurns int, standalone bool, modelOverride string, overrides providerOverrides) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	client := os.Getenv("SOLCODE_TUI")
	if client == "" {
		name := "solcode-tui"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		client = filepath.Join(filepath.Dir(executable), name)
		if _, err := os.Stat(client); os.IsNotExist(err) {
			client = "martty"
		}
	}
	client, err = exec.LookPath(client)
	if err != nil {
		return fmt.Errorf("Martty client is missing; build it with bash scripts/build-tui.sh, put solcode-tui beside solcode, or set SOLCODE_TUI to its path: %w", err)
	}
	args := []string{"--workspace", cfg.WorkDir, "--agent", executable}
	agentArgs := []string{"--acp", "--workdir", cfg.WorkDir}
	if configPath != "" {
		absolute, err := filepath.Abs(configPath)
		if err != nil {
			return err
		}
		agentArgs = append(agentArgs, "--config", absolute)
	}
	if timeout > 0 {
		agentArgs = append(agentArgs, "--timeout", timeout.String())
	}
	if maxTurns > 0 {
		agentArgs = append(agentArgs, "--max-turns", strconv.Itoa(maxTurns))
	}
	if standalone {
		agentArgs = append(agentArgs, "--standalone")
	}
	for _, arg := range agentArgs {
		args = append(args, "--agent-arg", arg)
	}
	for _, arg := range overrides.args() {
		args = append(args, "--agent-arg", arg)
	}
	if modelOverride != "" {
		args = append(args, "--model", modelOverride)
	}
	command := exec.Command(client, args...)
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	return command.Run()
}
