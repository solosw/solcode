package tui

import (
	"strings"
	"testing"
)

func TestSwarmCommandUsesNormalSubmissionWithoutChangingMode(t *testing.T) {
	for _, input := range []string{"/swarm Fix the bug", "/SWARM\tFix the bug", "/swarm\nFix the bug"} {
		m := New(nil)
		m.SetModeSwitchFn(nil, "plan", func(string) { t.Fatal("swarm changed permissions") })
		m.SetSkillNamesFn(func() []string { return []string{"swarm"} })
		before := len(m.messages)
		if handled, _ := m.handleSlashCommand(input); handled {
			t.Fatal("swarm bypassed normal submission")
		}
		if m.permissionMode != "plan" || len(m.messages) != before {
			t.Fatal("swarm changed mode or duplicated transcript")
		}
		if _, rewritten := m.slashSkillPrompt(input); rewritten {
			t.Fatal("swarm was treated as a skill")
		}
		cmd, ok := parseSlashCommand(input)
		if !ok || cmd.Name != "swarm" || cmd.Args != "Fix the bug" {
			t.Fatalf("command=%+v recognized=%v", cmd, ok)
		}
	}
	if !isBuiltinSlashCommand("swarm") || !strings.Contains(slashHelpText(), "/swarm <task>") {
		t.Fatal("swarm command missing from catalog")
	}
}
