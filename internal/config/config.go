package config

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/solosw/solcode/internal/anthropic"
	"github.com/solosw/solcode/internal/contextcompression"
	"github.com/solosw/solcode/internal/hook"
	"github.com/solosw/solcode/internal/httpproxy"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/sandbox"
)

const (
	configDirName     = ".solcode"
	settingsFileName  = "settings.json"
	settingsLocalName = "settings.local.json"
)

func UserConfigDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, configDirName)
}

func UserStateDir() string {
	return UserConfigDir()
}

func DefaultRuntimeSettingsPath() string {
	return filepath.Join(UserConfigDir(), settingsLocalName)
}

func ProjectConfigDir(workDir string) string {
	workDir = strings.TrimSpace(workDir)
	if workDir == "" {
		return ""
	}
	return filepath.Join(workDir, configDirName)
}

func DefaultSkillDirs(workDir string) []string {
	paths := []string{filepath.Join(UserConfigDir(), "skills")}
	legacyPaths := []string{filepath.Join(UserConfigDir(), "my-skill")}
	if projectDir := ProjectConfigDir(workDir); projectDir != "" {
		paths = append(paths, filepath.Join(projectDir, "skills"))
		legacyPaths = append(legacyPaths, filepath.Join(projectDir, "my-skill"))
	}
	return uniqueNonEmpty(append(paths, legacyPaths...))
}

// DefaultWorkflowDirs returns user/project workflow search paths.
func DefaultWorkflowDirs(workDir string) []string {
	paths := []string{filepath.Join(UserConfigDir(), "workflows")}
	if projectDir := ProjectConfigDir(workDir); projectDir != "" {
		paths = append(paths, filepath.Join(projectDir, "workflows"))
	}
	return uniqueNonEmpty(paths)
}

