package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	_ "net/http/pprof"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/solosw/solcode/internal/acp"
	"github.com/solosw/solcode/internal/app"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/organizer/yzma"
	"github.com/solosw/solcode/internal/session"
	"github.com/solosw/solcode/internal/singleton"
)

// version is injected at link time by release builds:
//
//	-ldflags "-X main.version=v0.1.0"
var version = "dev"

func main() {
	if isSubagentWorkerCommand(os.Args[1:]) {
		os.Exit(runSubagentWorkerCommand(os.Stdin, os.Stdout, os.Stderr))
	}
	var configPath string
	var prompt string
	var workDir string
	var maxTurns int
	var timeout time.Duration

	var modelOverride string
	var apiKeyOverride string
	var baseURLOverride string
	var apiFormatOverride string
	var showVersion bool
	var acpMode bool
	var nativeWorker bool
	var backendMode bool
	var backendStart bool
	var serveMode bool
	var standalone bool

	flag.StringVar(&configPath, "config", "", "Path to JSON config file")
	flag.StringVar(&prompt, "prompt", "", "Prompt to run non-interactively")
	flag.StringVar(&workDir, "workdir", "", "Working directory for tool execution")
	flag.IntVar(&maxTurns, "max-turns", 0, "Maximum model/tool loop turns")
	flag.DurationVar(&timeout, "timeout", 0, "Maximum run duration (0 disables the timeout)")
	flag.StringVar(&modelOverride, "model", "", "Override model (name or ID from config)")
	flag.StringVar(&apiKeyOverride, "api-key", "", "Provider API key for this run (overrides config and environment)")
	flag.StringVar(&baseURLOverride, "base-url", "", "Provider API endpoint for this run (overrides config and environment)")
	flag.StringVar(&apiFormatOverride, "api-format", "", "Provider wire format for this run: anthropic, openai, or responses (overrides config)")
	flag.BoolVar(&showVersion, "version", false, "Print version and exit")
	flag.BoolVar(&acpMode, "acp", false, "Run as an Agent Client Protocol server on stdio")
	flag.BoolVar(&nativeWorker, "native-worker", false, "Internal: run one isolated llama.cpp generate/embed then exit")
	flag.BoolVar(&backendMode, "backend", false, "Internal: run singleton ACP backend")
	flag.BoolVar(&standalone, "standalone", false, "Run without the singleton backend")
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "Usage: solcode [flags] [serve | acp | backend start|status|memory|heap|stop|event SESSION NAME PROMPT]")
		flag.PrintDefaults()
	}
	flag.Parse()

	if addr := os.Getenv("SOLCODE_PPROF_ADDR"); addr != "" {
		listener, err := net.Listen("tcp", addr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "pprof listener: %v\n", err)
			os.Exit(1)
		}
		if !listener.Addr().(*net.TCPAddr).IP.IsLoopback() {
			_ = listener.Close()
			fmt.Fprintln(os.Stderr, "SOLCODE_PPROF_ADDR must bind to loopback")
			os.Exit(2)
		}
		go func() {
			if err := http.Serve(listener, nil); err != nil {
				fmt.Fprintf(os.Stderr, "pprof server: %v\n", err)
			}
		}()
	}

	if showVersion {
		fmt.Println(version)
		return
	}

	// Isolated CUDA worker: parent agent stays alive if this child hits 0xC0000005.
	if nativeWorker || yzma.RunningAsWorker() {
		os.Exit(yzma.RunNativeWorker(os.Stdin, os.Stdout))
	}

	if flag.NArg() > 0 && strings.EqualFold(flag.Arg(0), "backend") {
		command := "start"
		if flag.NArg() > 1 {
			command = strings.ToLower(strings.TrimSpace(flag.Arg(1)))
		}
		if command == "heap" || command == "memory" || command == "status" || command == "stop" || command == "event" {
			if err := runBackendCommand(command); err != nil {
				fmt.Fprintf(os.Stderr, "backend %s: %v\n", command, err)
				os.Exit(1)
			}
			return
		}
		if command == "start" {
			backendStart = true
		}
	}

	if !backendMode && !backendStart && !acpMode && flag.NArg() > 0 {
		switch strings.ToLower(strings.TrimSpace(flag.Arg(0))) {
		case "acp":
			acpMode = true
		case "serve":
			serveMode = true
		default:
			if prompt == "" {
				prompt = flag.Arg(0)
			}
		}
	}

	if serveMode && (prompt != "" || standalone || flag.NArg() != 1) {
		fmt.Fprintln(os.Stderr, "serve cannot be combined with --prompt, --standalone or extra arguments; place flags before serve")
		os.Exit(2)
	}
	cfg, err := config.LoadForStartup(context.Background(), configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load config: %v\n", err)
		os.Exit(1)
	}
	if workDir != "" {
		applyWorkDirOverride(&cfg, workDir)
	}
	overrides := providerOverrides{apiKey: apiKeyOverride, baseURL: baseURLOverride, apiFormat: apiFormatOverride}
	if overrides.set() {
		if err := applyProviderOverrides(&cfg, overrides); err != nil {
			fmt.Fprintf(os.Stderr, "provider override: %v\n", err)
			os.Exit(1)
		}
	}
	if modelOverride != "" && (standalone || backendMode || serveMode) {
		cfg.Model = modelOverride
		if err := cfg.Normalize(); err != nil {
			fmt.Fprintf(os.Stderr, "model override: %v\n", err)
			os.Exit(1)
		}
	}

	if serveMode {
		cfg.AgentServer.Enabled = true
		if maxTurns > 0 {
			cfg.MaxTurns = maxTurns
		}
	}
	if backendMode || serveMode {
		if err := runBackend(cfg, timeout, maxTurns); err != nil {
			fmt.Fprintf(os.Stderr, "run backend: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if backendStart {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		conn, startErr := singletonConnection(ctx, configPath, timeout, maxTurns, overrides)
		cancel()
		if startErr != nil {
			fmt.Fprintf(os.Stderr, "start backend: %v\n", startErr)
			os.Exit(1)
		}
		_ = conn.Close()
		fmt.Println("running")
		return
	}
	if acpMode && prompt != "" {
		fmt.Fprintln(os.Stderr, "--acp cannot be combined with --prompt")
		os.Exit(1)
	}
	if !standalone && acpMode {
		if err := runACPProxy(cfg, timeout, maxTurns, configPath, overrides); err != nil {
			fmt.Fprintf(os.Stderr, "run acp: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if !standalone && prompt != "" {
		if err := runBatchProxy(cfg, prompt, timeout, maxTurns, configPath, modelOverride, overrides); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	if acpMode {
		if err := runACP(cfg, timeout, maxTurns); err != nil {
			fmt.Fprintf(os.Stderr, "run acp: %v\n", err)
			os.Exit(1)
		}
		return
	}

	if prompt == "" {
		if err := runInteractiveACP(cfg, configPath, timeout, maxTurns, standalone, modelOverride, overrides); err != nil {
			fmt.Fprintf(os.Stderr, "interactive TUI: %v\n", err)
			os.Exit(1)
		}
		return
	}

	if err := runBatch(cfg, prompt, timeout, maxTurns); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// conversationContext creates a cancelable context. A non-positive timeout
// intentionally means no deadline, so long-running conversations continue
// until they finish or the user cancels them.
func conversationContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return context.WithCancel(context.Background())
	}
	return context.WithTimeout(context.Background(), timeout)
}

// applyProviderOverrides switches to the direct single-provider path for this
// run (--api-key/--base-url/--api-format) and preflights the endpoint so
// malformed URLs or missing credentials fail before startup.
func applyProviderOverrides(cfg *config.Config, overrides providerOverrides) error {
	cfg.SetCLIProviderOverride(overrides.apiKey, overrides.baseURL, overrides.apiFormat)
	if err := cfg.Normalize(); err != nil {
		return err
	}
	return cfg.ValidateModelRuntime()
}

func applyWorkDirOverride(cfg *config.Config, workDir string) {
	if cfg == nil || workDir == "" {
		return
	}
	previousWorkDir := cfg.WorkDir
	cfg.WorkDir = workDir
	if cfg.Session.Dir == config.DefaultSessionDir(previousWorkDir) {
		cfg.Session.Dir = config.DefaultSessionDir(cfg.WorkDir)
	}
	if cfg.Memory.Path == config.DefaultMemoryPath(previousWorkDir) {
		cfg.Memory.Path = config.DefaultMemoryPath(cfg.WorkDir)
	}
}

func newAppWithSessionFallback(cfg config.Config, opts ...app.Option) (*app.App, config.Config, error) {
	application, err := app.New(cfg, opts...)
	if err == nil && application.Sessions != nil {
		_, _, err = application.Sessions.LoadOrCreateAndAcquire(context.Background(), sessionID(cfg.Session.DefaultSession), cfg.WorkDir, cfg.Model)
	}
	if err == nil {
		return application, cfg, nil
	}
	if application != nil {
		_ = application.Close()
	}
	if !cfg.Session.Enabled || !cfg.Session.Persist || !strings.Contains(err.Error(), "already open") {
		return nil, cfg, err
	}
	cfg.Session.DefaultSession = "session-" + time.Now().Format("20060102-150405.000000000")
	application, retryErr := app.New(cfg, opts...)
	if retryErr == nil && application.Sessions != nil {
		_, _, retryErr = application.Sessions.LoadOrCreateAndAcquire(context.Background(), sessionID(cfg.Session.DefaultSession), cfg.WorkDir, cfg.Model)
	}
	if retryErr != nil {
		if application != nil {
			_ = application.Close()
		}
		return nil, cfg, fmt.Errorf("create fallback session %q: %w", cfg.Session.DefaultSession, retryErr)
	}
	return application, cfg, nil
}

func newACPServer(cfg config.Config, timeout time.Duration, maxTurns int) *acp.Server {
	return acp.NewServer(cfg, timeout, maxTurns, version, func(cfg config.Config, opts ...app.Option) (*app.App, config.Config, error) {
		return newAppWithSessionFallback(cfg, opts...)
	})
}

func runACP(cfg config.Config, timeout time.Duration, maxTurns int) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startServerMemoryManagement(ctx)
	return newACPServer(cfg, timeout, maxTurns).Serve(ctx, os.Stdin, os.Stdout)
}

// Run once per server process, independent of the number of ACP connections.
func startServerMemoryManagement(ctx context.Context) {
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(512 << 20)
	}
	go periodicGC(ctx)
}

func periodicGC(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// FreeOSMemory forces a GC and asks the OS to reclaim unused heap pages.
			debug.FreeOSMemory()
		}
	}
}

