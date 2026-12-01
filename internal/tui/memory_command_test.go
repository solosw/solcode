package tui

import (
	"strings"
	"testing"
)

func TestMemoryCommandDispatchesUserText(t *testing.T) {
	m := New(nil)
	got := ""
	m.SetSlashCommandHandler(func(command, args string) string { got = command + " " + args; return "saved" })
	// The dispatcher consumes input from the local input box.
	handled, _ := m.handleSlashCommand("/memory save-procedure 检查测试")
	if !handled || got != "memory save-procedure 检查测试" {
		t.Fatalf("handled=%v command=%q", handled, got)
	}
	if !isBuiltinSlashCommand("memory") || !strings.Contains(slashHelpText(), "/memory") {
		t.Fatal("memory command missing")
	}
	m.input.SetValue("/mem")
	m.updateAutocomplete()
	if m.autocomplete == nil || !strings.Contains(strings.Join(m.autocomplete.Items, ","), "memory") {
		t.Fatal("memory autocomplete missing")
	}
}