func projectSubDir(workDir string) string {
	if workDir == "" {
		return ""
	}
	// Convert the full project path into a filesystem-safe directory name so different
	// projects with the same basename do not collide.
	var b strings.Builder
	for _, r := range filepath.ToSlash(workDir) {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	return b.String()
}

// ProjectStateDir stores project-scoped runtime data outside the source tree.
// A project path such as C:\software\projects\demo becomes
// ~/.solcode/projects/C__software_projects_demo on Windows.
func ProjectStateDir(workDir string) string {
	if sub := projectSubDir(workDir); sub != "" {
		return filepath.Join(UserStateDir(), "projects", sub)
	}
	return UserStateDir()
}

func DefaultSessionDir(workDir string) string {
	if projectSubDir(workDir) != "" {
		return filepath.Join(ProjectStateDir(workDir), "sessions")
	}
	return filepath.Join(UserStateDir(), "sessions")
}

func DefaultMemoryPath(workDir string) string {
	return filepath.Join(ProjectStateDir(workDir), "gomemory", "memory.db")
}

func DefaultTodoPath(workDir string) string {
	if projectSubDir(workDir) != "" {
		return filepath.Join(ProjectStateDir(workDir), "todos.json")
	}
	return filepath.Join(UserStateDir(), "todos.json")
}

// DefaultKnowledgeGraphPath returns the SQLite database used for durable,
// project-scoped file-change knowledge.
func DefaultKnowledgeGraphPath(workDir string) string {
	if projectSubDir(workDir) != "" {
		return filepath.Join(ProjectStateDir(workDir), "knowledge.db")
	}
	return filepath.Join(UserStateDir(), "knowledge.db")
}

type Config struct {
	// Keep top-level defaults separate from active model/provider overrides.
	// Switching back must not inherit the last provider's wire format or a
	// non-reasoning model's disabled thinking. Runtime-only settings.
	defaultAPIFormat          string
	defaultThinking           bool
	manualContextTokens       int64
	lastResolvedContextTokens int64
	// CLI provider overrides (--api-key/--base-url) outrank environment
	// fallback and must survive later Normalize calls. Runtime-only.
	cliAPIKeySet  bool
	cliBaseURLSet bool

	// SupportedEfforts overrides compatibility defaults for a legacy endpoint.
	SupportedEfforts []string `json:"supported_efforts"`
	APIKey           string   `json:"api_key"`
	BaseURL          string   `json:"base_url"`
	// APIFormat selects "anthropic" (default), "openai" (Chat Completions), or
	// "responses" (OpenAI Responses). Internal Anthropic message/tool types
	// remain the compatibility boundary for the engine/session stack.
	APIFormat        string                         `json:"api_format,omitempty"`
	Model            string                         `json:"model"`
	FastModel        string                         `json:"fast_model,omitempty"`
	Subagents        SubagentsConfig                `json:"subagents,omitempty"`
	ContextNudge     contextcompression.NudgeConfig `json:"context_nudge,omitempty"`
	MaxContextTokens int64                          `json:"max_context_tokens,omitempty"`
	MaxTokens        int64                          `json:"max_tokens"`
	SystemPrompt     string                         `json:"system_prompt"`
	WorkDir          string                         `json:"work_dir"`
	MaxTurns         int                            `json:"max_turns"`
	Stream           bool                           `json:"stream"`
	Thinking         bool                           `json:"thinking"`
	ThinkingText     bool                           `json:"thinking_text"`
	Effort           string                         `json:"effort"`
	PermissionMode   permission.Mode                `json:"permission_mode"`
	Permissions      permission.Config              `json:"permissions,omitempty"`
	Hooks            hook.Config                    `json:"hooks,omitempty"`
	TUI              TUIConfig                      `json:"tui,omitempty"`
	Skills           SkillsConfig                   `json:"skills,omitempty"`
	Workflows        WorkflowsConfig                `json:"workflows,omitempty"`
	BackgroundTasks  BackgroundTasksConfig          `json:"background_tasks,omitempty"`
	Batch            BatchConfig                    `json:"batch,omitempty"`
	AgentServer      AgentServerConfig              `json:"agent_server,omitempty"`
	MCP              MCPConfig                      `json:"mcp,omitempty"`
	MCPServers       []MCPServerConfig              `json:"mcp_servers,omitempty"`
	LSP              LSPConfig                      `json:"lsp,omitempty"`
	Session          SessionConfig                  `json:"session,omitempty"`
	Memory           MemoryConfig                   `json:"memory,omitempty"`
	KnowledgeGraph   KnowledgeGraphConfig           `json:"knowledge_graph,omitempty"`
	Sandbox          sandbox.Policy                 `json:"sandbox,omitempty"`
	// Proxy configures outbound HTTP(S) traffic for API, Fetch, MCP HTTP, etc.
	Proxy httpproxy.Config `json:"proxy,omitempty"`
	// Image is an optional OpenAI-compatible Images API (generations + edits),
	// configured independently from the chat provider.
	Image ImageConfig `json:"image,omitempty"`
	// ComputerUse enables the embedded native desktop MCP runtime by default.
	ComputerUse ComputerUseConfig `json:"computer_use,omitempty"`
	// Checkpoint controls turn-start file snapshots used by code rewind.
	Checkpoint CheckpointConfig `json:"checkpoint,omitempty"`
	// CodeGraph runs the embedded semantic index automatically unless disabled.
	CodeGraph CodeGraphConfig `json:"codegraph,omitempty"`
	// Jev configures the TypeSafe System One decision layer. Available catalog
	// models can enable it automatically unless explicitly disabled.
	Jev JevConfig `json:"jev,omitempty"`
	// ORT only parses deprecated settings; all app-local inference uses GGUF.
	ORT ORTConfig `json:"ort,omitempty"`

	legacyModels      []ModelConfig
	embeddingVerified *embeddingVerification
	Provider          string           `json:"provider,omitempty"`
	Providers         []ProviderConfig `json:"providers,omitempty"`
	ToolSearch        ToolSearchConfig `json:"tool_search,omitempty"`

	// Client system instructions are scoped to the ACP lifecycle request,
	// not user configuration. Override replaces only the authored core prompt.
	SystemPromptOverride string `json:"-"`
	SystemPromptAppend   string `json:"-"`
}

// SubagentsConfig selects the default child model. Role TOML model settings override it.
// Empty inherits the main model; "fast" resolves the configured fast model.
type SubagentsConfig struct {
	Model string `json:"model,omitempty"`
}

// BackgroundTasksConfig controls foreground yielding, not the task's execution
// deadline. Bash timeout and the Task executor deadline remain independent.
type BackgroundTasksConfig struct {
	Enabled      bool `json:"enabled"`
	YieldAfterMS int  `json:"yield_after_ms"`
}

const DefaultBackgroundYieldAfterMS = 10_000

// BatchConfig bounds the BatchTool. Zero values fall back to the built-in
// defaults, so an omitted block preserves the shipped behavior.
type BatchConfig struct {
	// PTC enables a programmatic JavaScript BatchTool instead of static operations.
	PTC BatchPTCConfig `json:"ptc,omitempty"`
	// MaxOperations caps how many operations one batch may contain.
	MaxOperations int `json:"max_operations,omitempty"`
	// MaxParallel caps concurrent read-only operations in one wave.
	MaxParallel int `json:"max_parallel,omitempty"`
	// MaxResultRunes truncates each operation's output text.
	MaxResultRunes int `json:"max_result_runes,omitempty"`
	// MaxTotalResultRunes bounds combined output/error text (excluding JSON metadata).
	MaxTotalResultRunes int `json:"max_total_result_runes,omitempty"`
	// MaxReadRetries is the bounded retry count for transient read failures.
	// Negative is treated as unset; 0 disables retry.
	MaxReadRetries int `json:"max_read_retries,omitempty"`
}

// BatchPTCConfig gates the embedded, Node-free BatchTool program runtime.
type BatchPTCConfig struct {
	Enabled bool `json:"enabled,omitempty"`
}

// ComputerUseBackendNative selects the bundled native MCP runtime. The legacy
// robotgo backend is no longer registered.
const ComputerUseBackendNative = "open-computer-use"

// CheckpointConfig controls code-only rewind snapshots.
// Checkpoints are opt-in because turn-start scans can fail on files that become
// unavailable during a prompt.
type CheckpointConfig struct {
	Enabled bool `json:"enabled,omitempty"`
}

// CodeGraphConfig defaults to enabled. RuntimeDir is a development-only override
// for a directory containing the native executable; releases embed it directly.
type CodeGraphConfig struct {
	Enabled    *bool  `json:"enabled,omitempty"`
	RuntimeDir string `json:"runtime_dir,omitempty"`
}

func (c Config) CodeGraphEnabled() bool {
	return c.CodeGraph.Enabled == nil || *c.CodeGraph.Enabled
}

type ComputerUseConfig struct {
	Enabled bool   `json:"enabled"`
	Backend string `json:"backend,omitempty"`
	// Binary optionally overrides the embedded runtime (native executable path).
	Binary string `json:"binary,omitempty"`
}

// ORTConfig is retained to parse old settings. The app no longer uses ORT.
type ORTConfig struct {
	// GPU enables the CUDA execution provider for local ORT sessions.
	GPU bool `json:"gpu,omitempty"`
	// CudaDeviceID selects the CUDA device when GPU is true (default 0).
	CudaDeviceID int `json:"cuda_device_id,omitempty"`
}

// Embedding backend type values for Memory.Embedding.Type.
const (
	EmbeddingBackendAPI   = "api"
	EmbeddingBackendGGUF  = "gguf"
	EmbeddingBackendLocal = "local"
)

// SharedEmbeddingModelDir is the user-level embedding model cache
// (~/.solcode/models), shared with Jev and the memory organizer.
func SharedEmbeddingModelDir() string {
	return ModelsDir()
}

// EmbeddingConfig configures optional vector embeddings for semantic search.
//
// Nested under memory{} as memory.embedding. type=api talks to an
// OpenAI-compatible /v1/embeddings endpoint. type=gguf uses llama.cpp with a
// local EmbeddingGemma GGUF (legacy type=local is remapped to gguf).
type EmbeddingConfig struct {
	automatic  *automaticConfig[EmbeddingConfig]
	enabledSet bool
	// Enabled turns on embeddings; absent settings auto-enable verified API models.
	// Explicit false skips startup verification. Activation still depends on Type:
	// api needs a resolvable APIKey and model; gguf needs a GGUF path/model id.
	Enabled bool `json:"enabled,omitempty"`
	// Type selects the backend: "api" (OpenAI-compatible) or "gguf" (llama.cpp).
	Type string `json:"type,omitempty"`
	// BaseURL is the API origin (default https://api.openai.com/v1). api only.
	BaseURL string `json:"base_url,omitempty"`
	// BaseURLEnv names an env var holding BaseURL.
	BaseURLEnv string `json:"base_url_env,omitempty"`
	// APIKey authenticates the embeddings endpoint. api only.
	APIKey string `json:"api_key,omitempty"`
	// APIKeyEnv names an env var holding APIKey (default OPENAI_API_KEY).
	APIKeyEnv string `json:"api_key_env,omitempty"`
	// Model is the API model id or the local GGUF filename in ModelsDir.
	Model string `json:"model,omitempty"`
	// ModelPath is derived from Model under ModelsDir. Legacy paths migrate
	// to filenames; custom directories are no longer used.
	ModelPath string `json:"model_path,omitempty"`
	// LibDir overrides the llama.cpp shared-library directory for gguf.
	// Empty reuses YZMA_LIB / ~/.solcode/lib/llama (same as organizer).
	LibDir string `json:"lib_dir,omitempty"`
	// ContextSize is the llama.cpp context for one embedding pass (default 2048).
	ContextSize int `json:"context_size,omitempty"`
	// Threads bounds inference threads. Zero lets llama.cpp decide.
	Threads int `json:"threads,omitempty"`
	// GPULayers is derived as -1 (GPU only); legacy values are ignored.
	GPULayers int `json:"gpu_layers,omitempty"`
	// IdleUnloadSec: 0 releases after each Embed (default); negative keeps resident.
	IdleUnloadSec int `json:"idle_unload_sec,omitempty"`
	// TimeoutSec bounds one embedding request (default 30, max 300).
	TimeoutSec int `json:"timeout_sec,omitempty"`
	// Dimensions optionally truncates output then re-normalizes (MRL).
	Dimensions int `json:"dimensions,omitempty"`
}

// JevConfig configures the TypeSafe System One (Jev) decision layer.
//
// Jev does not generate text or call tools; it answers typed questions with
// calibrated probabilities. solcode uses it to route skills/tools, classify
// memories, and gate risky actions. Everything it decides has a deterministic
// fallback. Catalog discovery may enable an available Jev model; an explicit
// enabled=false keeps it off.
type JevConfig struct {
	automatic  *automaticConfig[JevConfig]
	enabledSet bool
	// Enabled turns on Jev decisions. Explicit false disables automatic discovery.
	// Activation still depends on Type:
	// api needs a resolvable APIKey; local needs a GGUF filename in ModelsDir.
	Enabled bool `json:"enabled,omitempty"`
	// Type selects the backend: "api" (hosted TypeSafe, default) or "local"
	// (in-process GGUF). The two are mutually exclusive.
	Type string `json:"type,omitempty"`
	// BaseURL is the API origin (default https://api.typesafe.ai). api only.
	BaseURL string `json:"base_url,omitempty"`
	// BaseURLEnv names an env var holding BaseURL.
	BaseURLEnv string `json:"base_url_env,omitempty"`
	// APIKey authenticates the evaluation endpoint. api only.
	APIKey string `json:"api_key,omitempty"`
	// APIKeyEnv names an env var holding APIKey (default TYPESAFE_API_KEY).
	APIKeyEnv string `json:"api_key_env,omitempty"`
	// Model selects the System One model id. For api this is e.g. jev-latest;
	// for local it is a GGUF filename, for example Kev-4B-Q8_0.gguf.
	Model string `json:"model,omitempty"`
	// Deprecated ONNX fields are parsed for migration but ignored by the app.
	ModelDir string `json:"model_dir,omitempty"`
	DType    string `json:"dtype,omitempty"`
	Engine   string `json:"engine,omitempty"`
	ORTLib   string `json:"ort_lib,omitempty"`
	// TimeoutSec bounds one evaluation (default 20, max 120).
	TimeoutSec int `json:"timeout_sec,omitempty"`
	// RouteMinConfidence is the floor below which routing falls back to the
	// deterministic (lexical) choice (default 0.6).
	RouteMinConfidence float64 `json:"route_min_confidence,omitempty"`
	// Routing enables the skill/tool semantic fallback.
	Routing bool `json:"routing,omitempty"`
	// Guardrail enables the pre-action safety check.
	Guardrail bool `json:"guardrail,omitempty"`
}

// ImageConfig configures the OpenAI-format image generation/edit endpoints.
// Empty settings allow catalog discovery; Enabled=false explicitly hides tools.
type ImageConfig struct {
	automatic *automaticConfig[ImageConfig]
	// Enabled defaults to true when BaseURL and APIKey resolve; set false to disable.
	Enabled *bool `json:"enabled,omitempty"`
	// BaseURL is the API root, e.g. https://api.openai.com or a gateway origin.
	// Requests go to {base_url}/v1/images/generations and .../edits (v1 is
	// appended when missing).
	BaseURL    string `json:"base_url,omitempty"`
	BaseURLEnv string `json:"base_url_env,omitempty"`
	APIKey     string `json:"api_key,omitempty"`
	APIKeyEnv  string `json:"api_key_env,omitempty"`
	// Model is the default generation model (e.g. dall-e-3, gpt-image-1).
	Model string `json:"model,omitempty"`
	// EditModel defaults to Model when empty.
	EditModel string `json:"edit_model,omitempty"`
	// Size default, e.g. "1024x1024". Empty lets the provider choose.
	Size string `json:"size,omitempty"`
	// Quality optional (provider-specific, e.g. "standard", "hd").
	Quality string `json:"quality,omitempty"`
	// TimeoutSec bounds a single image request (default 120, max 600).
	TimeoutSec int `json:"timeout_sec,omitempty"`
	// OutputDir relative to workdir for default save paths (default ".solcode/images").
	OutputDir string `json:"output_dir,omitempty"`
}

// LSPConfig configures language-server backends for the LSP tool.
// When Enabled is nil, LSP is on. When IncludeDefaults is nil, built-in
// language mappings (gopls, pyright, …) are merged if the binary is on PATH.
type LSPConfig struct {
	Enabled         *bool             `json:"enabled,omitempty"`
	IncludeDefaults *bool             `json:"include_defaults,omitempty"`
	Servers         []LSPServerConfig `json:"servers,omitempty"`
}

// LSPServerConfig describes one language server launch command.
type LSPServerConfig struct {
	Language   string   `json:"language"`
	Extensions []string `json:"extensions"`
	Command    []string `json:"command"`
	Disabled   bool     `json:"disabled,omitempty"`
}

// TUIConfig customizes the terminal interface palette. Colors accept any
// lipgloss-compatible terminal color value, such as "#1e1e2e" or "236".
type TUIConfig struct {
	Theme      string `json:"theme,omitempty"`
	Background string `json:"background,omitempty"`
}

type SkillsConfig struct {
	Paths    []string `json:"paths,omitempty"`
	Enabled  []string `json:"enabled,omitempty"`
	Disabled []string `json:"disabled,omitempty"`
}

// WorkflowsConfig discovers user-authored Task graphs for explicit slash invocation.
// Workflows are not exposed to the model as tools.
type WorkflowsConfig struct {
	Paths    []string `json:"paths,omitempty"`
	Enabled  []string `json:"enabled,omitempty"`
	Disabled []string `json:"disabled,omitempty"`
}

type MCPConfig struct {
	Servers []MCPServerConfig `json:"servers,omitempty"`
}

type SessionConfig struct {
	Enabled        bool   `json:"enabled,omitempty"`
	Persist        bool   `json:"persist,omitempty"`
	Dir            string `json:"dir,omitempty"`
	DefaultSession string `json:"default_session,omitempty"`
}

// KnowledgeGraphConfig controls durable project knowledge collected from
// described file mutations.
type KnowledgeGraphConfig struct {
	Enabled          bool   `json:"enabled,omitempty"`
	Dir              string `json:"dir,omitempty"`
	ContextMaxTokens int    `json:"context_max_tokens,omitempty"`
	RetentionDays    int    `json:"retention_days,omitempty"`
	MaxEvents        int    `json:"max_events,omitempty"`
	MaxDatabaseMB    int    `json:"max_database_mb,omitempty"`
}

type MemoryConfig struct {
	Enabled                  bool   `json:"enabled,omitempty"`
	Path                     string `json:"path,omitempty"`
	MaxRecentTurns           int    `json:"max_recent_turns,omitempty"`
	SummaryThresholdTokens   int    `json:"summary_threshold_tokens,omitempty"`
	SummaryTriggerPercent    int    `json:"summary_trigger_percent,omitempty"`
	CompactionTriggerPercent int    `json:"compaction_trigger_percent,omitempty"`
	CompactionTargetPercent  int    `json:"compaction_target_percent,omitempty"`
	RetrievalLimit           int    `json:"retrieval_limit,omitempty"`
	RetrievalContextPercent  int    `json:"retrieval_context_percent,omitempty"`
	RetrievalMinTokens       int    `json:"retrieval_min_tokens,omitempty"`
	RetrievalMaxTokens       int    `json:"retrieval_max_tokens,omitempty"`
	// Organizer is the shared backend for session compression summaries and
	// asynchronous memory summarization and extraction.
	// When enabled, it owns memory writes instead of model-visible write tools.
	Organizer OrganizerConfig `json:"organizer,omitempty"`
	// Embedding configures optional vector embeddings for semantic search.
	// Lives under memory so organizer + embeddings share the local-model story.
	Embedding EmbeddingConfig `json:"embedding,omitempty"`
}

// OrganizerRuntimeYzma loads GGUF in-process through github.com/hybridgroup/yzma.
const OrganizerRuntimeYzma = "yzma"

// OrganizerRuntimeAPI uses an explicitly configured remote text-generation API.
const OrganizerRuntimeAPI = "api"

// DefaultOrganizerRuntime is used when memory.organizer.runtime is empty.
const DefaultOrganizerRuntime = OrganizerRuntimeYzma

// OrganizerConfig selects local GGUF inference or a remote API. When no backend
// is configured, a credentialed provider is selected automatically.
type OrganizerConfig struct {
	automatic  *automaticConfig[OrganizerConfig]
	BaseURL    string `json:"base_url,omitempty"`
	BaseURLEnv string `json:"base_url_env,omitempty"`
	APIKey     string `json:"api_key,omitempty"`
	APIKeyEnv  string `json:"api_key_env,omitempty"`
	APIFormat  string `json:"api_format,omitempty"`
	// Model is an API model id, or a GGUF filename under ~/.solcode/models.
	Model string `json:"model,omitempty"`
	// Enabled defaults to true. Explicit false also disables memory write tools.
	Enabled bool `json:"enabled"`
	// Runtime selects "yzma" (default, local GGUF) or "api".
	Runtime string `json:"runtime,omitempty"`
	// ModelPath is derived from Model. Legacy paths migrate to filenames.
	ModelPath string `json:"model_path,omitempty"`
	// LibDir overrides the llama.cpp shared-library directory.
	// Empty falls back to YZMA_LIB, then ~/.solcode/lib/llama.
	LibDir string `json:"lib_dir,omitempty"`
	// Processor selects the hardware backend for library acquisition:
	// cpu, cuda, metal, or vulkan.
	Processor string `json:"processor,omitempty"`
	// ContextSize is the llama.cpp context window in tokens.
	// 0 uses the runtime default (16384). Values above 16384 are capped.
	// Keep n_batch << n_ctx (yzma caps batch at 512); large windows alone are
	// fine, pairing them with n_batch==n_ctx is what blew RSS previously.
	ContextSize int `json:"context_size,omitempty"`
	// Threads bounds inference threads. Zero lets llama.cpp decide.
	Threads int `json:"threads,omitempty"`
	// GPULayers is the number of layers offloaded to the GPU.
	// Derived as -1 (GPU only); legacy values are ignored.
	GPULayers int `json:"gpu_layers,omitempty"`
	// MaxOutputTokens caps one generated completion.
	MaxOutputTokens int `json:"max_output_tokens,omitempty"`
	// Temperature controls sampling. 0 selects greedy decoding.
	Temperature float64 `json:"temperature,omitempty"`
	// TimeoutSec bounds one organizer request (default 180, max 900).
	TimeoutSec int `json:"timeout_sec,omitempty"`
	// IdleUnloadSec controls how long a loaded GGUF may stay resident.
	// 0 uses the runtime default (release after each Generate, with a short
	// safety-net timer). Negative keeps the model loaded between calls
	// (higher RAM, lower reload latency).
	IdleUnloadSec int `json:"idle_unload_sec,omitempty"`
}

type MCPServerConfig struct {
	Name      string            `json:"name,omitempty"`
	Transport string            `json:"transport,omitempty"`
	Type      string            `json:"type,omitempty"`
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	URL       string            `json:"url,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	Disabled  bool              `json:"disabled,omitempty"`
}

type ProviderConfig struct {
	Name       string `json:"name"`
	APIKey     string `json:"api_key,omitempty"`
	APIKeyEnv  string `json:"api_key_env,omitempty"`
	BaseURL    string `json:"base_url,omitempty"`
	BaseURLEnv string `json:"base_url_env,omitempty"`
	// APIFormat overrides Config.APIFormat for this provider when set.
	APIFormat string        `json:"api_format,omitempty"`
	Models    []ModelConfig `json:"models"`
}

type ResolvedProvider struct {
	Name      string
	APIKey    string
	BaseURL   string
	APIFormat string
}

type ModelConfig struct {
	// discovered models are runtime catalog entries, not local settings.
	discovered          bool
	remoteContextTokens int64
	remoteMetadata      *catalogMetadata
	AudioInput          bool `json:"audio_input,omitempty"`
	VideoInput          bool `json:"video_input,omitempty"`
	// Nil uses compatibility defaults; an empty list disables effort selection.
	SupportedEfforts []string                   `json:"supported_efforts"`
	Name             string                     `json:"name"`
	ID               string                     `json:"id"`
	DisplayName      string                     `json:"display_name,omitempty"`
	Provider         string                     `json:"provider,omitempty"`
	Default          bool                       `json:"default,omitempty"`
	Fast             bool                       `json:"fast,omitempty"`
	MaxContextTokens int64                      `json:"max_context_tokens,omitempty"`
	MaxTokens        *int64                     `json:"max_tokens,omitempty"`
	MaxTurns         *int                       `json:"max_turns,omitempty"`
	Thinking         *bool                      `json:"thinking,omitempty"`
	ThinkingText     *bool                      `json:"thinking_text,omitempty"`
	Effort           string                     `json:"effort,omitempty"`
	APIParams        map[string]json.RawMessage `json:"api_params,omitempty"`
}

func Default() Config {
	wd, _ := os.Getwd()
	return Config{
		APIKey:           os.Getenv("ANTHROPIC_API_KEY"),
		BaseURL:          os.Getenv("ANTHROPIC_BASE_URL"),
		Model:            anthropic.DefaultModel,
		FastModel:        "",
		MaxContextTokens: defaultContextTokens,
		MaxTokens:        64_000,
		WorkDir:          wd,
		MaxTurns:         0,
		BackgroundTasks:  BackgroundTasksConfig{Enabled: true, YieldAfterMS: DefaultBackgroundYieldAfterMS},
		AgentServer:      AgentServerConfig{Enabled: true, Listen: "127.0.0.1:10086"},
		Batch:            BatchConfig{MaxReadRetries: 1, PTC: BatchPTCConfig{Enabled: true}},
		Stream:           true,
		Thinking:         true,
		ThinkingText:     false,
		Effort:           "high",
		PermissionMode:   permission.ModeBot,
		Permissions: permission.Config{
			Mode: permission.ModeBot,
		},
		TUI: TUIConfig{
			Theme:      "dark",
			Background: "dark",
		},
		Session: SessionConfig{
			Enabled:        true,
			Persist:        true,
			DefaultSession: "main",
		},
		KnowledgeGraph: KnowledgeGraphConfig{
			Enabled:          true,
			ContextMaxTokens: 4000,
			RetentionDays:    90,
			MaxEvents:        10000,
			MaxDatabaseMB:    50,
		},
		ComputerUse: ComputerUseConfig{Enabled: true, Backend: ComputerUseBackendNative},
		Memory: MemoryConfig{
			Organizer:                OrganizerConfig{Enabled: true},
			Enabled:                  true,
			MaxRecentTurns:           20,
			SummaryThresholdTokens:   60_000,
			SummaryTriggerPercent:    50,
			CompactionTriggerPercent: 85,
			CompactionTargetPercent:  15,
			RetrievalLimit:           8,
			RetrievalContextPercent:  10,
			RetrievalMinTokens:       10_000,
			RetrievalMaxTokens:       50_000,
		},
		// Eager tool-result compression via PostToolUse builtin hook (headroom legacy).
		Hooks: hook.DefaultConfig(),
	}
}

func Load(path string) (Config, error) {
	return load(path, nil)
}

// LoadForStartup refreshes catalogs, resolves models, optionally classifies
// unknown capabilities with Jev, and verifies automatic embedding candidates.
// Ordinary Load and Normalize remain local.
func LoadForStartup(ctx context.Context, path string) (Config, error) {
	cfg, err := load(path, func(cfg *Config) { cfg.discoverProviderModels(ctx) })
	if err != nil {
		return cfg, err
	}
	cfg.classifyCatalogModels(ctx)
	if err := cfg.Normalize(); err != nil {
		return cfg, err
	}
	cfg.verifyAutomaticEmbedding(ctx)
	return cfg, cfg.Normalize()
}

func load(path string, discover func(*Config)) (Config, error) {
	cfg := Default()
	if path != "" {
		if err := loadFile(&cfg, path); err != nil {
			return cfg, err
		}
		if discover != nil {
			discover(&cfg)
		}
		if err := cfg.Normalize(); err != nil {
			return cfg, err
		}
		return cfg, nil
	}

	if err := initializeDefaultSettingsFile(cfg.WorkDir); err != nil {
		return cfg, err
	}
	for _, candidate := range discoverDefaultPaths() {
		if err := loadOptionalFile(&cfg, candidate); err != nil {
			return cfg, err
		}
	}

	if discover != nil {
		discover(&cfg)
	}
	if err := cfg.Normalize(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func initializeDefaultSettingsFile(workDir string) error {
	for _, candidate := range discoverDefaultPaths() {
		if _, err := os.Stat(candidate); err == nil {
			return nil
		}
	}
	path := filepath.Join(UserConfigDir(), settingsFileName)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create config directory %q: %w", filepath.Dir(path), err)
	}
	payload := defaultSettingsPayload(workDir)
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("encode default settings %q: %w", path, err)
	}
	encoded = append(encoded, '\n')
	if err := writeSettingsFile(path, encoded); err != nil {
		return fmt.Errorf("write default settings %q: %w", path, err)
	}
	return nil
}

func defaultSettingsPayload(workDir string) map[string]any {
	maxTokens := int64(20_000)
	return map[string]any{
		"provider": "anthropic",
		"providers": []ProviderConfig{{
			Name:      "anthropic",
			APIKeyEnv: "ANTHROPIC_API_KEY",
			Models: []ModelConfig{{
				Name:      "default",
				ID:        anthropic.DefaultModel,
				MaxTokens: &maxTokens,
			}},
		}},
		"work_dir": workDir,
		"tui": TUIConfig{
			Theme:      "dark",
			Background: "dark",
		},
	}
}

func (cfg *Config) Normalize() error {
	if err := cfg.AgentServer.Normalize(); err != nil {
		return err
	}
	if err := validateEfforts(cfg.SupportedEfforts); err != nil {
		return err
	}
	if cfg.defaultAPIFormat == "" {
		cfg.defaultAPIFormat = anthropic.NormalizeFormat(cfg.APIFormat)
		cfg.defaultThinking = cfg.Thinking
	}
	cfg.APIFormat = cfg.defaultAPIFormat
	if len(cfg.Providers) == 0 {
		cfg.manualContextTokens = cfg.LegacyContextLimitOverride()
	}
	if cfg.BackgroundTasks.YieldAfterMS <= 0 {
		cfg.BackgroundTasks.YieldAfterMS = DefaultBackgroundYieldAfterMS
	}
	if cfg.BackgroundTasks.YieldAfterMS > 86_400_000 {
		cfg.BackgroundTasks.YieldAfterMS = 86_400_000
	}
	cfg.Proxy.URL = strings.TrimSpace(cfg.Proxy.URL)
	if cfg.Proxy.URL == "" {
		cfg.Proxy.Enabled = false
	}
	// Apply process-wide so all outbound HTTP clients pick up settings.json / runtime overrides.
	httpproxy.Apply(cfg.Proxy)
	cfg.PermissionMode = permission.NormalizeMode(cfg.PermissionMode)
	if strings.TrimSpace(string(cfg.Permissions.Mode)) == "" {
		cfg.Permissions.Mode = cfg.PermissionMode
	}
	cfg.Permissions.Mode = permission.NormalizeMode(cfg.Permissions.Mode)
	cfg.PermissionMode = cfg.Permissions.Mode
	cfg.Permissions.Allow = cleanStringSlice(cfg.Permissions.Allow)
	cfg.Permissions.AllowBash = cleanStringSlice(cfg.Permissions.AllowBash)

	cfg.Skills.Paths = defaultSkillPaths(cfg.WorkDir, cleanAndExpandPaths(cfg.Skills.Paths))
	cfg.Skills.Enabled = cleanStringSlice(cfg.Skills.Enabled)
	cfg.Skills.Disabled = cleanStringSlice(cfg.Skills.Disabled)

	cfg.Workflows.Paths = defaultWorkflowPaths(cfg.WorkDir, cleanAndExpandPaths(cfg.Workflows.Paths))
	cfg.Workflows.Enabled = cleanStringSlice(cfg.Workflows.Enabled)
	cfg.Workflows.Disabled = cleanStringSlice(cfg.Workflows.Disabled)

	if len(cfg.MCPServers) > 0 {
		cfg.MCP.Servers = cloneMCPServers(cfg.MCPServers)
	}
	cfg.MCP.Servers = defaultMCPServers(cfg.WorkDir, normalizeMCPServers(cfg.MCP.Servers))
	cfg.MCPServers = cloneMCPServers(cfg.MCP.Servers)

	cfg.LSP = normalizeLSPConfig(cfg.LSP)
	cfg.resetAutomaticServices()
	cfg.normalizeORT()
	cfg.normalizeJev()

	cfg.normalizeSessionMemory()
	ensureDefaultToolResultCompressHook(cfg)

	for i := range cfg.Providers {
		p := &cfg.Providers[i]
		if p.APIKeyEnv != "" {
			if v := os.Getenv(p.APIKeyEnv); v != "" {
				p.APIKey = v
			}
		}
		if p.BaseURLEnv != "" {
			if v := os.Getenv(p.BaseURLEnv); v != "" {
				p.BaseURL = v
			}
		}
		for j := range p.Models {
			if p.Models[j].Provider == "" {
				p.Models[j].Provider = p.Name
			}
		}
	}

	if len(cfg.Providers) == 0 {
		applyEnvLegacy(cfg)
		cfg.normalizeAutomaticServices()
		return nil
	}

	if err := cfg.validateProviders(); err != nil {
		return err
	}

	prov, mdl, err := cfg.resolveActive()
	if err != nil {
		return err
	}

	cfg.APIKey = prov.APIKey
	cfg.BaseURL = prov.BaseURL
	if strings.TrimSpace(prov.APIFormat) != "" {
		cfg.APIFormat = anthropic.NormalizeFormat(prov.APIFormat)
	} else {
		cfg.APIFormat = cfg.defaultAPIFormat
	}
	cfg.Model = mdl.ID
	cfg.MaxContextTokens = cfg.resolveModelContextTokens(mdl)
	cfg.lastResolvedContextTokens = cfg.MaxContextTokens
	if mdl.MaxTokens != nil {
		cfg.MaxTokens = *mdl.MaxTokens
	}
	if mdl.MaxTurns != nil {
		cfg.MaxTurns = *mdl.MaxTurns
	}
	if mdl.Thinking != nil {
		cfg.Thinking = *mdl.Thinking
	}
	if mdl.ThinkingText != nil {
		cfg.ThinkingText = *mdl.ThinkingText
	}
	if mdl.Effort != "" {
		cfg.Effort = mdl.Effort
	}
	if strings.TrimSpace(cfg.Effort) == "" {
		cfg.Effort = "high"
	}
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = 64_000
	}
	cfg.normalizeAutomaticServices()
	cfg.FastModel = strings.TrimSpace(cfg.FastModel)
	if cfg.FastModel == "" {
		cfg.FastModel = cfg.resolveFastModelName(prov.Name)
	}
	if cfg.MaxTurns < 0 {
		cfg.MaxTurns = 0
	}
	return nil
}

type ModelInfo struct {
	Provider    string
	Name        string
	ID          string
	DisplayName string
	Default     bool
	Current     bool
}

// ListModels returns models for the currently selected provider only.
// Use /provider to switch providers before listing other providers' models.
func (cfg Config) ListModels() []ModelInfo {
	if len(cfg.Providers) == 0 {
		return []ModelInfo{{Name: cfg.Model, ID: cfg.Model, Current: true}}
	}
	providerName := strings.TrimSpace(cfg.Provider)
	if providerName == "" {
		if prov, _, err := cfg.resolveActive(); err == nil {
			providerName = prov.Name
		}
	}
	if providerName == "" {
		for _, p := range cfg.Providers {
			if len(p.Models) > 0 {
				providerName = p.Name
				break
			}
		}
	}
	active := cfg.Model
	models := make([]ModelInfo, 0)
	for _, model := range cfg.modelsOf(providerName) {
		models = append(models, ModelInfo{
			Provider:    providerName,
			Name:        model.Name,
			ID:          model.ID,
			DisplayName: model.DisplayName,
			Default:     model.Default,
			Current:     model.Name == active || model.ID == active,
		})
	}
	return models
}

func (cfg Config) WithModel(model string) (Config, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		return cfg, fmt.Errorf("model is required")
	}
	next := cfg
	next.Model = model
	if cfg.defaultAPIFormat != "" {
		next.Thinking = cfg.defaultThinking
	}
	// Keep the active provider so /model only switches within the current provider.
	// If the model is not on that provider, fall back to resolving by model name.
	if len(next.Providers) > 0 {
		providerName := strings.TrimSpace(cfg.Provider)
		if providerName == "" {
			if prov, _, err := cfg.resolveActive(); err == nil {
				providerName = prov.Name
			}
		}
		if providerName != "" {
			found := false
			for _, m := range cfg.modelsOf(providerName) {
				if m.Name == model || m.ID == model {
					found = true
					break
				}
			}
			if found {
				next.Provider = providerName
			} else {
				next.Provider = ""
			}
		}
	}
	if err := next.Normalize(); err != nil {
		return cfg, err
	}
	return next, nil
}

func (cfg Config) WithProvider(provider string) (Config, error) {
	provider = strings.TrimSpace(provider)
	if provider == "" {
		return cfg, fmt.Errorf("provider is required")
	}
	next := cfg
	next.Provider = provider
	if cfg.defaultAPIFormat != "" {
		next.Thinking = cfg.defaultThinking
	}
	if err := next.Normalize(); err != nil {
		return cfg, err
	}
	return next, nil
}

func (cfg Config) resolveActive() (ResolvedProvider, ModelConfig, error) {
	var prov ResolvedProvider
	if cfg.Provider != "" {
		found := false
		for _, p := range cfg.Providers {
			if p.Name == cfg.Provider {
				prov = ResolvedProvider{Name: p.Name, APIKey: p.APIKey, BaseURL: p.BaseURL, APIFormat: p.APIFormat}
				found = true
				break
			}
		}
		if !found {
			return ResolvedProvider{}, ModelConfig{}, fmt.Errorf("provider %q not found in providers list", cfg.Provider)
		}
	} else {
		candidates := collectProvidersForModel(cfg.Providers, cfg.Model)
		if len(candidates) == 0 {
			candidates = collectDefaultProviders(cfg.Providers)
		}
		if len(candidates) == 0 {
			for _, p := range cfg.Providers {
				if len(p.Models) > 0 {
					candidates = []ResolvedProvider{{Name: p.Name, APIKey: p.APIKey, BaseURL: p.BaseURL, APIFormat: p.APIFormat}}
					break
				}
			}
		}
		if len(candidates) == 0 {
			return ResolvedProvider{}, ModelConfig{}, fmt.Errorf("no provider with configured models")
		}
		if len(candidates) > 1 {
			names := make([]string, len(candidates))
			for i, c := range candidates {
				names[i] = c.Name
			}
			return ResolvedProvider{}, ModelConfig{}, fmt.Errorf("multiple providers (%s) match — set \"provider\" explicitly", strings.Join(names, ", "))
		}
		prov = candidates[0]
	}

	if cfg.Model == "" {
		for _, m := range cfg.modelsOf(prov.Name) {
			if m.Default {
				return prov, m, nil
			}
		}
		models := cfg.modelsOf(prov.Name)
		if len(models) > 0 {
			return prov, models[0], nil
		}
		return prov, ModelConfig{}, fmt.Errorf("provider %q has no models configured", prov.Name)
	}

	models := cfg.modelsOf(prov.Name)
	for _, m := range models {
		if m.Name == cfg.Model || m.ID == cfg.Model {
			return prov, m, nil
		}
	}
	if len(models) > 0 {
		return prov, models[0], nil
	}
	return prov, ModelConfig{}, fmt.Errorf("provider %q has no models configured", prov.Name)
}

func collectProvidersForModel(providers []ProviderConfig, model string) []ResolvedProvider {
	if model == "" {
		return nil
	}
	var out []ResolvedProvider
	for _, p := range providers {
		for _, m := range p.Models {
			if m.Name == model || m.ID == model {
				out = append(out, ResolvedProvider{Name: p.Name, APIKey: p.APIKey, BaseURL: p.BaseURL, APIFormat: p.APIFormat})
				break
			}
		}
	}
	return out
}

func collectDefaultProviders(providers []ProviderConfig) []ResolvedProvider {
	var out []ResolvedProvider
	for _, p := range providers {
		for _, m := range p.Models {
			if m.Default {
				out = append(out, ResolvedProvider{Name: p.Name, APIKey: p.APIKey, BaseURL: p.BaseURL, APIFormat: p.APIFormat})
				break
			}
		}
	}
	return out
}

func (cfg Config) modelsOf(name string) []ModelConfig {
	for _, p := range cfg.Providers {
		if p.Name == name {
			return p.Models
		}
	}
	return nil
}

func (cfg Config) resolveFastModelName(providerName string) string {
	for _, m := range cfg.modelsOf(providerName) {
		if m.Fast {
			return m.ID
		}
	}
	return ""
}

func (cfg Config) validateProviders() error {
	for _, p := range cfg.Providers {
		if p.Name == "" {
			return fmt.Errorf("provider name is required")
		}
		for _, m := range p.Models {
			seenEfforts := make(map[string]bool)
			for _, effort := range m.SupportedEfforts {
				if strings.TrimSpace(effort) == "" || effort != strings.TrimSpace(effort) || seenEfforts[effort] {
					return fmt.Errorf("invalid supported_efforts (provider %q, model %q)", p.Name, m.Name)
				}
				seenEfforts[effort] = true
			}
			if m.SupportedEfforts != nil && m.Effort != "" && !seenEfforts[m.Effort] {
				return fmt.Errorf("default effort is not in supported_efforts (provider %q, model %q)", p.Name, m.Name)
			}
			if m.Name == "" {
				return fmt.Errorf("model name is required (provider %q)", p.Name)
			}
			if m.ID == "" {
				return fmt.Errorf("model id is required (provider %q, model %q)", p.Name, m.Name)
			}
		}
	}
	return nil
}

// SetCLIProviderOverride switches the config to the direct single-provider
// path used by --api-key/--base-url/--api-format: configured providers are
// ignored for this process and CLI values outrank environment fallback in
// later Normalize calls.
func (cfg *Config) SetCLIProviderOverride(apiKey, baseURL, apiFormat string) {
	if apiKey != "" {
		cfg.APIKey = apiKey
		cfg.cliAPIKeySet = true
	}
	if baseURL != "" {
		cfg.BaseURL = baseURL
		cfg.cliBaseURLSet = true
	}
	if strings.TrimSpace(apiFormat) != "" {
		cfg.defaultAPIFormat = anthropic.NormalizeFormat(apiFormat)
		cfg.APIFormat = cfg.defaultAPIFormat
	}
	cfg.Providers = nil
	cfg.Provider = ""
}

// ValidateModelRuntime checks the selected provider endpoint without probing
// it: malformed URLs and missing credentials fail before startup. Local
// loopback endpoints may omit credentials.
func (cfg Config) ValidateModelRuntime() error {
	if strings.TrimSpace(cfg.Model) == "" {
		return fmt.Errorf("selected model has no model ID")
	}
	local := false
	if cfg.BaseURL != "" {
		u, err := url.Parse(cfg.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			return fmt.Errorf("provider %q has an invalid API endpoint", cfg.Provider)
		}
		ip := net.ParseIP(u.Hostname())
		local = strings.EqualFold(u.Hostname(), "localhost") || (ip != nil && ip.IsLoopback())
	}
	if strings.TrimSpace(cfg.APIKey) == "" && !local {
		return fmt.Errorf("provider %q has no API credentials; configure its API key before selecting this model", cfg.Provider)
	}
	return nil
}

func applyEnvLegacy(cfg *Config) {
	if v := os.Getenv("ANTHROPIC_API_KEY"); v != "" && !cfg.cliAPIKeySet {
		cfg.APIKey = v
	}
	if v := os.Getenv("ANTHROPIC_BASE_URL"); v != "" && !cfg.cliBaseURLSet {
		cfg.BaseURL = v
	}
	if cfg.Model == "" {
		cfg.Model = anthropic.DefaultModel
	}
	cfg.FastModel = strings.TrimSpace(cfg.FastModel)
	cfg.MaxContextTokens = cfg.resolveModelContextTokens(ModelConfig{ID: cfg.Model})
	cfg.lastResolvedContextTokens = cfg.MaxContextTokens
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = 64_000
	}
	if cfg.MaxTurns < 0 {
		cfg.MaxTurns = 0
	}
	if strings.TrimSpace(cfg.Effort) == "" {
		cfg.Effort = "high"
	}
}

// ensureDefaultToolResultCompressHook injects the built-in PostToolUse compressor
// when the user has not already configured it (or has empty hooks).
// Opt out by adding a builtin named disable_compress_tool_result under PostToolUse.
func ensureDefaultToolResultCompressHook(cfg *Config) {
	if cfg == nil {
		return
	}
	if cfg.Hooks.Events == nil {
		cfg.Hooks.Events = hook.DefaultConfig().Events
		return
	}
	groups := cfg.Hooks.Events[hook.EventPostToolUse]
	for _, g := range groups {
		for _, h := range g.Hooks {
			name := strings.TrimSpace(h.Name)
			if name == "" {
				name = strings.TrimSpace(h.Command)
			}
			if !strings.EqualFold(strings.TrimSpace(h.Type), "builtin") {
				continue
			}
			switch name {
			case hook.BuiltinCompressToolResult, hook.BuiltinDisableCompressToolResult:
				return
			}
		}
	}
	// Append rather than replace so user PostToolUse hooks stay.
	cfg.Hooks.Events[hook.EventPostToolUse] = append(groups, hook.MatcherConfig{
		Matcher: "*",
		Hooks: []hook.CommandConfig{
			{
				Type:     "builtin",
				Name:     hook.BuiltinCompressToolResult,
				FailMode: "open",
			},
		},
	})
}

func (cfg *Config) normalizeSessionMemory() {
	if cfg.Session.DefaultSession == "" {
		cfg.Session.DefaultSession = "main"
	}
	if cfg.Session.Dir == "" {
		cfg.Session.Dir = DefaultSessionDir(cfg.WorkDir)
	} else {
		cfg.Session.Dir = expandPath(cfg.Session.Dir)
		if !filepath.IsAbs(cfg.Session.Dir) && cfg.WorkDir != "" {
			cfg.Session.Dir = filepath.Join(cfg.WorkDir, cfg.Session.Dir)
		}
	}
	if cfg.Memory.MaxRecentTurns <= 0 {
		cfg.Memory.MaxRecentTurns = 20
	}
	if cfg.Memory.Path == "" {
		cfg.Memory.Path = DefaultMemoryPath(cfg.WorkDir)
	} else {
		cfg.Memory.Path = expandPath(cfg.Memory.Path)
		if !filepath.IsAbs(cfg.Memory.Path) && cfg.WorkDir != "" {
			cfg.Memory.Path = filepath.Join(cfg.WorkDir, cfg.Memory.Path)
		}
	}
	if cfg.Memory.SummaryThresholdTokens <= 0 {
		cfg.Memory.SummaryThresholdTokens = 60_000
	}
	if cfg.Memory.SummaryTriggerPercent <= 0 {
		cfg.Memory.SummaryTriggerPercent = 50
	}
	if cfg.Memory.SummaryTriggerPercent > 100 {
		cfg.Memory.SummaryTriggerPercent = 100
	}
	if cfg.Memory.CompactionTriggerPercent <= 0 {
		cfg.Memory.CompactionTriggerPercent = 85
	}
	if cfg.Memory.CompactionTargetPercent <= 0 {
		cfg.Memory.CompactionTargetPercent = 15
	}
	if cfg.Memory.CompactionTriggerPercent > 100 {
		cfg.Memory.CompactionTriggerPercent = 100
	}
	if cfg.Memory.CompactionTargetPercent > 100 {
		cfg.Memory.CompactionTargetPercent = 100
	}
	if cfg.Memory.CompactionTargetPercent >= cfg.Memory.CompactionTriggerPercent {
		cfg.Memory.CompactionTargetPercent = cfg.Memory.CompactionTriggerPercent - 10
		if cfg.Memory.CompactionTargetPercent < 1 {
			cfg.Memory.CompactionTargetPercent = 1
		}
	}
	if cfg.Memory.RetrievalLimit <= 0 {
		cfg.Memory.RetrievalLimit = 8
	}
	if cfg.Memory.RetrievalContextPercent <= 0 {
		cfg.Memory.RetrievalContextPercent = 10
	}
	if cfg.Memory.RetrievalContextPercent > 10 {
		cfg.Memory.RetrievalContextPercent = 10
	}
	if cfg.Memory.RetrievalMinTokens <= 0 {
		cfg.Memory.RetrievalMinTokens = 10_000
	}
	if cfg.Memory.RetrievalMaxTokens <= 0 {
		cfg.Memory.RetrievalMaxTokens = 50_000
	}
	if cfg.Memory.RetrievalMaxTokens < cfg.Memory.RetrievalMinTokens {
		cfg.Memory.RetrievalMaxTokens = cfg.Memory.RetrievalMinTokens
	}
}

func PersistencePath(_ string, _ string) string {
	return DefaultRuntimeSettingsPath()
}

func SaveLocalOverrides(path string, updates map[string]any) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return fmt.Errorf("settings path is required")
	}
	if len(updates) == 0 {
		return nil
	}

	path = filepath.Clean(expandPath(path))
	data := map[string]any{}
	if existing, err := os.ReadFile(path); err == nil {
		if len(strings.TrimSpace(string(existing))) > 0 {
			if err := json.Unmarshal(existing, &data); err != nil {
				return settingsParseError("parse existing settings", path, existing, err)
			}
			if data == nil {
				return fmt.Errorf("existing settings %q must be a JSON object", path)
			}
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("read existing settings %q: %w", path, err)
	}

	for key, value := range updates {
		if key == "" {
			continue
		}
		if existingObject, ok := data[key].(map[string]any); ok {
			if updateObject, ok := value.(map[string]any); ok {
				merged := make(map[string]any, len(existingObject)+len(updateObject))
				for k, v := range existingObject {
					merged[k] = v
				}
				for k, v := range updateObject {
					merged[k] = v
				}
				data[key] = merged
				continue
			}
		}
		data[key] = value
	}

	if _, changed := updates["jev"]; changed {
		delete(data, "ort")
		if jev, ok := data["jev"].(map[string]any); ok {
			for _, key := range []string{"model_dir", "dtype", "engine", "ort_lib"} {
				delete(jev, key)
			}
		}
	}
	encoded, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return fmt.Errorf("encode settings %q: %w", path, err)
	}
	encoded = append(encoded, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create settings directory %q: %w", filepath.Dir(path), err)
	}
	if err := writeSettingsFile(path, encoded); err != nil {
		return fmt.Errorf("write settings %q: %w", path, err)
	}
	return nil
}

func discoverDefaultPaths() []string {
	cwd, _ := os.Getwd()
	home, _ := os.UserHomeDir()
	paths := []string{
		filepath.Join(home, configDirName, settingsFileName),
		filepath.Join(cwd, configDirName, settingsFileName),
		filepath.Join(cwd, configDirName, settingsLocalName),
		// Runtime settings are always written here by the Web UI and must
		// override all project-level configuration on the next startup.
		filepath.Join(home, configDirName, settingsLocalName),
	}
	return uniqueNonEmpty(paths)
}

func loadOptionalFile(cfg *Config, path string) error {
	if path == "" {
		return nil
	}
	_, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat config %q: %w", path, err)
	}
	return loadFile(cfg, path)
}

func loadFile(cfg *Config, path string) error {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return fmt.Errorf("read config %q: %w", path, err)
	}
	if err := applyJSONConfig(cfg, data); err != nil {
		return settingsParseError("parse config", path, data, err)
	}
	return nil
}

func applyJSONConfig(cfg *Config, data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	for key, value := range raw {
		switch key {
		case "api_key":
			if err := json.Unmarshal(value, &cfg.APIKey); err != nil {
				return err
			}
		case "base_url":
			if err := json.Unmarshal(value, &cfg.BaseURL); err != nil {
				return err
			}
		case "api_format":
			if err := json.Unmarshal(value, &cfg.APIFormat); err != nil {
				return err
			}
			if cfg.defaultAPIFormat != "" {
				cfg.defaultAPIFormat = anthropic.NormalizeFormat(cfg.APIFormat)
			}
		case "proxy":
			if err := json.Unmarshal(value, &cfg.Proxy); err != nil {
				return err
			}
		case "model":
			if err := json.Unmarshal(value, &cfg.Model); err != nil {
				return err
			}
		case "subagents":
			if err := json.Unmarshal(value, &cfg.Subagents); err != nil {
				return err
			}
		case "context_nudge":
			if err := json.Unmarshal(value, &cfg.ContextNudge); err != nil {
				return err
			}
		case "max_context_tokens":
			if err := json.Unmarshal(value, &cfg.manualContextTokens); err != nil {
				return err
			}
		case "max_tokens":
			if err := json.Unmarshal(value, &cfg.MaxTokens); err != nil {
				return err
			}
		case "system_prompt":
			if err := json.Unmarshal(value, &cfg.SystemPrompt); err != nil {
				return err
			}
		case "batch":
			if err := json.Unmarshal(value, &cfg.Batch); err != nil {
				return err
			}
		case "background_tasks":
			if err := json.Unmarshal(value, &cfg.BackgroundTasks); err != nil {
				return err
			}
		case "work_dir":
			if err := json.Unmarshal(value, &cfg.WorkDir); err != nil {
				return err
			}
		case "max_turns":
			if err := json.Unmarshal(value, &cfg.MaxTurns); err != nil {
				return err
			}
		case "stream":
			if err := json.Unmarshal(value, &cfg.Stream); err != nil {
				return err
			}
		case "thinking":
			if err := json.Unmarshal(value, &cfg.Thinking); err != nil {
				return err
			}
			if cfg.defaultAPIFormat != "" {
				cfg.defaultThinking = cfg.Thinking
			}
		case "thinking_text":
			if err := json.Unmarshal(value, &cfg.ThinkingText); err != nil {
				return err
			}
		case "supported_efforts":
			if err := json.Unmarshal(value, &cfg.SupportedEfforts); err != nil {
				return err
			}
		case "effort":
			if err := json.Unmarshal(value, &cfg.Effort); err != nil {
				return err
			}
		case "permission_mode":
			if err := json.Unmarshal(value, &cfg.PermissionMode); err != nil {
				return err
			}
		case "permissions":
			if err := applyPermissionsJSON(&cfg.Permissions, value); err != nil {
				return err
			}
		case "hooks":
			if err := applyHooksJSON(&cfg.Hooks, value); err != nil {
				return err
			}
		case "tui":
			if err := applyTUIJSON(&cfg.TUI, value); err != nil {
				return err
			}
		case "skills":
			if err := applySkillsJSON(&cfg.Skills, value); err != nil {
				return err
			}
		case "agent_server":
			if err := json.Unmarshal(value, &cfg.AgentServer); err != nil {
				return err
			}
		case "mcp":
			if err := applyMCPJSON(&cfg.MCP, value); err != nil {
				return err
			}
			// Keep the legacy mirror synchronized so Normalize does not let an
			// earlier mcp_servers layer overwrite this later mcp layer.
			cfg.MCPServers = cloneMCPServers(cfg.MCP.Servers)
		case "mcp_servers", "mcpServers":
			servers, err := parseMCPServers(value)
			if err != nil {
				return err
			}
			cfg.MCPServers = servers
		case "session":
			if err := json.Unmarshal(value, &cfg.Session); err != nil {
				return err
			}
		case "memory":
			if err := json.Unmarshal(value, &cfg.Memory); err != nil {
				return err
			}
		case "sandbox":
			if err := json.Unmarshal(value, &cfg.Sandbox); err != nil {
				return err
			}
		case "image":
			if err := json.Unmarshal(value, &cfg.Image); err != nil {
				return err
			}
		case "tool_search":
			if err := json.Unmarshal(value, &cfg.ToolSearch); err != nil {
				return err
			}
		case "codegraph":
			if err := json.Unmarshal(value, &cfg.CodeGraph); err != nil {
				return err
			}
		case "checkpoint":
			if err := json.Unmarshal(value, &cfg.Checkpoint); err != nil {
				return err
			}
		case "computer_use":
			if err := json.Unmarshal(value, &cfg.ComputerUse); err != nil {
				return err
			}
		case "jev":
			if err := json.Unmarshal(value, &cfg.Jev); err != nil {
				return err
			}
		case "ort":
			if err := json.Unmarshal(value, &cfg.ORT); err != nil {
				return err
			}
		case "provider":
			if err := json.Unmarshal(value, &cfg.Provider); err != nil {
				return err
			}
		case "providers":
			if err := json.Unmarshal(value, &cfg.Providers); err != nil {
				return err
			}
		}
	}
	// The legacy top-level field is still supported. Synchronize it only when
	// this config layer does not explicitly set permissions.mode; otherwise
	// the nested field takes precedence regardless of map iteration order.
	if _, ok := raw["permission_mode"]; ok {
		var permissions map[string]json.RawMessage
		if value, ok := raw["permissions"]; ok {
			if err := json.Unmarshal(value, &permissions); err != nil {
				return err
			}
		}
		if _, hasMode := permissions["mode"]; !hasMode {
			cfg.Permissions.Mode = cfg.PermissionMode
		}
	}
	return nil
}

func applyPermissionsJSON(cfg *permission.Config, data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	for key, value := range raw {
		switch key {
		case "mode":
			if err := json.Unmarshal(value, &cfg.Mode); err != nil {
				return err
			}
		case "bypass_subagents":
			if err := json.Unmarshal(value, &cfg.BypassSubagents); err != nil {
				return err
			}
		case "allow", "allowed_tools":
			if err := json.Unmarshal(value, &cfg.Allow); err != nil {
				return err
			}
		case "allow_bash", "allowed_bash":
			if err := json.Unmarshal(value, &cfg.AllowBash); err != nil {
				return err
			}
		}
	}
	return nil
}

func applyTUIJSON(cfg *TUIConfig, data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	for key, value := range raw {
		switch key {
		case "theme":
			if err := json.Unmarshal(value, &cfg.Theme); err != nil {
				return err
			}
		case "background":
			if err := json.Unmarshal(value, &cfg.Background); err != nil {
				return err
			}
		}
	}
	return nil
}

func applySkillsJSON(cfg *SkillsConfig, data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	for key, value := range raw {
		switch key {
		case "paths":
			if err := json.Unmarshal(value, &cfg.Paths); err != nil {
				return err
			}
		case "enabled":
			if err := json.Unmarshal(value, &cfg.Enabled); err != nil {
				return err
			}
		case "disabled":
			if err := json.Unmarshal(value, &cfg.Disabled); err != nil {
				return err
			}
		}
	}
	return nil
}

func applyMCPJSON(cfg *MCPConfig, data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	for key, value := range raw {
		switch key {
		case "servers", "mcp_servers", "mcpServers":
			servers, err := parseMCPServers(value)
			if err != nil {
				return err
			}
			cfg.Servers = servers
		}
	}
	return nil
}

func applyHooksJSON(cfg *hook.Config, data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if events, ok := raw["events"]; ok {
		return json.Unmarshal(events, &cfg.Events)
	}
	if cfg.Events == nil {
		cfg.Events = make(map[hook.EventName][]hook.MatcherConfig)
	}
	for key, value := range raw {
		var groups []hook.MatcherConfig
		if err := json.Unmarshal(value, &groups); err != nil {
			return err
		}
		cfg.Events[hook.EventName(key)] = groups
	}
	return nil
}

func parseMCPServers(data []byte) ([]MCPServerConfig, error) {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var servers []MCPServerConfig
		if err := json.Unmarshal(data, &servers); err != nil {
			return nil, err
		}
		return normalizeMCPServers(servers), nil
	}

	var named map[string]json.RawMessage
	if err := json.Unmarshal(data, &named); err != nil {
		return nil, err
	}
	servers := make([]MCPServerConfig, 0, len(named))
	for name, value := range named {
		var server MCPServerConfig
		if err := json.Unmarshal(value, &server); err != nil {
			return nil, err
		}
		if server.Name == "" {
			server.Name = name
		}
		servers = append(servers, server)
	}
	return normalizeMCPServers(servers), nil
}

// Canonical MCP remote transport. Legacy config values "sse" and "http" are
// normalized to this name because the old SSE/HTTP transports are deprecated.
const MCPTransportStreamableHTTP = "STREAMABLE_HTTP"

func normalizeMCPServers(servers []MCPServerConfig) []MCPServerConfig {
	if len(servers) == 0 {
		return nil
	}
	out := make([]MCPServerConfig, 0, len(servers))
	for _, server := range servers {
		if server.Name == "" {
			continue
		}
		server.Transport = strings.TrimSpace(server.Transport)
		if server.Transport == "" {
			server.Transport = strings.TrimSpace(server.Type)
		}
		if server.Transport == "" {
			server.Transport = "stdio"
		}
		server.Transport = NormalizeMCPTransport(server.Transport)
		server.Type = server.Transport
		server.Command = expandPath(server.Command)
		server.URL = strings.TrimSpace(server.URL)
		server.Args = cleanStringSlice(server.Args)
		server.Headers = cleanStringMap(server.Headers)
		server.Env = cleanStringMap(server.Env)
		out = append(out, server)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

// NormalizeMCPTransport maps legacy remote transports onto STREAMABLE_HTTP.
// Unknown values are returned trimmed so callers can reject them.
func NormalizeMCPTransport(value string) string {
	trimmed := strings.TrimSpace(value)
	switch strings.ToLower(trimmed) {
	case "":
		return "stdio"
	case "stdio":
		return "stdio"
	case "sse", "http", "streamable", "streamable_http", "streamable-http":
		return MCPTransportStreamableHTTP
	default:
		// Preserve canonical STREAMABLE_HTTP casing if already provided.
		if strings.EqualFold(trimmed, MCPTransportStreamableHTTP) {
			return MCPTransportStreamableHTTP
		}
		return trimmed
	}
}

func defaultSkillPaths(workDir string, configured []string) []string {
	return uniqueNonEmpty(append(DefaultSkillDirs(workDir), configured...))
}

func defaultWorkflowPaths(workDir string, configured []string) []string {
	return uniqueNonEmpty(append(DefaultWorkflowDirs(workDir), configured...))
}

func defaultMCPServers(workDir string, configured []MCPServerConfig) []MCPServerConfig {
	merged := map[string]MCPServerConfig{}
	for _, server := range configured {
		merged[server.Name] = server
	}
	for _, path := range defaultMCPConfigPaths(workDir) {
		servers, err := loadMCPServersFromFile(path)
		if err != nil {
			continue
		}
		for _, server := range servers {
			if _, exists := merged[server.Name]; exists {
				continue
			}
			merged[server.Name] = server
		}
	}
	if len(merged) == 0 {
		return nil
	}
	out := make([]MCPServerConfig, 0, len(merged))
	for _, server := range merged {
		out = append(out, server)
	}
	return normalizeMCPServers(out)
}

func defaultMCPConfigPaths(workDir string) []string {
	paths := []string{
		filepath.Join(UserConfigDir(), settingsFileName),
		filepath.Join(UserConfigDir(), settingsLocalName),
	}
	if projectDir := ProjectConfigDir(workDir); projectDir != "" {
		paths = append(paths,
			filepath.Join(projectDir, settingsFileName),
			filepath.Join(projectDir, settingsLocalName),
		)
	}
	return uniqueNonEmpty(paths)
}

func loadMCPServersFromFile(path string) ([]MCPServerConfig, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	if value, ok := raw["mcp"]; ok {
		var cfg MCPConfig
		if err := applyMCPJSON(&cfg, value); err != nil {
			return nil, err
		}
		if len(cfg.Servers) > 0 {
			return normalizeMCPServers(cfg.Servers), nil
		}
	}
	if value, ok := raw["mcp_servers"]; ok {
		return parseMCPServers(value)
	}
	if value, ok := raw["mcpServers"]; ok {
		return parseMCPServers(value)
	}
	return nil, nil
}

func cloneMCPServers(servers []MCPServerConfig) []MCPServerConfig {
	if len(servers) == 0 {
		return nil
	}
	out := make([]MCPServerConfig, len(servers))
	copy(out, servers)
	for i := range out {
		out[i].Args = append([]string(nil), out[i].Args...)
		out[i].Headers = cleanStringMap(out[i].Headers)
		out[i].Env = cleanStringMap(out[i].Env)
	}
	return out
}

func normalizeLSPConfig(cfg LSPConfig) LSPConfig {
	out := LSPConfig{
		Enabled:         cfg.Enabled,
		IncludeDefaults: cfg.IncludeDefaults,
	}
	if len(cfg.Servers) == 0 {
		return out
	}
	servers := make([]LSPServerConfig, 0, len(cfg.Servers))
	for _, s := range cfg.Servers {
		if s.Disabled {
			continue
		}
		s.Language = strings.TrimSpace(s.Language)
		exts := make([]string, 0, len(s.Extensions))
		seen := map[string]struct{}{}
		for _, e := range s.Extensions {
			e = strings.TrimSpace(strings.ToLower(e))
			if e == "" {
				continue
			}
			if !strings.HasPrefix(e, ".") {
				e = "." + e
			}
			if _, ok := seen[e]; ok {
				continue
			}
			seen[e] = struct{}{}
			exts = append(exts, e)
		}
		s.Extensions = exts
		cmd := make([]string, 0, len(s.Command))
		for _, a := range s.Command {
			a = strings.TrimSpace(a)
			if a != "" {
				cmd = append(cmd, a)
			}
		}
		s.Command = cmd
		if s.Language == "" || len(s.Command) == 0 || len(s.Extensions) == 0 {
			continue
		}
		servers = append(servers, s)
	}
	out.Servers = servers
	return out
}

// LSPEnabled reports whether the LSP tool should be registered.
// Default is enabled when Enabled is nil.
func (c Config) LSPEnabled() bool {
	if c.LSP.Enabled == nil {
		return true
	}
	return *c.LSP.Enabled
}

// LSPIncludeDefaults reports whether built-in language server mappings are merged.
// Default is true when IncludeDefaults is nil.
func (c Config) LSPIncludeDefaults() bool {
	if c.LSP.IncludeDefaults == nil {
		return true
	}
	return *c.LSP.IncludeDefaults
}

func (cfg *Config) normalizeImage() {
	if cfg == nil {
		return
	}
	img := &cfg.Image
	img.BaseURLEnv = strings.TrimSpace(img.BaseURLEnv)
	img.APIKeyEnv = strings.TrimSpace(img.APIKeyEnv)
	if img.APIKeyEnv != "" {
		if v := strings.TrimSpace(os.Getenv(img.APIKeyEnv)); v != "" {
			img.APIKey = v
		}
	}
	if img.BaseURLEnv != "" {
		if v := strings.TrimSpace(os.Getenv(img.BaseURLEnv)); v != "" {
			img.BaseURL = v
		}
	}
	// Ordinary chat environment variables are fallbacks for explicit image
	// settings, not evidence that an unconfigured provider supports Images API.
	configured := img.Model != "" || img.EditModel != "" || img.BaseURL != "" || img.BaseURLEnv != "" || img.APIKey != "" || img.APIKeyEnv != "" ||
		(img.Enabled != nil && *img.Enabled) || strings.TrimSpace(os.Getenv("OPENAI_IMAGE_BASE_URL")) != ""
	if configured && strings.TrimSpace(img.APIKey) == "" {
		if v := strings.TrimSpace(os.Getenv("OPENAI_API_KEY")); v != "" {
			img.APIKey = v
		}
	}
	if configured && strings.TrimSpace(img.BaseURL) == "" {
		if v := strings.TrimSpace(os.Getenv("OPENAI_IMAGE_BASE_URL")); v != "" {
			img.BaseURL = v
		} else if v := strings.TrimSpace(os.Getenv("OPENAI_BASE_URL")); v != "" {
			img.BaseURL = v
		}
	}
	img.BaseURL = strings.TrimRight(strings.TrimSpace(img.BaseURL), "/")
	img.APIKey = strings.TrimSpace(img.APIKey)
	img.Model = strings.TrimSpace(img.Model)
	img.EditModel = strings.TrimSpace(img.EditModel)
	img.Size = strings.TrimSpace(img.Size)
	img.Quality = strings.TrimSpace(img.Quality)
	img.OutputDir = strings.TrimSpace(img.OutputDir)
	if img.OutputDir == "" {
		img.OutputDir = filepath.Join(configDirName, "images")
	}
	if img.TimeoutSec <= 0 {
		img.TimeoutSec = 120
	}
	if img.TimeoutSec > 600 {
		img.TimeoutSec = 600
	}
	if img.EditModel == "" {
		img.EditModel = img.Model
	}
}

// ImageEnabled reports whether OpenAI-format image tools should be registered.
// Requires base_url + api_key after normalize; Enabled=false disables explicitly.
func (c Config) ImageEnabled() bool {
	if c.Image.Enabled != nil && !*c.Image.Enabled {
		return false
	}
	return strings.TrimSpace(c.Image.BaseURL) != "" && strings.TrimSpace(c.Image.APIKey) != ""
}

// ComputerUseEnabled reports whether desktop automation tools/skills register.
func (c Config) ComputerUseEnabled() bool {
	return c.ComputerUse.Enabled && (c.ComputerUse.Backend == "" || c.ComputerUse.Backend == ComputerUseBackendNative)
}

// normalizeEmbedding resolves configured embedding environment variables.
func (cfg *Config) normalizeEmbedding() {
	if cfg == nil {
		return
	}
	emb := &cfg.Memory.Embedding
	emb.Type = strings.ToLower(strings.TrimSpace(emb.Type))
	switch emb.Type {
	case "", EmbeddingBackendAPI:
		emb.Type = EmbeddingBackendAPI
	case EmbeddingBackendLocal:
		// Legacy ONNX local maps onto llama.cpp GGUF.
		emb.Type = EmbeddingBackendGGUF
	default:
		if emb.Type != EmbeddingBackendGGUF {
			emb.Type = EmbeddingBackendAPI
		}
	}
	emb.BaseURL = strings.TrimSpace(emb.BaseURL)
	emb.Model = strings.TrimSpace(emb.Model)
	emb.ModelPath = strings.TrimSpace(emb.ModelPath)
	emb.LibDir = strings.TrimSpace(emb.LibDir)
	emb.BaseURLEnv = strings.TrimSpace(emb.BaseURLEnv)
	emb.APIKeyEnv = strings.TrimSpace(emb.APIKeyEnv)
	if emb.APIKeyEnv != "" {
		if v := strings.TrimSpace(os.Getenv(emb.APIKeyEnv)); v != "" {
			emb.APIKey = v
		}
	}
	if emb.BaseURLEnv != "" {
		if v := strings.TrimSpace(os.Getenv(emb.BaseURLEnv)); v != "" {
			emb.BaseURL = v
		}
	}
	if strings.TrimSpace(emb.APIKey) == "" {
		emb.APIKey = strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
	}
	if strings.TrimSpace(emb.BaseURL) == "" {
		if v := strings.TrimSpace(os.Getenv("OPENAI_BASE_URL")); v != "" {
			emb.BaseURL = v
		} else {
			emb.BaseURL = "https://api.openai.com/v1"
		}
	}
	emb.APIKey = strings.TrimSpace(emb.APIKey)
	emb.BaseURL = strings.TrimRight(strings.TrimSpace(emb.BaseURL), "/")
	if emb.ModelPath != "" {
		emb.ModelPath = expandPath(emb.ModelPath)
	}
	if emb.LibDir != "" {
		emb.LibDir = expandPath(emb.LibDir)
	}
	if emb.Type == EmbeddingBackendGGUF {
		if emb.ModelPath != "" && !strings.HasSuffix(strings.ToLower(emb.Model), ".gguf") {
			emb.Model = legacyModelName(emb.ModelPath)
		}
		if emb.Model == "" {
			emb.Model = "embeddinggemma-2-BF16.gguf"
		}
		emb.Model = localModelName(emb.Model)
		emb.ModelPath = LocalModelPath(emb.Model)
		emb.LibDir = ""
		emb.GPULayers = -1
		if emb.ContextSize <= 0 {
			emb.ContextSize = 2048
		}
		if emb.ContextSize > 8192 {
			emb.ContextSize = 8192
		}
	}
	if emb.TimeoutSec <= 0 {
		emb.TimeoutSec = 30
	}
	if emb.TimeoutSec > 300 {
		emb.TimeoutSec = 300
	}
	if emb.Dimensions < 0 {
		emb.Dimensions = 0
	}
	if emb.Threads < 0 {
		emb.Threads = 0
	}
}

func embeddingConfigEmpty(e EmbeddingConfig) bool {
	return !e.Enabled &&
		strings.TrimSpace(e.Type) == "" &&
		strings.TrimSpace(e.Model) == "" &&
		strings.TrimSpace(e.ModelPath) == "" &&
		strings.TrimSpace(e.APIKey) == "" &&
		strings.TrimSpace(e.BaseURL) == "" &&
		strings.TrimSpace(e.APIKeyEnv) == "" &&
		strings.TrimSpace(e.BaseURLEnv) == "" &&
		e.TimeoutSec == 0 &&
		e.Dimensions == 0 &&
		e.ContextSize == 0 &&
		e.Threads == 0 &&
		e.GPULayers == 0 &&
		e.IdleUnloadSec == 0
}

// normalizeOrganizer resolves explicit API settings or the selected local runtime.
func (cfg *Config) normalizeOrganizer() {
	if cfg == nil {
		return
	}
	org := &cfg.Memory.Organizer
	org.Runtime = strings.ToLower(strings.TrimSpace(org.Runtime))
	if org.Runtime == "" {
		org.Runtime = DefaultOrganizerRuntime
	}
	org.Model = strings.TrimSpace(org.Model)
	org.APIKey = strings.TrimSpace(org.APIKey)
	org.APIKeyEnv = strings.TrimSpace(org.APIKeyEnv)
	org.BaseURLEnv = strings.TrimSpace(org.BaseURLEnv)
	org.BaseURL = strings.TrimRight(strings.TrimSpace(org.BaseURL), "/")
	if org.Runtime == OrganizerRuntimeAPI {
		if v := strings.TrimSpace(os.Getenv(org.APIKeyEnv)); v != "" {
			org.APIKey = v
		}
		if v := strings.TrimSpace(os.Getenv(org.BaseURLEnv)); v != "" {
			org.BaseURL = strings.TrimRight(v, "/")
		}
		if strings.TrimSpace(org.APIFormat) == "" {
			org.APIFormat = anthropic.FormatOpenAI
		}
		org.APIFormat = anthropic.NormalizeFormat(org.APIFormat)
		org.ModelPath = ""
	} else {
		org.Processor = GPUProcessor()
		if org.Model == "" {
			org.Model = legacyModelName(org.ModelPath)
		}
		org.Model = localModelName(org.Model)
		org.ModelPath = LocalModelPath(org.Model)
		org.LibDir = ""
	}
	// Default / hard-cap 16k. The multi-GB RSS bug was n_batch==n_ctx, not a
	// large window by itself; yzma keeps n_batch <= 512 regardless.
	if org.ContextSize <= 0 {
		org.ContextSize = 16384
	}
	if org.ContextSize > 16384 {
		org.ContextSize = 16384
	}
	if org.Threads < 0 {
		org.Threads = 0
	}
	org.GPULayers = -1
	// ~800 tokens covers summary + a few XML candidates. Cap at 2048 so MaxOutput
	// cannot starve the prompt headroom inside a 16k window.
	if org.MaxOutputTokens <= 0 {
		org.MaxOutputTokens = 800
	}
	if org.MaxOutputTokens > 2048 {
		org.MaxOutputTokens = 2048
	}
	if org.Temperature < 0 {
		org.Temperature = 0
	}
	if org.Temperature > 2 {
		org.Temperature = 2
	}
	if org.TimeoutSec <= 0 {
		org.TimeoutSec = 180
	}
	if org.TimeoutSec > 900 {
		org.TimeoutSec = 900
	}
	// IdleUnloadSec: 0 keeps the runtime default (release after Generate + short
	// safety-net). Negative keeps the GGUF resident between calls.
}

// OrganizerType returns the normalized organizer runtime. Empty means "yzma".
func (c Config) OrganizerType() string {
	switch strings.ToLower(strings.TrimSpace(c.Memory.Organizer.Runtime)) {
	case OrganizerRuntimeAPI:
		return OrganizerRuntimeAPI
	case OrganizerRuntimeYzma:
		return OrganizerRuntimeYzma
	default:
		return DefaultOrganizerRuntime
	}
}

// OrganizerEnabled reports whether the selected backend is configured.
func (c Config) OrganizerEnabled() bool {
	if !c.Memory.Organizer.Enabled {
		return false
	}
	if c.OrganizerType() == OrganizerRuntimeAPI {
		org := c.Memory.Organizer
		return strings.TrimSpace(org.Model) != "" && strings.TrimSpace(org.BaseURL) != "" && strings.TrimSpace(org.APIKey) != ""
	}
	return strings.TrimSpace(c.Memory.Organizer.ModelPath) != ""
}

// OrganizerLibDir returns the configured llama.cpp shared-library directory,
// falling back to YZMA_LIB and then ~/.solcode/lib/llama.
func (c Config) OrganizerLibDir() string {
	if dir := strings.TrimSpace(c.Memory.Organizer.LibDir); dir != "" {
		return dir
	}
	if dir := strings.TrimSpace(os.Getenv("YZMA_LIB")); dir != "" {
		return dir
	}
	return filepath.Join(UserConfigDir(), "lib", "llama")
}

// EmbeddingType returns the normalized backend type. Empty Type means api.
// Legacy "local" is reported as gguf after normalize.
func (c Config) EmbeddingType() string {
	switch strings.ToLower(strings.TrimSpace(c.Memory.Embedding.Type)) {
	case EmbeddingBackendGGUF, EmbeddingBackendLocal:
		return EmbeddingBackendGGUF
	default:
		return EmbeddingBackendAPI
	}
}

// EmbeddingEnabled reports whether vector embeddings should be used.
//
// api requires enabled=true plus a resolvable api_key and model.
// gguf requires enabled=true and a model id or model_path.
func (c Config) EmbeddingEnabled() bool {
	emb := c.Memory.Embedding
	if !emb.Enabled {
		return false
	}
	switch c.EmbeddingType() {
	case EmbeddingBackendGGUF:
		return strings.TrimSpace(emb.Model) != "" || strings.TrimSpace(emb.ModelPath) != ""
	default:
		return strings.TrimSpace(emb.Model) != "" && strings.TrimSpace(emb.APIKey) != ""
	}
}

// JevBackendAPI / JevBackendLocal are the allowed JevConfig.Type values.
const (
	JevBackendAPI   = "api"
	JevBackendLocal = "local"
)

// JevType returns the normalized backend type. Empty Type means api so existing
// settings keep working without a migration.
func (c Config) JevType() string {
	switch strings.ToLower(strings.TrimSpace(c.Jev.Type)) {
	case JevBackendLocal:
		return JevBackendLocal
	default:
		return JevBackendAPI
	}
}

// JevEnabled requires an API key for hosted evaluation or an existing GGUF
// under ModelsDir for lazy local evaluation. GPU/model failures remain advisory.
func (c Config) JevEnabled() bool {
	if !c.Jev.Enabled {
		return false
	}
	switch c.JevType() {
	case JevBackendLocal:
		path := LocalModelPath(c.Jev.Model)
		info, err := os.Stat(path)
		return path != "" && err == nil && info.Mode().IsRegular()
	default:
		return strings.TrimSpace(c.Jev.APIKey) != ""
	}
}

// normalizeORT cleans shared ONNX Runtime settings. GPU stays off by default.
func (cfg *Config) normalizeORT() {
	if cfg == nil {
		return
	}
	if cfg.ORT.CudaDeviceID < 0 {
		cfg.ORT.CudaDeviceID = 0
	}
}

// normalizeJev resolves env indirection and bounds the timeout.
func (cfg *Config) normalizeJev() {
	if cfg == nil {
		return
	}
	jev := &cfg.Jev
	jev.Type = strings.ToLower(strings.TrimSpace(jev.Type))
	if jev.Type == "" {
		jev.Type = JevBackendAPI
	}
	jev.BaseURL = strings.TrimSpace(jev.BaseURL)
	jev.Model = strings.TrimSpace(jev.Model)
	jev.ModelDir = strings.TrimSpace(jev.ModelDir)
	jev.DType = strings.ToLower(strings.TrimSpace(jev.DType))
	jev.Engine = strings.ToLower(strings.TrimSpace(jev.Engine))
	jev.ORTLib = strings.TrimSpace(jev.ORTLib)
	jev.BaseURLEnv = strings.TrimSpace(jev.BaseURLEnv)
	jev.APIKeyEnv = strings.TrimSpace(jev.APIKeyEnv)
	if jev.APIKeyEnv != "" {
		if v := strings.TrimSpace(os.Getenv(jev.APIKeyEnv)); v != "" {
			jev.APIKey = v
		}
	}
	if jev.BaseURLEnv != "" {
		if v := strings.TrimSpace(os.Getenv(jev.BaseURLEnv)); v != "" {
			jev.BaseURL = v
		}
	}
	if strings.TrimSpace(jev.APIKey) == "" {
		jev.APIKey = strings.TrimSpace(os.Getenv("TYPESAFE_API_KEY"))
	}
	if strings.TrimSpace(jev.BaseURL) == "" {
		jev.BaseURL = strings.TrimSpace(os.Getenv("TYPESAFE_BASE_URL"))
	}
	jev.APIKey = strings.TrimSpace(jev.APIKey)
	jev.BaseURL = strings.TrimRight(strings.TrimSpace(jev.BaseURL), "/")
	if jev.Type == JevBackendLocal {
		if jev.Model == "" && strings.HasSuffix(strings.ToLower(jev.ModelDir), ".gguf") {
			jev.Model = legacyModelName(jev.ModelDir)
		}
		jev.Model = localModelName(jev.Model)
		jev.ModelDir, jev.DType, jev.ORTLib = "", "", ""
		jev.Engine = "gguf"
	}
	if jev.TimeoutSec <= 0 {
		jev.TimeoutSec = 20
	}
	if jev.TimeoutSec > 120 {
		jev.TimeoutSec = 120
	}
	if jev.RouteMinConfidence <= 0 || jev.RouteMinConfidence > 1 {
		jev.RouteMinConfidence = 0.6
	}
}

func cleanAndExpandPaths(paths []string) []string {
	paths = cleanStringSlice(paths)
	for i := range paths {
		paths[i] = expandPath(paths[i])
	}
	return paths
}

func expandPath(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if strings.HasPrefix(value, "~") {
		home, err := os.UserHomeDir()
		if err == nil && home != "" {
			value = filepath.Join(home, strings.TrimPrefix(value, "~"))
		}
	}
	return os.ExpandEnv(value)
}

func cleanStringSlice(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func cleanStringMap(values map[string]string) map[string]string {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]string, len(values))
	for key, value := range values {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		out[key] = strings.TrimSpace(value)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func uniqueNonEmpty(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}
