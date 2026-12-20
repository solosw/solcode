// Package tool defines the Tool interface and supporting types for the solcode.
// The design references ClaudeCode Go's engine.Tool interface with safety annotations,
// and OpenCode's simpler BaseTool pattern.
package tool

import (
	"context"
	"encoding/json"
	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/contextcompression"
	"time"
)

// UseContext carries contextual information for a tool invocation.
// TextFileSystem provides client-owned text file access for a tool invocation.
// ACP sessions use it when the connected client advertises fs capabilities.
type TextFileSystem interface {
	CanReadTextFile() bool
	CanWriteTextFile() bool
	ReadTextFile(ctx context.Context, path string) (string, error)
	WriteTextFile(ctx context.Context, path, content string) error
}

// TerminalRunner executes a shell command in a client-owned terminal. The
// context carries the command deadline; implementations must clean up on exit.
type TerminalRunner interface {
	Run(ctx context.Context, uctx *UseContext, command string, args []string) (*ContentBlock, error)
}

type UseContext struct {
	ContextControl func(context.Context, string, contextcompression.Request) (any, error)
	// Delegation inherits this runtime ceiling, never the parent snapshot.
	AllowedTools   []string
	PermissionMode string
	// ParentContext is a read-only fork source; never carries execution permissions.
	ParentContext agent.Snapshot
	BatchDispatch func(ctx context.Context, name string, input json.RawMessage) (*ContentBlock, error)
	// PTCBash can hand an in-flight command to the owning run at the script deadline.
	PTCBash     func(context.Context, json.RawMessage) (result *ContentBlock, background bool)
	BatchLookup func(name string) Tool
	BatchTools  func() []Tool

	SessionID string
	RunID     string
	MessageID string
	WorkDir   string
	// Host-owned project/group identity, separate from the execution directory.
	ProjectDir    string
	SwarmID       string
	BotSwarmID    string // Host-issued group for opt-in Task calls in one Bot turn.
	WorkspaceMode agent.WorkspaceMode
	// SkillRoots are absolute skill package directories (Agent Skills roots).
	// Relative paths like scripts/… or references/… resolve against these
	// when they are not found under WorkDir (or prefer them when skill-shaped).
	SkillRoots []string
	AgentID    string
	// AgentRole is the agent.AgentRole string for this invoke ("main", "task",
	// "sub"). Empty means main. AskUser uses it to skip the interactive user
	// dialog for nested agents and let Jev choose instead.
	AgentRole     string
	TodoPath      string
	SubagentModel string
	// ModelContextLimit resolves the configured capacity after role model selection.
	ModelContextLimit func(model string) int64
	FastModel         string
	Status            func(string)
	TaskRetryDelay    time.Duration
	TextFileSystem    TextFileSystem
	TerminalRunner    TerminalRunner
	RecordFileChange  func(ctx context.Context, change FileChange)
	// CaptureCheckpoint records turn-start file content for code-only rewind.
	// content == nil means the file did not exist.
	CaptureCheckpoint func(path string, content *string)
	// PrepareCheckpoint propagates disk-baseline capture failures before mutation.
	PrepareCheckpoint     func(path string, content *string) error
	CheckCheckpoint       func() error
	FingerprintExcludeDir string
	// CaptureBaselineCheckpoint promotes a disk-backed turn-start snapshot.
	CaptureBaselineCheckpoint func(path string, existed bool) error
	// UncaptureCheckpoint removes a path from the active turn checkpoint when
	// a later net-diff against the turn-start baseline shows no remaining change.
	UncaptureCheckpoint func(path string)
	// ListCheckpointPaths returns workdir-relative slash paths already captured
	// for the active turn.
	ListCheckpointPaths func() []string
	// FingerprintBaseline is the turn-start workdir fingerprint used for Bash
	// checkpoint diffs. When non-nil, opaque mutators diff against this map
	// instead of a per-invoke before snapshot, so mid-turn create-then-delete
	// temps are not recorded. Nil falls back to a per-invoke before snapshot.
	FingerprintBaseline map[string]FileFingerprint
	AskUser             func(ctx context.Context, params AskUserParams) (map[string]string, error)
	// AskUserAutoSelect answers AskUser without a human. Used for nested agents
	// and for timeouts while waiting on the interactive dialog. Nil falls back
	// to the first option of each question.
	AskUserAutoSelect func(ctx context.Context, params AskUserParams) (map[string]string, error)
	// OnAgentProgress reports nested sub-agent lifecycle / tool activity to the UI.
	OnAgentProgress func(AgentProgressEvent)
	// OnTodosUpdated is invoked after TodoWrite successfully persists a list.
	// todos is the model-authored list (including completed items) even when the
	// on-disk file was cleared because every item was completed.
	OnTodosUpdated func(ctx context.Context, todos []TodoItem)
}

