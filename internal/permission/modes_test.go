package permission

import (
	"testing"

	"github.com/solosw/solcode/internal/tool"
)

func TestBotNeverAsksForPermission(t *testing.T) {
	for _, mode := range []Mode{"", "default", "auto", " BOT "} {
		svc := NewService(mode)
		if svc.Mode() != ModeBot || !svc.DelegationEnabled() {
			t.Fatalf("invalid bot mode %q", mode)
		}
		svc.SetAskFunc(func(name, _ string) bool { t.Fatalf("unexpected approval request for %s", name); return false })
		for _, candidate := range []tool.Tool{tool.NewTaskTool(nil), tool.NewAskUserTool(), tool.NewReplyChildTool(nil), tool.NewTodoWriteTool(), tool.NewWriteMemoryTool(nil)} {
			if d := svc.Check(candidate, []byte(`{"action":"spawn"}`)); !d.Allowed {
				t.Fatalf("%s: %s", candidate.Name(), d.Reason)
			}
		}
		for _, candidate := range []tool.Tool{tool.NewBatchTool(), tool.NewWriteTool(), tool.NewBashTool(), tool.NewViewTool(), tool.NewAskParentTool(nil)} {
			if d := svc.CheckForAgent(candidate, nil, true); !d.Allowed {
				t.Fatalf("child %s: %s", candidate.Name(), d.Reason)
			}
			svc.AllowTool(candidate.Name())
			if svc.Check(candidate, nil).Allowed {
				t.Fatalf("main ran %s", candidate.Name())
			}
		}
		for _, action := range []string{"send", "spawn", "resume", "archive", "cancel"} {
			input := []byte(`{"action":"` + action + `"}`)
			if d := svc.CheckForAgent(tool.NewTaskTool(nil), input, true); d.Allowed != (action == "send") {
				t.Fatalf("child %s: %+v", action, d)
			}
		}
	}
}

func TestNormalizeUltraModeAliases(t *testing.T) {
	for _, input := range []Mode{"ultra", "ultrl", " ULTRA ", " UlTrL ", ModeUltrl} {
		if got := NormalizeMode(input); got != ModeUltra || string(got) != "ultra" {
			t.Errorf("NormalizeMode(%q) = %q, want ultra", input, got)
		}
	}
}

func TestAvailableModesAreCanonicalAndUnique(t *testing.T) {
	seen := make(map[Mode]bool)
	for _, info := range AvailableModes() {
		if seen[info.ID] || NormalizeMode(info.ID) != info.ID || info.Name == "" || info.Description == "" {
			t.Fatalf("invalid mode catalog entry: %+v", info)
		}
		seen[info.ID] = true
	}
	if len(seen) != 6 || !seen[ModeBot] || seen["auto"] || !seen[ModeUltra] || seen[Mode("ultrl")] {
		t.Fatalf("mode catalog = %v, want six canonical modes including ultra", seen)
	}
	for _, input := range []Mode{ModeUltra, "ultrl", " ULTRA ", "default", "yolo", "acceptedits"} {
		if !IsSupportedMode(input) {
			t.Errorf("mode %q should be supported", input)
		}
	}
	for _, input := range []Mode{"", " ", "unknown"} {
		if IsSupportedMode(input) {
			t.Errorf("mode %q should be rejected", input)
		}
	}
	var ultraInCycle bool
	for _, name := range CycleModeNames() {
		if !seen[Mode(name)] || Mode(name) == ModeGoal {
			t.Fatalf("unexpected cycling mode %q", name)
		}
		ultraInCycle = ultraInCycle || Mode(name) == ModeUltra
	}
	if !ultraInCycle {
		t.Fatal("mode cycle is missing ultra")
	}
}

func TestDelegationModeGateEvenWhenAllowlisted(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "disabled", true: "enabled"}[enabled], func(t *testing.T) {
			for _, mode := range []Mode{ModeBot, ModeAcceptEdits, ModeBypass, ModePlan, ModeGoal, ModeUltra, "ultrl"} {
				t.Run(string(mode), func(t *testing.T) {
					svc := NewServiceWithConfig(Config{Mode: mode, BypassSubagents: enabled})
					for _, delegate := range []tool.Tool{tool.NewTaskTool(nil), tool.NewSubagentTool(nil)} {
						svc.AllowTool(delegate.Name())
						decision := svc.Check(delegate, []byte(`{"action":"spawn","agent_type":"explorer"}`))
						if want := mode == ModeBot && delegate.Name() == tool.TaskToolName || NormalizeMode(mode) == ModeUltra || (NormalizeMode(mode) == ModeBypass && enabled); decision.Allowed != want {
							t.Errorf("%s in %s: allowed = %v, want %v (%s)", delegate.Name(), mode, decision.Allowed, want, decision.Reason)
						}
					}
				})
			}
		})
	}
}