const backendIdleTimeout = 30 * time.Minute

// providerOverrides carries CLI --api-key/--base-url/--api-format so spawned
// backend processes apply the same direct-provider settings.
type providerOverrides struct {
	apiKey    string
	baseURL   string
	apiFormat string
}

func (o providerOverrides) set() bool {
	return o.apiKey != "" || o.baseURL != "" || o.apiFormat != ""
}

func (o providerOverrides) args() []string {
	var flags []string
	if o.apiKey != "" {
		flags = append(flags, "--api-key", o.apiKey)
	}
	if o.baseURL != "" {
		flags = append(flags, "--base-url", o.baseURL)
	}
	if o.apiFormat != "" {
		flags = append(flags, "--api-format", o.apiFormat)
	}
	return flags
}

func backendStartArgs(configPath string, timeout time.Duration, maxTurns int, overrides providerOverrides) []string {
	args := []string{"--backend", "--timeout", timeout.String(), "--max-turns", strconv.Itoa(maxTurns)}
	if configPath != "" {
		args = append(args, "--config", configPath)
	}
	args = append(args, overrides.args()...)
	return args
}

func singletonConnection(ctx context.Context, configPath string, timeout time.Duration, maxTurns int, overrides providerOverrides) (net.Conn, error) {
	path, err := singleton.DefaultPath()
	if err != nil {
		return nil, err
	}
	return singleton.Dial(ctx, path, func() error {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		cmd := exec.Command(exe, backendStartArgs(configPath, timeout, maxTurns, overrides)...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, nil, nil
		return cmd.Start()
	})
}

func runBackendCommand(command string) error {
	path, err := singleton.DefaultPath()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	switch command {
	case "heap":
		f, err := os.CreateTemp("", "solcode-heap-*.pprof")
		if err != nil {
			return err
		}
		err = singleton.HeapProfile(ctx, path, f)
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			os.Remove(f.Name())
			return err
		}
		fmt.Println(f.Name())
		return nil
	case "memory":
		stats, err := singleton.Memory(ctx, path)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(stats)
	case "status":
		if singleton.Status(ctx, path) {
			fmt.Println("running")
		} else {
			fmt.Println("stopped")
		}
		return nil
	case "event":
		if flag.NArg() != 5 {
			return fmt.Errorf("usage: solcode backend event SESSION NAME PROMPT")
		}
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		conn, err := singleton.Dial(ctx, path, nil)
		if err != nil {
			return err
		}
		client := acp.NewClient(conn, nil)
		defer client.Close()
		if err := client.Call(ctx, acp.MethodInitialize, acp.InitializeParams{ProtocolVersion: 1}, &acp.InitializeResult{}); err != nil {
			return err
		}
		var result struct {
			EventID string `json:"eventId"`
		}
		if err := client.Call(ctx, acp.MethodPostEvent, acp.PostEventParams{SessionID: flag.Arg(2), Cwd: cwd, Name: flag.Arg(3), Prompt: flag.Arg(4)}, &result); err != nil {
			return err
		}
		fmt.Println(result.EventID)
		return nil
	case "stop":
		return singleton.Stop(ctx, path)
	default:
		return fmt.Errorf("unknown backend command %q", command)
	}
}

