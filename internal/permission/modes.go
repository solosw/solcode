package permission

import "strings"

type Mode string

const (
	ModeDefault Mode = "default"
	ModeBot     Mode = "bot"
	// ModeConfirm is the conservative policy for unattended event runs.
	// It is not a selectable session mode.
	ModeConfirm     Mode = "confirm"
	ModeAcceptEdits Mode = "accept_edits"
	ModeBypass      Mode = "bypass"
	ModePlan        Mode = "plan"
	ModeGoal        Mode = "goal"
	ModeUltra       Mode = "ultra" // Bypass permissions plus Task/workflow execution
	// ModeUltrl is retained as a source-compatible alias for the old spelling.
	ModeUltrl Mode = ModeUltra
)

func NormalizeMode(mode Mode) Mode {
	switch strings.TrimSpace(strings.ToLower(string(mode))) {
	case "", string(ModeDefault), "auto", string(ModeBot):
		return ModeBot
	case string(ModeAcceptEdits), "acceptedits":
		return ModeAcceptEdits
	case string(ModeBypass), "yolo":
		return ModeBypass
	case string(ModePlan):
		return ModePlan
	case string(ModeGoal):
		return ModeGoal
	case string(ModeUltra), "ultrl":
		return ModeUltra
	default:
		return mode
	}
}

// ModeInfo is shared by the TUI and protocol adapters so supported modes and
// their public names cannot drift between frontends.
type ModeInfo struct {
	ID          Mode
	Name        string
	Description string
}

func AvailableModes() []ModeInfo {
	return []ModeInfo{
		{ModeBot, "Bot", "Delegate work to sub-agents without approval prompts. The main agent coordinates, asks questions and manages progress, context and memory."},
		{ModeAcceptEdits, "Accept edits", "Auto-approve file edits; ask for other destructive tools"},
		{ModeBypass, "Bypass", "Skip permission prompts; sub-agents disabled by default (optional explorer, worker, reviewer)"},
		{ModePlan, "Plan", "Read-only tools, Bash, and planning tools; no AskUser, Task, or sub-agents"},
		{ModeGoal, "Goal", "Work from goal.md until complete"},
		{ModeUltra, "Ultra", "Bypass permissions and enable Task, sub-agents, and task workflows"},
	}
}

func IsSupportedMode(mode Mode) bool {
	if strings.TrimSpace(string(mode)) == "" {
		return false
	}
	mode = NormalizeMode(mode)
	for _, info := range AvailableModes() {
		if info.ID == mode {
			return true
		}
	}
	return false
}

// Goal is selected through its explicit workflow entry rather than the quick
// permission-mode cycle; all other public permission modes can be cycled.
func CycleModeNames() []string {
	var names []string
	for _, info := range AvailableModes() {
		if info.ID != ModeGoal {
			names = append(names, string(info.ID))
		}
	}
	return names
}