// AgentProgressEvent describes a Task/Subagent progress update for interactive UIs.
type AgentProgressEvent struct {
	Kind  string // started | needs_input | completed | failed | cancelled | retry | tool_start | tool_done | text_delta | thinking_delta
	RunID string
	// Pending marks a start request not yet accepted by the coordinator.
	Pending         bool
	ToolUseID       string
	AgentID         string
	ParentAgentID   string
	ParentToolUseID string
	TaskID          string
	Description     string
	ToolName        string
	ToolInput       string
	Output          string
	IsError         bool
}

// FileChange describes a successful file mutation for optional project-level
// knowledge recording. It deliberately excludes full diffs from persistence.
type FileChange struct {
	ToolName    string
	Path        string
	Description string
	Before      string
	After       string
}

// ContentBlock represents a content block in Anthropic's message format.
type ContentBlock struct {
	AgentID   string `json:"agent_id,omitempty"`
	RunID     string `json:"run_id,omitempty"`
	Type      string `json:"type"` // text | image | tool_use | tool_result
	Text      string `json:"text,omitempty"`
	IsError   bool   `json:"is_error,omitempty"`
	MimeType  string `json:"mime_type,omitempty"`   // for image blocks
	Data      string `json:"data,omitempty"`        // base64-encoded image data
	ToolUseID string `json:"tool_use_id,omitempty"` // for tool_result blocks
	// Images are delivered as multimodal blocks, separate from script text.
	Images []ContentBlock `json:"images,omitempty"`
}

// ToolInfo describes a tool's metadata for the LLM API.
type ToolInfo struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"input_schema"`
}

// Result builds a single text content block for a successful invocation.
func Result(text string) *ContentBlock {
	return &ContentBlock{Type: "text", Text: text}
}

// ErrorResult builds a single text content block for a failed invocation.
func ErrorResult(msg string) *ContentBlock {
	return &ContentBlock{Type: "text", Text: msg, IsError: true}
}

// ImageResult builds a multimodal image content block (base64) with an optional
// text caption. The engine converts this into a tool_result with text + image.
func ImageResult(mimeType, data, caption string) *ContentBlock {
	return &ContentBlock{
		Type:     "image",
		MimeType: mimeType,
		Data:     data,
		Text:     caption,
	}
}

// Tool defines the interface that every tool must implement.
// It combines OpenCode's simplicity (Info + Run) with ClaudeCode Go's
// safety annotations.
type Tool interface {
	// Metadata
	Name() string
	Description() string
	InputSchema() map[string]any

	// Execution
	Invoke(ctx context.Context, uctx *UseContext, input json.RawMessage) (*ContentBlock, error)

	// Safety annotations — sensible defaults provided by BaseTool.
	IsDestructive(input json.RawMessage) bool
	IsReadOnly(input json.RawMessage) bool
	IsConcurrencySafe(input json.RawMessage) bool

	// Optional
	Aliases() []string
	ValidateInput(ctx context.Context, input json.RawMessage) error
}