func runBackend(cfg config.Config, timeout time.Duration, maxTurns int) error {
	path, err := singleton.DefaultPath()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	startServerMemoryManagement(ctx)
	idle := backendIdleTimeout
	if cfg.AgentServer.Enabled {
		idle = 0
	}
	var events *acp.EventBackend
	return singleton.ServeWithActivity(ctx, path, idle, func() bool { return events.Active() }, func(ctx context.Context, conn net.Conn) {
		server := newACPServer(cfg, timeout, maxTurns)
		server.UseEventBackend(events)
		_ = server.ServeConn(ctx, conn)
	}, func(ctx context.Context) (func(), error) {
		return startAgentHTTP(ctx, cfg, stop, os.Stderr)
	}, func(ctx context.Context) (func(), error) {
		events, err = acp.StartEventBackend(ctx, path+".events", cfg, timeout, maxTurns)
		if err != nil {
			return nil, err
		}
		return events.Close, nil
	})
}

func runACPProxy(cfg config.Config, timeout time.Duration, maxTurns int, configPath string, overrides providerOverrides) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn, err := singletonConnection(ctx, configPath, timeout, maxTurns, overrides)
	if err != nil {
		return err
	}
	defer conn.Close()
	go func() { _, _ = io.Copy(conn, os.Stdin); _ = conn.Close() }()
	_, outputErr := io.Copy(os.Stdout, conn)
	if outputErr != nil {
		return outputErr
	}
	return nil
}

func modelOptionValue(options []acp.SessionConfigOption, provider, model string) string {
	want := model
	if provider != "" {
		want = url.QueryEscape(provider) + "/" + url.QueryEscape(model)
	}
	for _, option := range options {
		if option.ID != "model" {
			continue
		}
		for _, choice := range option.Options {
			if choice.Value == want || (provider == "" && choice.Value == model) {
				return choice.Value
			}
		}
	}
	return ""
}

func runBatchProxy(cfg config.Config, prompt string, timeout time.Duration, maxTurns int, configPath, modelOverride string, overrides providerOverrides) error {
	ctx, cancel := conversationContext(timeout)
	defer cancel()
	conn, err := singletonConnection(ctx, configPath, timeout, maxTurns, overrides)
	if err != nil {
		return err
	}
	var output strings.Builder
	client := acp.NewClient(conn, func(method string, raw json.RawMessage) {
		if method != acp.MethodSessionUpdate {
			return
		}
		var update acp.SessionUpdateParams
		if json.Unmarshal(raw, &update) != nil || update.Update.Content == nil {
			return
		}
		if update.Update.SessionUpdate == "agent_message_chunk" {
			output.WriteString(update.Update.Content.Text)
		}
	})
	defer client.Close()
	if err := client.Call(ctx, acp.MethodInitialize, acp.InitializeParams{ProtocolVersion: 1}, &acp.InitializeResult{}); err != nil {
		return err
	}
	var created acp.SessionNewResult
	if err := client.Call(ctx, acp.MethodSessionNew, acp.SessionNewParams{Cwd: cfg.WorkDir}, &created); err != nil {
		return err
	}
	if modelOverride != "" {
		modelValue := modelOptionValue(created.ConfigOptions, cfg.Provider, modelOverride)
		if modelValue == "" {
			return fmt.Errorf("model %q is not available for provider %q in the running backend", modelOverride, cfg.Provider)
		}
		if err := client.Call(ctx, acp.MethodSessionSetConfigOption, acp.SessionSetConfigOptionParams{SessionID: created.SessionID, ConfigID: "model", Type: "select", Value: modelValue}, &acp.SessionSetConfigOptionResult{}); err != nil {
			return fmt.Errorf("select model %q: %w", modelOverride, err)
		}
	}
	var result acp.SessionPromptResult
	err = client.Call(ctx, acp.MethodSessionPrompt, acp.SessionPromptParams{SessionID: created.SessionID, Prompt: []acp.ContentBlock{{Type: "text", Text: prompt}}}, &result)
	if err != nil {
		return fmt.Errorf("run prompt: %w", err)
	}
	text := output.String()
	fmt.Print(text)
	if text != "" && text[len(text)-1] != '\n' {
		fmt.Println()
	}
	return nil
}

func runBatch(cfg config.Config, prompt string, timeout time.Duration, maxTurns int) error {
	application, cfg, err := newAppWithSessionFallback(cfg)
	if err != nil {
		return fmt.Errorf("create app: %w", err)
	}
	defer func() { _ = application.Close() }()

	ctx, cancel := conversationContext(timeout)
	defer cancel()

	result, err := application.RunPrompt(ctx, prompt, cfg.WorkDir, maxTurns)
	if err != nil {
		return fmt.Errorf("run prompt: %w", err)
	}
	if result.Error != "" {
		return fmt.Errorf("%s", result.Error)
	}
	fmt.Print(result.Output)
	if result.Output != "" && result.Output[len(result.Output)-1] != '\n' {
		fmt.Println()
	}
	return nil
}

func sessionID(value string) session.SessionID {
	return session.SessionID(value)
}
