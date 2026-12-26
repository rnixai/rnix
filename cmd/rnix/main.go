package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/goccy/go-yaml"
	rnix "github.com/rnixai/rnix"
	"github.com/rnixai/rnix/agents"
	rnixctx "github.com/rnixai/rnix/context"
	"github.com/rnixai/rnix/debug"
	"github.com/rnixai/rnix/drivers/cron"
	"github.com/rnixai/rnix/drivers/fs"
	intentdriver "github.com/rnixai/rnix/drivers/intent"
	"github.com/rnixai/rnix/drivers/llm"
	"github.com/rnixai/rnix/drivers/lsp"
	"github.com/rnixai/rnix/drivers/mcp"
	driversmemory "github.com/rnixai/rnix/drivers/memory"
	drivershell "github.com/rnixai/rnix/drivers/shell"
	driverskills "github.com/rnixai/rnix/drivers/skills"
	"github.com/rnixai/rnix/drivers/tasks"
	"github.com/rnixai/rnix/drivers/tty"
	"github.com/rnixai/rnix/drivers/web"
	"github.com/rnixai/rnix/intent"
	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/internal/dashboard/inspector"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/internal/ui"
	"github.com/rnixai/rnix/internal/xsync"
	"github.com/rnixai/rnix/ipc"
	"github.com/rnixai/rnix/kernel"
	kernelmemory "github.com/rnixai/rnix/kernel/memory"
	agentshell "github.com/rnixai/rnix/shell"
	"github.com/rnixai/rnix/skills"
	"github.com/rnixai/rnix/vfs"
	"github.com/spf13/cobra"
)

// Story 45.1 — Legacy package vars (`version`/`gitCommit`/`buildDate`) have
// been fully removed. Makefile ldflags now target ldVersion / ldGitCommit /
// ldBuildDate (see version.go). The hardcoded floor "0.0.0" lives inside
// buildVersionInfo() — no caller of versionString() ever observes empty or
// legacy values.

// versionString is defined in version.go (Story 45.1 — three-source fallback).

// Global flags
var (
	flagJSON             bool
	flagVerbose          bool
	flagQuiet            bool
	flagUUID             bool
	flagAll              bool
	flagModel            string
	flagMaxSteps         int
	flagAgent            string
	flagProvider         string
	flagFallbackModel    string
	flagFallbackProvider string
	flagReasoningEffort  string
	flagTools            string
	flagIntent           string
	flagParentPID        uint64

	// strace --raw 模式（Story 56.4 · CAP-3 路①）
	flagStraceRaw  bool
	flagStraceStep int
	flagStraceUUID string
)

// exitCode is set by runRoot and read by main() to determine the process exit code.
var exitCode int

// forceExitFunc is called on double-SIGINT for force exit. Package-level variable for test injection.
var forceExitFunc = os.Exit

// JSONResponse is the standard JSON output wrapper.
type JSONResponse struct {
	OK    bool `json:"ok"`
	Data  any  `json:"data,omitempty"`
	Error any  `json:"error,omitempty"`
}

// printJSONData prints data as a successful JSON response.
func printJSONData(w io.Writer, data any) error {
	out, err := json.Marshal(JSONResponse{OK: true, Data: data})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, string(out))
	return err
}

// jsonSuccessData holds success response fields.
type jsonSuccessData struct {
	PID        types.PID `json:"pid"`
	Result     string    `json:"result"`
	TokensUsed int       `json:"tokens_used"`
	ElapsedMs  int64     `json:"elapsed_ms"`
	ExitCode   int       `json:"exit_code"`
}

// jsonErrorData holds error response fields.
type jsonErrorData struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Syscall string `json:"syscall,omitempty"`
	Device  string `json:"device,omitempty"`
	// Set when the agent is only suspended (code SUSPENDED) and can be resumed.
	PID  types.PID `json:"pid,omitempty"`
	UUID string    `json:"uuid,omitempty"`
}

// cliCallbacks implements kernel.KernelCallbacks, forwarding events to the ProgressReporter.
type cliCallbacks struct {
	progress *ui.ProgressReporter
}

func (c *cliCallbacks) OnSpawn(pid types.PID, intent, provider, model, procUUID string) {
	uuidShort := ui.ShortUUID(procUUID)
	if provider != "" && model != "" {
		c.progress.KernelMessage("spawning PID %d (uuid: %s, %s/%s)...", pid, uuidShort, provider, model)
	} else if provider != "" {
		c.progress.KernelMessage("spawning PID %d (uuid: %s, %s)...", pid, uuidShort, provider)
	} else {
		c.progress.KernelMessage("spawning PID %d (uuid: %s)...", pid, uuidShort)
	}
}

func (c *cliCallbacks) OnStep(pid types.PID, step, total int) {
	c.progress.AgentStep(pid, step, total)
}

func (c *cliCallbacks) OnStepComplete(pid types.PID, step int, action string, summary string, hasError bool, durationMs float64) {
	c.progress.AgentStepComplete(pid, step, action, summary)
}

func (c *cliCallbacks) OnComplete(pid types.PID, result string, exit kernel.ExitStatus) {
	// Output handled by main flow after Done channel
}

func (c *cliCallbacks) OnError(pid types.PID, err error) {
	// Output handled by main flow after Done channel
}

func (c *cliCallbacks) OnAskUser(pid types.PID, requestID string, questions []byte) ([]byte, error) {
	// Not used in embedded mode — /dev/tty requires daemon mode with IPC
	return nil, fmt.Errorf("ask_user not supported in embedded mode")
}

// OnThinking 转发 LLM 长思考增量(Story 60.1 AC2,daemon-less/直跑路径),由
// ProgressReporter.AgentThinking 做节流 + 渲染 + Mode 守卫。
func (c *cliCallbacks) OnThinking(pid types.PID, step int, text string) {
	c.progress.AgentThinking(pid, step, text)
}

func (c *cliCallbacks) OnStemDiff(pid types.PID, matches []kernel.StemMatchResult, selected []string, fromMemory bool) {
	if fromMemory {
		c.progress.StemMessage("memory recall: [%s]", strings.Join(selected, ", "))
		return
	}
	if len(matches) > 0 {
		var parts []string
		for _, m := range matches {
			parts = append(parts, fmt.Sprintf("%s (%.2f)", m.Name, m.Score))
		}
		c.progress.StemMessage("intent match: %s", strings.Join(parts, ", "))
	}
	if len(selected) > 0 {
		c.progress.StemMessage("selected: [%s]", strings.Join(selected, ", "))
	}
}

// extractAskUserPID resolves the PID from the per-process ctx that VFS passes
// to /dev/tty Write. Returns a descriptive error when ctx lacks the kernel PID
// key — surfacing a clear "kernel bug" signal to operators and an actionable
// "unavailable" status to the LLM, instead of leaking the IPC-layer
// "cannot send to PID 0" string. Kept as a top-level helper so the guard is
// testable without standing up the full daemon + IPC server.
func extractAskUserPID(ctx context.Context) (types.PID, error) {
	pid := kernel.PIDFromContext(ctx)
	if pid == 0 {
		// Operator-side diagnostics live in daemon logs (callers may log the
		// returned error). Keep the LLM-facing wording short and neutral so
		// the model treats AskUserQuestion as situationally unavailable
		// without inferring "kernel bug" or "PID 0" implementation details.
		return 0, fmt.Errorf("AskUserQuestion unavailable: no process context")
	}
	return pid, nil
}

var rootCmd = &cobra.Command{
	Use:   "rnix [command]",
	Short: "Rnix — Agent OS for AI agents",
	Long:  "Rnix is an operating system for AI agents.\n\nUse -i flag to spawn an agent with an intent.",
	Example: `  rnix -i "analyze ./README.md"
  rnix -i "refactor error handling in main.go"
  rnix version
  rnix -i "analyze project structure" --json`,
	Args: rejectPositionalArgs,
	RunE: runRoot,
}

var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Show version and dependencies",
	Run:   runVersion,
}

var straceCmd = &cobra.Command{
	Use:   "strace <pid>",
	Short: "Trace syscalls of an agent process in real-time",
	Long:  "Attach to a running agent process and stream its syscall events in real-time.\nFor a finished process, show the events recorded while it ran.\n\nPress Ctrl+C to detach without affecting the traced process.",
	Example: `  rnix strace 1              Trace PID 1 (default mode)
  rnix strace 1 --verbose    Show full syscall details
  rnix strace 1 --json       Output as JSON stream`,
	Args: cobra.ExactArgs(1),
	RunE: runStrace,
}

var psCmd = &cobra.Command{
	Use:   "ps",
	Short: "List active processes",
	Long:  "Display a table of all agent processes with their status, skills, tokens, and elapsed time.",
	Example: `  rnix ps              # Show process table
  rnix ps --json       # JSON output for scripting
  rnix ps --quiet      # PIDs only (one per line)
  rnix ps --verbose    # Full details including PPID and intent`,
	Args: cobra.NoArgs,
	RunE: runPs,
}

var killCmd = &cobra.Command{
	Use:   "kill <pid>",
	Short: "Terminate an agent process",
	Args:  cobra.ExactArgs(1),
	RunE:  runKill,
}

var daemonCmd = &cobra.Command{
	Use:   "daemon",
	Short: "Manage the rnix background daemon",
	RunE:  runDaemon,
}

var daemonStopCmd = &cobra.Command{
	Use:   "stop",
	Short: "Stop the running daemon",
	RunE:  runDaemonStop,
}

var daemonStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show daemon status",
	RunE:  runDaemonStatus,
}

var daemonStartCmd = &cobra.Command{
	Use:   "start",
	Short: "Start the daemon if not already running",
	RunE:  runDaemonStart,
}

var flagDaemonInternal bool

func runVersion(cmd *cobra.Command, args []string) {
	w := cmd.OutOrStdout()

	v, c, d, dirty := buildVersionInfo()

	if flagJSON {
		data := map[string]any{
			"version":    v,
			"git_commit": c,
			"build_date": d,
			"dirty":      dirty,
		}
		resp := JSONResponse{OK: true, Data: data}
		out, _ := json.Marshal(resp)
		fmt.Fprintln(w, string(out))
		return
	}

	// Story 45.1: SemVer values often arrive prefixed with "v" (e.g. git
	// describe → "v0.8.0", BuildInfo pseudo-version → "v0.0.0-..."). Avoid
	// emitting "rnix vv0.8.0" when the prefix is already present.
	display := defaultIfEmpty(v, "0.0.0")
	if strings.HasPrefix(display, "v") {
		fmt.Fprintf(w, "rnix %s\n", display)
	} else {
		fmt.Fprintf(w, "rnix v%s\n", display)
	}
	if c != "" {
		fmt.Fprintf(w, "commit:  %s\n", c)
	}
	if d != "" {
		fmt.Fprintf(w, "built:   %s\n", d)
	}
}

func init() {
	rootCmd.SilenceUsage = true
	rootCmd.PersistentFlags().BoolVar(&flagJSON, "json", false, "Output in JSON format")
	rootCmd.PersistentFlags().BoolVarP(&flagVerbose, "verbose", "v", false, "Verbose output")
	rootCmd.PersistentFlags().BoolVarP(&flagQuiet, "quiet", "q", false, "Quiet output")
	rootCmd.PersistentFlags().StringVarP(&flagModel, "model", "m", "", "LLM model to use (e.g. sonnet, opus, haiku)")
	rootCmd.PersistentFlags().StringVar(&flagProvider, "provider", "", "LLM provider override (see providers.yaml)")
	rootCmd.PersistentFlags().StringVar(&flagFallbackModel, "fallback-model", "", "Override agent fallback model (empty = use agent manifest, auto-disabled when --provider crosses provider boundary)")
	rootCmd.PersistentFlags().StringVar(&flagFallbackProvider, "fallback-provider", "", "Override agent fallback provider (empty = same as primary)")
	rootCmd.PersistentFlags().StringVar(&flagReasoningEffort, "reasoning-effort", "", "Per-spawn reasoning effort override (passthrough: e.g. low/medium/high/xhigh for OpenAI·CLI, low/medium/high/max for Anthropic, HIGH/LOW for Gemini; empty = provider default)")
	rootCmd.Flags().IntVar(&flagMaxSteps, "max-steps", 0, "Max reasoning steps (0 = infinite, default 0)")
	rootCmd.Flags().StringVar(&flagAgent, "agent", "", "Agent definition to use (e.g., code-analyst)")
	rootCmd.Flags().StringVar(&flagTools, "tools", "", "Comma-separated names of the only tools the agent may use (e.g. Read,Grep)")
	rootCmd.Flags().StringVarP(&flagIntent, "intent", "i", "", "Intent string to spawn an agent")
	rootCmd.Flags().Uint64Var(&flagParentPID, "parent", 0, "Attach spawned process under this parent PID (defaults to $RNIX_PARENT_PID when set)")
	rootCmd.Flags().Bool("version", false, "Show version information")
	rootCmd.Flags().Bool("dashboard", false, "Open dashboard after spawning agent")
	daemonCmd.Flags().BoolVar(&flagDaemonInternal, "internal", false, "Internal flag (not for user use)")
	_ = daemonCmd.Flags().MarkHidden("internal")
	daemonCmd.AddCommand(daemonStopCmd)
	daemonCmd.AddCommand(daemonStatusCmd)
	daemonCmd.AddCommand(daemonStartCmd)
	rootCmd.AddCommand(versionCmd)
	rootCmd.AddCommand(straceCmd)
	straceCmd.Flags().BoolVar(&flagStraceRaw, "raw", false, "Query persisted raw LLM request/response records for a finished process")
	straceCmd.Flags().IntVar(&flagStraceStep, "step", 0, "Restrict --raw query to a single step (0 = all steps)")
	straceCmd.Flags().StringVar(&flagStraceUUID, "uuid", "", "Override PID resolution with an explicit process UUID (--raw mode, locates reaped processes)")
	psCmd.Flags().BoolVar(&flagUUID, "uuid", false, "Show UUID column in process table")
	psCmd.Flags().BoolVarP(&flagAll, "all", "a", false, "Show all processes including completed")
	rootCmd.AddCommand(psCmd)
	rootCmd.AddCommand(killCmd)
	rootCmd.AddCommand(suspendCmd)
	rootCmd.AddCommand(resumeCmd)
	rootCmd.AddCommand(heartbeatCmd)
	rootCmd.AddCommand(daemonCmd)
	rootCmd.AddCommand(composeCmd)
	rootCmd.AddCommand(skillCmd)
	rootCmd.AddCommand(topCmd)
	rootCmd.AddCommand(logCmd)
	rootCmd.AddCommand(gdbCmd)
	dashboardCmd.Flags().String("load", "", "Load a recording for offline replay (path or record-id)")
	dashboardCmd.Flags().Int("pid", 0, "Focus on a specific process PID at startup")
	dashboardCmd.Flags().Bool("follow", false, "Always select the most active process (toggle with A)")
	dashboardCmd.MarkFlagsMutuallyExclusive("load", "follow")
	dashboardCmd.MarkFlagsMutuallyExclusive("pid", "follow")
	rootCmd.AddCommand(dashboardCmd)
	rootCmd.AddCommand(applyCmd)
	rootCmd.AddCommand(intentCmd)
	rootCmd.AddCommand(serveCmd)
	rootCmd.AddCommand(initCmd)
	rootCmd.AddCommand(mcpCmd)
	rootCmd.AddCommand(checkCmd)
	rootCmd.AddCommand(configCmd)
	waitCmd.Flags().StringVar(&flagWaitTimeout, "timeout", "", "Bound the wait (e.g. 30s, 2m); exits 124 on expiry. Must be positive; omit to wait forever")
	rootCmd.AddCommand(waitCmd)
}

// levenshtein computes the standard Levenshtein distance between two strings
// using a dynamic programming approach (insert/delete/replace, no transposition).
func levenshtein(a, b string) int {
	la, lb := len(a), len(b)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}

	prev := make([]int, lb+1)
	curr := make([]int, lb+1)
	for j := range prev {
		prev[j] = j
	}

	for i := 1; i <= la; i++ {
		curr[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			ins := curr[j-1] + 1
			del := prev[j] + 1
			sub := prev[j-1] + cost
			curr[j] = min(ins, min(del, sub))
		}
		prev, curr = curr, prev
	}
	return prev[lb]
}

// suggestCommand performs fuzzy matching against all registered subcommands (including hidden).
// Priority: exact match > prefix match > Levenshtein match (skipped for len(input) <= 3).
func suggestCommand(cmd *cobra.Command, input string) string {
	var prefixCandidate string
	var levCandidate string
	var levBest int

	for _, sub := range cmd.Commands() {
		name := sub.Name()

		// Exact match: return immediately
		if input == name {
			return name
		}

		// Prefix match: record the first hit (alphabetical order from cmd.Commands())
		if prefixCandidate == "" && strings.HasPrefix(name, input) {
			prefixCandidate = name
		}

		// Levenshtein match: only for longer inputs
		if len(input) > 3 {
			d := levenshtein(input, name)
			if d <= 2 && (levCandidate == "" || d < levBest) {
				levCandidate = name
				levBest = d
			}
		}
	}

	if prefixCandidate != "" {
		return prefixCandidate
	}
	return levCandidate
}

// rejectPositionalArgs is a custom cobra.Args validator that rejects all positional arguments
// with a helpful error message, optionally suggesting the closest subcommand.
func rejectPositionalArgs(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}

	display := strings.Join(args, " ")
	suggestion := suggestCommand(cmd, args[0])

	if suggestion != "" {
		return fmt.Errorf("unknown command %q, did you mean %q?\n\n  Usage: rnix -i <intent>\n  Run 'rnix --help' for available commands.", display, suggestion) //nolint:staticcheck // user-facing CLI message requires newlines and punctuation
	}
	return fmt.Errorf("unknown command %q\n\n  Usage: rnix -i <intent>\n  Run 'rnix --help' for available commands.", display) //nolint:staticcheck // user-facing CLI message requires newlines and punctuation
}

func resolveParentPIDForSpawn(flagValue uint64, lookupEnv func(string) (string, bool)) types.PID {
	parentPID := flagValue
	if parentPID == 0 {
		if v, ok := lookupEnv("RNIX_PARENT_PID"); ok && v != "" {
			if p, err := strconv.ParseUint(v, 10, 64); err == nil {
				parentPID = p
			}
		}
	}
	return types.PID(parentPID)
}

func resolveOutputMode() ui.OutputMode {
	if flagJSON {
		return ui.ModeJSON
	}
	if flagQuiet {
		return ui.ModeQuiet
	}
	if flagVerbose {
		return ui.ModeVerbose
	}
	return ui.ModeDefault
}

// isPipelineSyntax returns true if intent looks like a pipeline: contains '|' with
// 'spawn' keyword on at least two sides of the pipe character.
func isPipelineSyntax(intent string) bool {
	if !strings.Contains(intent, "|") {
		return false
	}
	parts := strings.Split(intent, "|")
	spawnCount := 0
	for _, part := range parts {
		trimmed := strings.TrimSpace(strings.ToLower(part))
		if strings.HasPrefix(trimmed, "spawn") &&
			(len(trimmed) == 5 || trimmed[5] == ' ' || trimmed[5] == '\t' || trimmed[5] == '"' || trimmed[5] == '\'') {
			spawnCount++
		}
	}
	return spawnCount >= 2
}

// isScriptSyntax returns true if intent is a multi-line script, a single-line export,
// or a spawn with an on-error handler (single-line on-error needs script execution path).
func isScriptSyntax(intent string) bool {
	if strings.Contains(intent, "\n") {
		return agentshell.LooksLikeScript(intent)
	}
	if !agentshell.LooksLikeStatement(intent) {
		return false
	}
	if fields := strings.Fields(strings.ToLower(intent)); fields[0] == "export" {
		return true
	}
	_, _, hasOnError := agentshell.SplitOnError(intent)
	return hasOnError
}

// containsVarRef returns true if intent contains a $VAR reference.
func containsVarRef(intent string) bool {
	for i := 0; i < len(intent); i++ {
		if intent[i] == '\\' && i+1 < len(intent) && intent[i+1] == '$' {
			i++
			continue
		}
		if intent[i] == '$' && i+1 < len(intent) && (isVarStartByte(intent[i+1]) || intent[i+1] == '{') {
			return true
		}
	}
	return false
}

func isVarStartByte(c byte) bool {
	return c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

func runRoot(cmd *cobra.Command, args []string) error {
	if show, _ := cmd.Flags().GetBool("version"); show {
		runVersion(cmd, args)
		return nil
	}
	if flagIntent == "" {
		return cmd.Help()
	}

	intent := flagIntent
	mode := resolveOutputMode()

	renderer := ui.NewRenderer(os.Stdout, mode)
	ui.InitStyles(renderer.Profile)
	progress := ui.NewProgressReporter(renderer)

	start := time.Now()

	// Story 48.4 — spawn preflight for playwright-demo agent.
	// Bypassed for every other agent name so existing spawn flows are zero-impact.
	if flagAgent == "playwright-demo" {
		if !runSpawnPreflight(cmd, flagAgent) {
			return nil
		}
	}

	// Discover project directory (CLI-side, passed to daemon via IPC)
	projectDir := spawnDir()

	client, err := ipc.EnsureDaemon()
	if err != nil {
		outputError(renderer, mode, "daemon", err.Error(), "daemon failed to start", "check that rnix is installed correctly")
		exitCode = 1
		return nil
	}
	defer client.Close()

	// RNIX_FEATURE_PROFILE only takes effect at daemon startup; warn when a
	// CLI-side override is being silently ignored by an already-running daemon.
	checkFeatureProfileEnv(client)

	if isScriptSyntax(intent) {
		runScript(renderer, mode, progress, client, intent, start, projectDir)
		return nil
	}

	if isPipelineSyntax(intent) {
		runPipeline(renderer, mode, progress, client, intent, start, projectDir)
		return nil
	}

	// Single-line $VAR expansion from OS environment
	if !strings.Contains(intent, "\n") && containsVarRef(intent) {
		env := agentshell.NewEnvironmentFromOS()
		intent = env.ExpandDefined(intent)
	}

	var tools []string
	if cmd.Flags().Changed("tools") {
		var toolsErr error
		if tools, toolsErr = agentshell.ParseTools(flagTools); toolsErr != nil {
			return toolsErr
		}
	}

	req := ipc.SpawnRequest{
		Tools:            tools,
		Intent:           intent,
		Agent:            flagAgent,
		Model:            flagModel,
		Provider:         flagProvider,
		FallbackModel:    flagFallbackModel,
		FallbackProvider: flagFallbackProvider,
		ReasoningEffort:  flagReasoningEffort,
		MaxSteps:         flagMaxSteps,
		ParentPID:        resolveParentPIDForSpawn(flagParentPID, os.LookupEnv),
		ProjectDir:       projectDir,
		RnixEnv:          os.Getenv("RNIX_ENV"),
	}

	dashboardFlag, _ := cmd.Flags().GetBool("dashboard")
	if dashboardFlag {
		pid, spawnErr := client.SpawnDetached(req)
		client.Close()
		if spawnErr != nil {
			outputError(renderer, mode, "/dev/llm", spawnErr.Error(), "agent failed to start", spawnHint(spawnErr.Error()))
			exitCode = 1
			return nil
		}
		progress.KernelMessage("spawned PID %d, launching dashboard...", pid)
		exe, _ := os.Executable()
		return syscall.Exec(exe, []string{"rnix", "dashboard", fmt.Sprintf("--pid=%d", pid)}, os.Environ())
	}

	interrupter := newProcessInterrupter(ipc.SocketPath())
	// 强退绕过所有常规输出路径,先闭合动效行,否则 shell 提示符会画在
	// 「thinking..」后面。首次 SIGINT 无需处理——KernelMessage 已经过 emitLine 清行。
	defer watchInterrupts(func() {
		progress.KernelMessage("interrupted (SIGINT)")
		interrupter.Interrupt()
	}, progress.Finish)()

	var spawnProvider, spawnModel, spawnEffort, spawnUUID string
	pid, final, spawnErr := client.SpawnAndWatch(req, func(ev ipc.StreamEvent) {
		switch ev.Type {
		case ipc.StreamAskUser:
			// 提问要独占终端并读 stdin,先闭合动效行:否则提问文本会接在动效帧后,
			// 且此后任一次清行会擦掉用户的问答内容而非残留的动效行。
			progress.Finish()
			handleAskUserEvent(ev.Payload, ipc.SocketPath())
			return
		case ipc.StreamProgress:
			// fall through to progress handling below
		default:
			return
		}

		var pp ipc.ProgressPayload
		if err := json.Unmarshal(ev.Payload, &pp); err != nil {
			return
		}
		switch pp.Event {
		case "spawn":
			interrupter.Track(pp.PID)
			spawnUUID = pp.UUID
			spawnProvider = pp.Provider
			spawnModel = pp.Model
			spawnEffort = pp.ReasoningEffort
			uuidShort := ui.ShortUUID(pp.UUID)
			effortSuffix := ""
			if pp.ReasoningEffort != "" {
				effortSuffix = ", effort: " + pp.ReasoningEffort
			}
			if pp.Provider != "" && pp.Model != "" {
				progress.KernelMessage("spawning PID %d (uuid: %s, %s/%s%s)...", pp.PID, uuidShort, pp.Provider, pp.Model, effortSuffix)
			} else if pp.Provider != "" {
				progress.KernelMessage("spawning PID %d (uuid: %s, %s%s)...", pp.PID, uuidShort, pp.Provider, effortSuffix)
			} else {
				progress.KernelMessage("spawning PID %d (uuid: %s)...", pp.PID, uuidShort)
			}
			// Story 66.4: surface a spawn-time fallback resolve failure to the
			// user (previously it only ever reached daemon stderr).
			if pp.Warning != "" {
				progress.KernelMessage("warning: %s", pp.Warning)
			}
		case "step":
			progress.AgentStep(pp.PID, pp.Step, pp.Total)
		case "thinking":
			// Story 60.1 AC2/AC3: 长思考阶段实时反馈。ProgressReporter 负责节流
			// 与 Mode 守卫(ModeQuiet/ModeJSON 不打非结构化思考文本)。
			progress.AgentThinking(pp.PID, pp.Step, pp.ThinkingText)
		case "step_complete":
			if mode == ui.ModeJSON {
				jsonLine, _ := json.Marshal(pp)
				fmt.Fprintf(os.Stdout, "%s\n", jsonLine)
			} else {
				progress.AgentStepComplete(pp.PID, pp.Step, pp.Action, pp.Summary)
			}
		case "stem_diff":
			if pp.FromMemory {
				progress.StemMessage("memory recall: [%s]", strings.Join(pp.StemSelected, ", "))
			} else {
				if len(pp.StemMatches) > 0 {
					var parts []string
					for _, m := range pp.StemMatches {
						parts = append(parts, fmt.Sprintf("%s (%.2f)", m.Name, m.Score))
					}
					progress.StemMessage("intent match: %s", strings.Join(parts, ", "))
				}
				if len(pp.StemSelected) > 0 {
					progress.StemMessage("selected: [%s]", strings.Join(pp.StemSelected, ", "))
				}
			}
		case "error":
			// handled in final
		}
	})

	// 闭合可能仍未终止的 thinking 动效行。其后的 outputError / outputSuccess /
	// RenderSummary 都绕过 ProgressReporter 直写 stdout,不显式收尾会让结果框与
	// 动效帧粘在同一物理行。此处是所有终态分支的共同汇聚点,故单点收尾即可。
	progress.Finish()

	if errors.Is(spawnErr, ipc.ErrStreamInterrupted) {
		outputError(renderer, mode, "/dev/llm", spawnErr.Error(), "the result of the agent is unknown",
			fmt.Sprintf("check 'rnix ps -a', continue it with 'rnix resume %s'", spawnUUID))
		exitCode = 1
		return nil
	}
	if spawnErr != nil {
		outputError(renderer, mode, "/dev/llm", spawnErr.Error(), "agent failed to start", spawnHint(spawnErr.Error()))
		exitCode = 1
		return nil
	}

	elapsed := time.Since(start)

	if final != nil && final.ExitCode == 0 {
		outputSuccess(renderer, mode, pid, final.Result, final.TokensUsed, elapsed, spawnProvider, spawnModel, spawnEffort)
	} else {
		reason := "unknown error"
		if final != nil {
			reason = final.ExitReason
			if final.ErrorMessage != "" {
				reason = final.ErrorMessage
			}
		}
		code := 1
		if final != nil && (final.ExitCode == kernel.ExitSuspended || final.ExitCode == kernel.ExitContextFull) {
			// Not a failure: the work done so far is kept.
			code = final.ExitCode
			outputSuspended(renderer, mode, pid, spawnUUID, reason)
		} else {
			outputError(renderer, mode, "/dev/llm", reason, "agent execution failed", "check intent description or retry")
		}
		tokensUsed := 0
		if final != nil {
			tokensUsed = final.TokensUsed
		}
		ui.RenderSummary(renderer, pid, code, tokensUsed, elapsed, spawnProvider, spawnModel, spawnEffort)
		exitCode = 1
	}

	return nil
}

func runPipeline(renderer *ui.Renderer, mode ui.OutputMode, progress *ui.ProgressReporter, client *ipc.Client, intent string, start time.Time, projectDir string) {
	pipeline, err := agentshell.ParsePipeline(intent)
	if err != nil {
		outputError(renderer, mode, "shell/parser", err.Error(), "pipeline syntax parse failed", "check syntax: spawn \"A\" | spawn \"B\"")
		exitCode = 1
		return
	}

	if len(pipeline.Commands) > agentshell.MaxRecommendedStages {
		progress.KernelMessage("warning: pipeline has %d stages (recommended ≤ %d)", len(pipeline.Commands), agentshell.MaxRecommendedStages)
	}

	req := ipc.SpawnPipelineRequest{
		Commands:   make([]ipc.SpawnPipelineCommand, len(pipeline.Commands)),
		ProjectDir: projectDir,
		RnixEnv:    os.Getenv("RNIX_ENV"),
	}
	for i, cmd := range pipeline.Commands {
		if cmd.Tools == "" {
			cmd.Tools = flagTools
		}
		var tools []string
		if cmd.Tools != "" {
			if tools, err = agentshell.ParseTools(cmd.Tools); err != nil {
				outputError(renderer, mode, "shell/parser", err.Error(), "pipeline syntax parse failed", "name at least one tool, e.g. --tools=Read,Grep")
				exitCode = 1
				return
			}
		}
		req.Commands[i] = ipc.SpawnPipelineCommand{
			Tools:            tools,
			Intent:           cmd.Intent,
			Agent:            cmd.Agent,
			Model:            cmd.Model,
			Provider:         cmd.Provider,
			FallbackProvider: cmd.FallbackProvider,
			FallbackModel:    cmd.FallbackModel,
			ReasoningEffort:  cmd.ReasoningEffort,
		}
	}

	defer watchInterrupts(func() {
		progress.KernelMessage("pipeline interrupted (SIGINT)")
		client.Close() // the daemon stops the pipeline when the connection closes
	}, nil)()

	pipeResp, pipeErr := client.SpawnPipelineAndWatch(req, func(ev ipc.StreamEvent) {
		if ev.Type != ipc.StreamProgress {
			return
		}
		var pp ipc.ProgressPayload
		if err := json.Unmarshal(ev.Payload, &pp); err != nil {
			return
		}
		if pp.Event == "pipeline_stage" {
			progress.KernelMessage("pipeline stage %d/%d...", pp.Step, pp.Total)
		}
	})

	if pipeErr != nil {
		outputError(renderer, mode, "shell/pipe", pipeErr.Error(), "pipeline execution failed", "check pipeline commands or retry")
		exitCode = 1
		return
	}

	elapsed := time.Since(start)

	if pipeResp == nil || len(pipeResp.Stages) == 0 {
		outputError(renderer, mode, "shell/pipe", "no pipeline result", "pipeline returned empty result", "check pipeline commands")
		exitCode = 1
		return
	}

	lastStage := pipeResp.Stages[len(pipeResp.Stages)-1]

	if mode == ui.ModeJSON {
		outputPipelineJSON(renderer, pipeResp, elapsed)
		if lastStage.ExitCode != 0 {
			exitCode = 1
		}
		return
	}

	if lastStage.ExitCode != 0 {
		failIdx := len(pipeResp.Stages)
		total := len(pipeline.Commands)
		outputError(renderer, mode, "shell/pipe",
			fmt.Sprintf("stage %d/%d failed (exit %d): %s", failIdx, total, lastStage.ExitCode, lastStage.Intent),
			"pipeline execution interrupted", "check the failed stage intent")
		totalTokens := 0
		for _, s := range pipeResp.Stages {
			totalTokens += s.TokensUsed
		}
		ui.RenderSummary(renderer, lastStage.PID, lastStage.ExitCode, totalTokens, elapsed, "", "", "")
		exitCode = 1
		return
	}

	totalTokens := 0
	for _, s := range pipeResp.Stages {
		totalTokens += s.TokensUsed
	}
	outputSuccess(renderer, mode, lastStage.PID, lastStage.Result, totalTokens, elapsed, "", "", "")
}

func runScript(renderer *ui.Renderer, mode ui.OutputMode, progress *ui.ProgressReporter, client *ipc.Client, intent string, start time.Time, projectDir string) {
	req := ipc.ExecScriptRequest{
		Script:     intent,
		Env:        agentshell.NewEnvironmentFromOS().All(),
		ProjectDir: projectDir,
		RnixEnv:    os.Getenv("RNIX_ENV"),
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	scriptDone := make(chan struct{})
	go func() {
		select {
		case <-sigCh:
			progress.KernelMessage("script interrupted (SIGINT)")
			client.Close()
			select {
			case <-sigCh:
				forceExitFunc(130)
			case <-time.After(2 * time.Second):
			}
		case <-scriptDone:
		}
	}()

	scriptResp, scriptErr := client.ExecScriptAndWatch(req, func(ev ipc.StreamEvent) {
		if ev.Type != ipc.StreamProgress {
			return
		}
		var pp ipc.ProgressPayload
		if err := json.Unmarshal(ev.Payload, &pp); err != nil {
			return
		}
		if pp.Event == "script_step" {
			if pp.Total > 0 {
				if pp.Intent != "" {
					progress.KernelMessage("script step %d/%d: %s", pp.Step, pp.Total, pp.Intent)
				} else {
					progress.KernelMessage("script step %d/%d...", pp.Step, pp.Total)
				}
			} else {
				if pp.Intent != "" {
					progress.KernelMessage("script step %d: %s", pp.Step, pp.Intent)
				} else {
					progress.KernelMessage("script step %d...", pp.Step)
				}
			}
		}
	})
	close(scriptDone)

	if scriptErr != nil {
		outputError(renderer, mode, "shell/script", scriptErr.Error(), "script execution failed", "check script syntax or retry")
		exitCode = 1
		return
	}

	elapsed := time.Since(start)

	if scriptResp == nil {
		outputError(renderer, mode, "shell/script", "no script result", "script returned empty result", "check script content")
		exitCode = 1
		return
	}

	if scriptResp.LastExitCode == 0 {
		outputSuccess(renderer, mode, 0, scriptResp.LastResult, scriptResp.TotalTokens, elapsed, "", "", "")
	} else {
		outputError(renderer, mode, "shell/script",
			fmt.Sprintf("script failed (exit %d)", scriptResp.LastExitCode),
			"script execution interrupted", "check spawn commands in script")
		ui.RenderSummary(renderer, 0, scriptResp.LastExitCode, scriptResp.TotalTokens, elapsed, "", "", "")
		exitCode = 1
	}
}

// jsonPipelineData holds pipeline JSON output fields.
type jsonPipelineData struct {
	Stages      []jsonPipelineStage `json:"stages"`
	TotalTokens int                 `json:"total_tokens"`
	ElapsedMs   int64               `json:"elapsed_ms"`
}

type jsonPipelineStage struct {
	PID        types.PID `json:"pid"`
	Intent     string    `json:"intent"`
	Result     string    `json:"result"`
	ExitCode   int       `json:"exit_code"`
	TokensUsed int       `json:"tokens_used"`
	ElapsedMs  int64     `json:"elapsed_ms"`
}

func outputPipelineJSON(renderer *ui.Renderer, resp *ipc.SpawnPipelineResponse, elapsed time.Duration) {
	stages := make([]jsonPipelineStage, len(resp.Stages))
	totalTokens := 0
	for i, s := range resp.Stages {
		stages[i] = jsonPipelineStage{
			PID:        s.PID,
			Intent:     s.Intent,
			Result:     s.Result,
			ExitCode:   s.ExitCode,
			TokensUsed: s.TokensUsed,
			ElapsedMs:  s.ElapsedMs,
		}
		totalTokens += s.TokensUsed
	}

	lastStage := resp.Stages[len(resp.Stages)-1]
	resp2 := JSONResponse{
		OK: lastStage.ExitCode == 0,
		Data: jsonPipelineData{
			Stages:      stages,
			TotalTokens: totalTokens,
			ElapsedMs:   elapsed.Milliseconds(),
		},
	}
	data, _ := json.Marshal(resp2)
	fmt.Fprintln(renderer.Writer, string(data))
}

func outputSuccess(renderer *ui.Renderer, mode ui.OutputMode, pid types.PID, result string, tokensUsed int, elapsed time.Duration, provider, model, effort string) {
	if mode == ui.ModeJSON {
		resp := JSONResponse{
			OK: true,
			Data: jsonSuccessData{
				PID:        pid,
				Result:     result,
				TokensUsed: tokensUsed,
				ElapsedMs:  elapsed.Milliseconds(),
				ExitCode:   0,
			},
		}
		data, _ := json.Marshal(resp)
		fmt.Fprintln(renderer.Writer, string(data))
		return
	}

	ui.RenderResult(renderer, "Result", result)
	ui.RenderSummary(renderer, pid, 0, tokensUsed, elapsed, provider, model, effort)
}

func outputError(renderer *ui.Renderer, mode ui.OutputMode, device string, reason string, impact string, suggestion string) {
	if mode == ui.ModeJSON {
		resp := JSONResponse{
			OK: false,
			Error: jsonErrorData{
				Code:    "ERROR",
				Message: reason,
				Syscall: "",
				Device:  device,
			},
		}
		data, _ := json.Marshal(resp)
		fmt.Fprintln(renderer.Writer, string(data))
		return
	}

	ui.RenderError(renderer, device, reason, impact, suggestion)
}

// outputSuspended tells the user that the agent stopped before finishing and how
// to continue it.
func outputSuspended(renderer *ui.Renderer, mode ui.OutputMode, pid types.PID, uuid, reason string) {
	if mode == ui.ModeJSON {
		data, _ := json.Marshal(JSONResponse{Error: jsonErrorData{
			Code: "SUSPENDED", Message: reason, Device: "/dev/llm", PID: pid, UUID: uuid,
		}})
		fmt.Fprintln(renderer.Writer, string(data))
		return
	}
	ui.RenderError(renderer, fmt.Sprintf("PID %d", pid), reason,
		"the agent is paused, its progress is saved", fmt.Sprintf("rnix resume %s  to continue", uuid))
}

// fail reports why a command failed, as a JSON object with --json, and makes rnix
// exit with status 1. It returns nil for the caller's RunE to pass on: the failure
// is reported already.
func fail(w io.Writer, subject, reason, impact, suggestion string) error {
	mode := resolveOutputMode()
	renderer := ui.NewRenderer(w, mode)
	ui.InitStyles(renderer.Profile)
	outputError(renderer, mode, subject, reason, impact, suggestion)
	exitCode = 1
	return nil
}

// succeed reports the result of a command: data as a JSON object with --json, the
// text otherwise.
func succeed(w io.Writer, data any, text string) error {
	if resolveOutputMode() == ui.ModeJSON {
		out, err := json.Marshal(JSONResponse{OK: true, Data: data})
		if err != nil {
			return err
		}
		text = string(out)
	}
	_, err := fmt.Fprintln(w, text)
	return err
}

func spawnHint(errMsg string) string {
	switch {
	case strings.Contains(errMsg, "yaml parse error"):
		return "fix the YAML syntax in the referenced SKILL.md file"
	case strings.Contains(errMsg, "failed to load skill"):
		return "check that the skill directory exists and contains a valid SKILL.md"
	case strings.Contains(errMsg, "agent directory not found") ||
		(strings.Contains(errMsg, "not found") && !strings.Contains(errMsg, "skill")):
		return "check that the agent directory exists under .rnix/agents/ or lib/agents/"
	default:
		return "check that LLM CLI is installed (claude or agent)"
	}
}

// handleAskUserEvent processes a StreamAskUser event from the daemon during spawn.
// It displays questions to the user via stdin/stdout and sends answers back.
func handleAskUserEvent(payload json.RawMessage, socketPath string) {
	var ev ipc.AskUserEvent
	if err := json.Unmarshal(payload, &ev); err != nil {
		fmt.Fprintf(os.Stderr, "⚠ ask_user: invalid event: %v\n", err)
		return
	}

	// Parse questions from raw JSON
	var questions []struct {
		Question    string   `json:"question"`
		Options     []string `json:"options,omitempty"`
		MultiSelect bool     `json:"multi_select,omitempty"`
	}
	if err := json.Unmarshal(ev.Questions, &questions); err != nil {
		fmt.Fprintf(os.Stderr, "⚠ ask_user: invalid questions: %v\n", err)
		return
	}

	scanner := bufio.NewScanner(os.Stdin)
	var answers []json.RawMessage
	stdinFailed := false

	for _, q := range questions {
		fmt.Fprintf(os.Stdout, "\n❓ %s\n", q.Question)

		// Auto-append "Other" option per AC1 when options are present
		opts := q.Options
		if len(opts) > 0 {
			opts = append(opts, "Other")
			for i, opt := range opts {
				fmt.Fprintf(os.Stdout, "  %d) %s\n", i+1, opt)
			}
			if q.MultiSelect {
				fmt.Fprint(os.Stdout, "Enter choices (comma-separated numbers): ")
			} else {
				fmt.Fprint(os.Stdout, "Enter choice number (or type free text): ")
			}
		} else {
			fmt.Fprint(os.Stdout, "> ")
		}

		if !scanner.Scan() {
			// EOF or error — pad remaining with empty answers
			stdinFailed = true
			answers = append(answers, json.RawMessage(`{"answer":""}`))
			continue
		}
		if stdinFailed {
			// stdin already failed, pad with empty
			answers = append(answers, json.RawMessage(`{"answer":""}`))
			continue
		}
		input := strings.TrimSpace(scanner.Text())

		var ansJSON []byte
		if len(opts) > 0 && q.MultiSelect {
			// Parse comma-separated numbers
			var selected []string
			for part := range strings.SplitSeq(input, ",") {
				idx, err := strconv.Atoi(strings.TrimSpace(part))
				if err == nil && idx >= 1 && idx <= len(opts) {
					if opts[idx-1] == "Other" {
						// "Other" selected in multi-select — prompt for free text
						fmt.Fprint(os.Stdout, "  Enter your answer: ")
						if scanner.Scan() {
							selected = append(selected, strings.TrimSpace(scanner.Text()))
						}
					} else {
						selected = append(selected, opts[idx-1])
					}
				}
			}
			ansJSON, _ = json.Marshal(map[string]any{"answers": selected})
		} else if len(opts) > 0 {
			// Single select by number
			idx, err := strconv.Atoi(input)
			if err == nil && idx >= 1 && idx <= len(opts) {
				if opts[idx-1] == "Other" {
					// "Other" selected — prompt for free text
					fmt.Fprint(os.Stdout, "  Enter your answer: ")
					if scanner.Scan() {
						ansJSON, _ = json.Marshal(map[string]any{"answer": strings.TrimSpace(scanner.Text())})
					} else {
						ansJSON, _ = json.Marshal(map[string]any{"answer": ""})
					}
				} else {
					ansJSON, _ = json.Marshal(map[string]any{"answer": opts[idx-1]})
				}
			} else {
				// Free text fallback
				ansJSON, _ = json.Marshal(map[string]any{"answer": input})
			}
		} else {
			ansJSON, _ = json.Marshal(map[string]any{"answer": input})
		}
		answers = append(answers, ansJSON)
	}

	answersJSON, _ := json.Marshal(answers)
	if err := ipc.AnswerUser(socketPath, ev.RequestID, answersJSON); err != nil {
		fmt.Fprintf(os.Stderr, "⚠ ask_user: failed to send answer: %v\n", err)
	}
}

func runPs(cmd *cobra.Command, args []string) error {
	mode := resolveOutputMode()
	renderer := ui.NewRenderer(os.Stdout, mode)
	ui.InitStyles(renderer.Profile)

	client, err := ipc.Dial(ipc.SocketPath())
	if err != nil {
		// Without a daemon nothing runs, but the finished processes are on disk.
		var procs []vfs.ProcInfo
		if flagAll {
			procs = recordedProcs()
		}
		renderPs(renderer, mode, procs)
		return nil
	}
	defer client.Close()

	var procs []vfs.ProcInfo
	if flagAll {
		procs, err = client.ListAllProcs()
	} else {
		procs, err = client.ListProcs()
	}
	if err != nil {
		return fail(renderer.Writer, "ps", fmt.Sprintf("failed to list processes: %v", err),
			"the process table is unknown", "rnix daemon status  to check the daemon")
	}
	renderPs(renderer, mode, procs)
	return nil
}

func renderPs(renderer *ui.Renderer, mode ui.OutputMode, procs []vfs.ProcInfo) {
	sort.Slice(procs, func(i, j int) bool {
		return procs[i].PID < procs[j].PID
	})

	showUUID := flagUUID || flagAll

	switch mode {
	case ui.ModeJSON:
		renderPsJSON(renderer, procs)
	case ui.ModeQuiet:
		renderPsQuiet(renderer, procs)
	case ui.ModeVerbose:
		ui.RenderProcessTable(renderer, procs, true, showUUID)
	default:
		ui.RenderProcessTable(renderer, procs, false, showUUID)
	}
}

// recordedProcs returns the processes saved on disk, for when there is no daemon
// to ask. One recorded as running did not survive its daemon.
func recordedProcs() []vfs.ProcInfo {
	var procs []vfs.ProcInfo
	for _, stepsDir := range allStepsDirs() {
		history, err := kernel.LoadProcHistory(filepath.Dir(stepsDir), math.MaxInt)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: %s: %v\n", stepsDir, err)
			continue
		}
		for _, p := range history.List() {
			if p.State == types.StateRunning || p.State == types.StateCreated {
				p.State = types.StateDead
			}
			procs = append(procs, p)
		}
	}
	return procs
}

func toInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case uint64: // what the YAML decoder returns for non-negative integers
		if x > math.MaxInt {
			return 0, false
		}
		return int(x), true
	case float64:
		if x != float64(int(x)) {
			return 0, false
		}
		return int(x), true
	}
	return 0, false
}

// jsonProcess is the JSON representation of a single process for rnix ps --json.
type jsonProcess struct {
	PID             types.PID `json:"pid"`
	UUID            string    `json:"uuid,omitempty"`
	PPID            types.PID `json:"ppid"`
	State           string    `json:"state"`
	Intent          string    `json:"intent"`
	Skills          []string  `json:"skills"`
	TokensUsed      int       `json:"tokens_used"`
	MaxTokens       int64     `json:"max_tokens,omitempty"`
	MaxCost         float64   `json:"max_cost,omitempty"`
	UsedCost        float64   `json:"used_cost,omitempty"`
	ElapsedMs       int64     `json:"elapsed_ms"`
	Provider        string    `json:"provider,omitempty"`
	Model           string    `json:"model,omitempty"`
	LastHeartbeatMs int64     `json:"last_heartbeat_ms,omitempty"`
	StepTimeoutMs   int64     `json:"step_timeout_ms,omitempty"`
	SuspendReason   string    `json:"suspend_reason,omitempty"`
	// Exit info — surfaces WHY a dead/zombie process ended (e.g. an async
	// driver error like an HTTP 429 rate limit that the CLI never saw because
	// handleResume returns before reasonStep runs). ExitCode is meaningful only
	// when ExitCodeSet=true.
	ExitReason  string `json:"exit_reason,omitempty"`
	ExitCode    int    `json:"exit_code,omitempty"`
	ExitCodeSet bool   `json:"exit_code_set,omitempty"`
}

func renderPsJSON(r *ui.Renderer, procs []vfs.ProcInfo) {
	entries := make([]jsonProcess, len(procs))
	for i, p := range procs {
		skills := p.Skills
		if skills == nil {
			skills = []string{}
		}
		entries[i] = jsonProcess{
			PID:           p.PID,
			UUID:          p.UUID,
			PPID:          p.PPID,
			State:         p.State.String(),
			Intent:        p.Intent,
			Skills:        skills,
			TokensUsed:    p.TokensUsed,
			MaxTokens:     p.MaxTokens,
			MaxCost:       p.MaxCost,
			UsedCost:      p.UsedCost,
			ElapsedMs:     elapsedDuration(p).Milliseconds(),
			Provider:      p.Provider,
			Model:         p.Model,
			StepTimeoutMs: p.StepTimeout.Milliseconds(),
			SuspendReason: p.SuspendReason,
			ExitReason:    p.ExitReason,
			ExitCode:      p.ExitCode,
			ExitCodeSet:   p.ExitCodeSet,
		}
		if !p.LastHeartbeat.IsZero() {
			entries[i].LastHeartbeatMs = p.LastHeartbeat.UnixMilli()
		}
	}
	resp := JSONResponse{
		OK:   true,
		Data: map[string]any{"processes": entries},
	}
	data, err := json.Marshal(resp)
	if err != nil {
		fmt.Fprintf(os.Stderr, "✗ json marshal failed: %v\n", err)
		return
	}
	fmt.Fprintln(r.Writer, string(data))
}

func renderPsQuiet(r *ui.Renderer, procs []vfs.ProcInfo) {
	for _, p := range procs {
		fmt.Fprintln(r.Writer, p.PID)
	}
}

func runKill(cmd *cobra.Command, args []string) error {
	pidNum, err := strconv.ParseUint(args[0], 10, 64)
	if err != nil {
		return fail(os.Stdout, "PID "+args[0], "invalid PID (expected number)",
			fmt.Sprintf("PID %s: not a valid process ID", args[0]), "rnix ps  to see active processes")
	}
	pid := types.PID(pidNum)
	subject := fmt.Sprintf("PID %d", pid)

	client, err := ipc.Dial(ipc.SocketPath())
	if err != nil {
		return fail(os.Stdout, subject, "no active daemon (process not found)",
			fmt.Sprintf("PID %d: no active process", pid), "rnix ps  to see active processes")
	}
	defer client.Close()

	if err := client.Kill(pid, types.SIGTERM, types.KillOriginCLI); err != nil {
		reason := "process not found"
		impact := fmt.Sprintf("PID %d: no active process", pid)
		if !strings.Contains(err.Error(), "NOT_FOUND") {
			reason = err.Error()
			impact = fmt.Sprintf("PID %d: kill failed", pid)
		}
		return fail(os.Stdout, subject, reason, impact, "rnix ps  to see active processes")
	}

	ui.InitStyles(ui.NewRenderer(os.Stdout, resolveOutputMode()).Profile)
	return succeed(os.Stdout, map[string]any{"pid": pid, "signal": "SIGTERM"},
		fmt.Sprintf("%s PID %d: signal sent (SIGTERM)", ui.KernelStyle.Render("[kernel]"), pid))
}

func runStrace(cmd *cobra.Command, args []string) error {
	pidNum, err := strconv.Atoi(args[0])
	if err != nil {
		return fmt.Errorf("✗ rnix strace %s: invalid PID (expected number)", args[0])
	}
	pid := types.PID(pidNum)

	// Story 56.4 · CAP-3 路①: --raw 进入读盘查询模式（对已结束进程），与实时
	// AttachDebug 流互斥的顶部早分支——未传 --raw 时下方实时路径一字不动。
	if flagStraceRaw {
		return runStraceRaw(cmd, pid)
	}

	w := cmd.OutOrStdout()

	client, err := ipc.Dial(ipc.SocketPath())
	if err != nil {
		return fail(w, fmt.Sprintf("PID %d", pid),
			"no active daemon (process not found)", "no events to show", "rnix ps -a  to see all processes")
	}
	defer client.Close()

	if !flagJSON {
		fmt.Fprintf(w, "[strace] attached to PID %d\n", pid)
	}

	straceCtx, straceCancel := context.WithCancel(cmd.Context())
	defer straceCancel()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	go func() {
		<-sigCh
		straceCancel()
	}()

	var opts debug.Options
	if !flagJSON {
		renderer := ui.NewRenderer(w, resolveOutputMode())
		ui.InitStyles(renderer.Profile)
		opts.Formatter = func(event types.SyscallEvent) string {
			return ui.FormatTraceLine(renderer, event, flagVerbose)
		}
	}
	opts.Verbose = flagVerbose
	opts.JSON = flagJSON

	errCh := make(chan error, 1)
	go func() {
		errCh <- client.AttachDebug(pid, func(sew ipc.SyscallEventWire) {
			select {
			case <-straceCtx.Done():
				return
			default:
			}

			event := wireToSyscallEvent(sew)

			if flagJSON {
				data, _ := json.Marshal(sew)
				fmt.Fprintln(w, string(data))
			} else if shouldSkipStreamEvent(event, flagJSON, flagVerbose) {
				// Story 65.2: human-readable default mode hides streaming
				// fragments; their block aggregate row compensates.
			} else if opts.Formatter != nil {
				fmt.Fprintln(w, opts.Formatter(event))
			} else {
				fmt.Fprintln(w, debug.FormatEvent(event, opts))
			}
		})
	}()

	select {
	case err := <-errCh:
		if err != nil {
			return fail(w, fmt.Sprintf("PID %d", pid), err.Error(),
				"the event stream ended early", "rnix ps -a  to see all processes")
		}
		if !flagJSON {
			fmt.Fprintf(w, "[strace] detached from PID %d (process exited)\n", pid)
		}
	case <-straceCtx.Done():
		if !flagJSON {
			fmt.Fprintf(w, "\n[strace] detached from PID %d (interrupted)\n", pid)
		}
	}

	return nil
}

// runStraceRaw handles `rnix strace <pid> --raw` (Story 56.4 · CAP-3 路①):
// reads persisted raw LLM request/response records from raw.jsonl for a
// finished process via the get_raw_capture IPC method (NOT the live
// AttachDebug stream). --json emits the raw vfs.RawCapture JSON; otherwise a
// human-readable request+response render (effort 真实值可见). Missing records
// give a friendly notice, not an error exit. ParseErrors>0 reports skipped
// malformed lines (AC#8).
//
// 渲染复用 inspector.RenderRawLens——与 dashboard Raw lens 共用同一 pure helper，
// 三路（strace / dashboard / 直接 IPC）渲染收敛（AC#4）。
func runStraceRaw(cmd *cobra.Command, pid types.PID) error {
	w := cmd.OutOrStdout()
	// 定位标识：--uuid 优先，否则回落到 PID（提示语用）。
	target := flagStraceUUID
	if target == "" {
		target = fmt.Sprintf("PID %d", pid)
	}

	client, err := ipc.Dial(ipc.SocketPath())
	if err != nil {
		return fail(w, target, "no active daemon", "cannot query raw captures", "rnix daemon start  to start it")
	}
	defer client.Close()

	// Render width tracks the actual terminal (mirrors the dashboard lens
	// passing m.width); fall back to the detected profile default for non-TTY
	// / piped output instead of a hardcoded constant (56.4 review patch).
	rawWidth := ui.DetectProfile(w).Width
	count := 0
	parseErrors, err := client.StreamRawCapture(pid, flagStraceUUID, flagStraceStep, func(rec vfs.RawCapture) {
		count++
		if flagJSON {
			// 原始 vfs.RawCapture JSON，每条一行 NDJSON（与既有 strace --json 一致）。
			data, _ := json.Marshal(rec)
			fmt.Fprintln(w, string(data))
			return
		}
		fmt.Fprintln(w, inspector.RenderRawLens(&rec, rawWidth))
		fmt.Fprintln(w)
	})
	if err != nil {
		return fail(w, target, fmt.Sprintf("failed to query raw captures: %v", err),
			fmt.Sprintf("%d record(s) shown", count), "check the daemon log")
	}

	// With --json, stdout carries records only.
	notices := w
	if flagJSON {
		notices = cmd.ErrOrStderr()
	}
	if count == 0 {
		fmt.Fprintf(notices, "[strace] no raw captures for %s\n", target)
	}
	if parseErrors > 0 {
		fmt.Fprintf(notices, "[strace] %d line(s) skipped (malformed)\n", parseErrors)
	}
	return nil
}

func wireToSyscallEvent(sew ipc.SyscallEventWire) types.SyscallEvent {
	e := types.SyscallEvent{
		Timestamp: time.Duration(sew.TimestampMs) * time.Millisecond,
		PID:       sew.PID,
		Syscall:   sew.Syscall,
		Args:      sew.Args,
		Result:    sew.Result,
		Duration:  time.Duration(sew.DurationMs * float64(time.Millisecond)),
		TraceID:   types.TraceID(sew.TraceID),
		SpanID:    types.SpanID(sew.SpanID),
	}
	if sew.Error != "" {
		e.Err = errors.New(sew.Error)
	}
	return e
}

// daemonStopTimeout bounds how long `rnix daemon stop` waits for the process to exit.
const daemonStopTimeout = 60 * time.Second

func runDaemonStop(cmd *cobra.Command, args []string) error {
	sockPath := ipc.SocketPath()
	client, err := ipc.Dial(sockPath)
	if err != nil {
		if flagJSON {
			return printJSONData(cmd.OutOrStdout(), map[string]any{"stopped": false, "message": "daemon is not running"})
		}
		fmt.Fprintln(cmd.OutOrStdout(), "daemon is not running")
		return nil
	}
	defer client.Close()

	pid := 0
	if ds, dsErr := client.DaemonStatus(); dsErr == nil {
		pid = ds.DaemonPID
	}
	if err := client.Shutdown(); err != nil {
		return fmt.Errorf("failed to stop daemon: %w", err)
	}
	// The daemon still has running tasks to save. Returning before it is gone
	// would let the next command read half-saved state.
	if !ipc.WaitForDaemonExit(pid, daemonStopTimeout) {
		return fmt.Errorf("daemon (pid %d) is still saving running tasks after %s; a new daemon will wait for it to finish", pid, daemonStopTimeout)
	}
	if flagJSON {
		return printJSONData(cmd.OutOrStdout(), map[string]any{"stopped": true, "pid": pid})
	}
	fmt.Fprintln(cmd.OutOrStdout(), "daemon stopped")
	return nil
}

// daemonStatusData is the JSON output of `rnix daemon status` and `start`.
type daemonStatusData struct {
	Status      string                    `json:"status"` // running, stopped or unreachable
	Socket      string                    `json:"socket"`
	Error       string                    `json:"error,omitempty"`
	Daemon      *ipc.DaemonStatusResponse `json:"daemon,omitempty"`
	ProcsActive int                       `json:"procs_active"`
	ProcsTotal  int                       `json:"procs_total"`
	Providers   []ipc.ProviderStatusWire  `json:"providers,omitempty"`
}

func runDaemonStatus(cmd *cobra.Command, args []string) error {
	w := cmd.OutOrStdout()
	sockPath := ipc.SocketPath()
	client, err := ipc.Dial(sockPath)
	if err != nil {
		if flagJSON {
			return printJSONData(w, daemonStatusData{Status: "stopped", Socket: sockPath})
		}
		fmt.Fprintf(w, "status: stopped\nsocket: %s\n", sockPath)
		return nil
	}
	defer client.Close()

	// Story 45.1 — switched from client.Ping() to client.DaemonStatus() so the
	// rendered output surfaces commit + built lines (build provenance) that
	// downstream consumers grep for to verify they're running the expected
	// rnix commit.
	ds, err := client.DaemonStatus()
	if err != nil {
		if flagJSON {
			return printJSONData(w, daemonStatusData{Status: "unreachable", Socket: sockPath, Error: err.Error()})
		}
		fmt.Fprintf(w, "status: unreachable\nsocket: %s\nerror:  %v\n", sockPath, err)
		return nil
	}

	procs, _ := client.ListProcs()
	active := 0
	for _, p := range procs {
		if p.State == types.StateRunning {
			active++
		}
	}

	if flagJSON {
		data := daemonStatusData{Status: "running", Socket: sockPath, Daemon: ds, ProcsActive: active, ProcsTotal: len(procs)}
		data.Providers, _ = client.ProviderStatus()
		return printJSONData(w, data)
	}
	fmt.Fprintf(w, "status:  running\nversion: %s\ncommit:  %s\nbuilt:   %s\nsocket:  %s\nprocs:   %d active / %d total\n",
		defaultIfEmpty(ds.Version, "unknown"),
		defaultIfEmpty(ds.DaemonCommit, "unknown"),
		defaultIfEmpty(ds.DaemonBuildDate, "unknown"),
		sockPath,
		active,
		len(procs))

	// Provider health status
	providers, err := client.ProviderStatus()
	if err == nil && len(providers) > 0 {
		fmt.Fprintf(w, "providers:\n")
		for _, p := range providers {
			if p.Source == "project" {
				fmt.Fprintf(w, "  %-12s %s (%s) [project]\n", p.Name, p.Health, p.Driver)
			} else {
				fmt.Fprintf(w, "  %-12s %s (%s)\n", p.Name, p.Health, p.Driver)
			}
		}
	}

	return nil
}

func runDaemonStart(cmd *cobra.Command, args []string) error {
	w := cmd.OutOrStdout()

	if ipc.IsDaemonRunning() {
		if !flagJSON {
			fmt.Fprintln(w, "daemon is already running")
		}
		return runDaemonStatus(cmd, args)
	}

	client, err := ipc.EnsureDaemon()
	if err != nil {
		return fmt.Errorf("failed to start daemon: %w", err)
	}
	defer client.Close()

	if !flagJSON {
		fmt.Fprintln(w, "daemon started")
	}
	return runDaemonStatus(cmd, args)
}

func runDaemon(cmd *cobra.Command, args []string) error {
	if !flagDaemonInternal {
		return cmd.Help()
	}
	ipc.ClearSessionEnv()

	// Own the data directory before touching anything in it: loading history and
	// resuming tasks both rewrite it, and a second daemon would run every resumed
	// task again.
	dataDir, err := config.DataDir()
	if err != nil {
		return fmt.Errorf("resolve data dir: %w", err)
	}
	socketPath := ipc.SocketPath()
	dataLock, err := ipc.LockDataDir(dataDir, socketPath, ipc.DaemonLockWait)
	if err != nil {
		var running *ipc.DaemonRunningError
		if errors.As(err, &running) && running.Socket == socketPath {
			fmt.Fprintf(os.Stderr, "[daemon] already running (pid %d)\n", running.PID)
			return nil
		}
		return fmt.Errorf("daemon: %w", err)
	}
	defer dataLock.Release()
	if err := ipc.PrepareSocket(socketPath); err != nil {
		return fmt.Errorf("daemon: %w", err)
	}

	// Resolve global config directory
	globalDir, err := config.GlobalDir()
	if err != nil {
		return fmt.Errorf("resolve global config directory: %w", err)
	}

	// Sync embedded agents/skills to global directory (conffile-style smart merge)
	config.ExtractEmbeddedSmart(rnix.EmbeddedAgents, "lib/agents", filepath.Join(globalDir, "agents"))
	config.ExtractEmbeddedSmart(rnix.EmbeddedSkills, "lib/skills", filepath.Join(globalDir, "skills"))

	// Load providers config from global directory
	var providersCfg *llm.ProvidersConfig
	var globalProvidersRaw []byte
	providersPath := filepath.Join(globalDir, "providers.yaml")
	if _, err := os.Stat(providersPath); err == nil {
		globalProvidersRaw, err = os.ReadFile(providersPath)
		if err != nil {
			return fmt.Errorf("reading providers config %s: %w", providersPath, err)
		}
		providersCfg, err = llm.ParseProvidersConfig(globalProvidersRaw)
		if err != nil {
			return fmt.Errorf("loading providers config %s: %w", providersPath, err)
		}
	} else if os.IsNotExist(err) {
		fmt.Fprintf(os.Stderr, "[kernel] info: %s not found, using default provider configuration\n", providersPath)
		providersCfg = llm.DefaultProvidersConfig()
	} else {
		return fmt.Errorf("checking providers config: %w", err)
	}

	driverReg := llm.NewDriverRegistry()
	devReg := vfs.NewDeviceRegistry()
	if err := llm.RegisterProviders(providersCfg, driverReg, devReg); err != nil {
		return fmt.Errorf("registering LLM providers: %w", err)
	}
	llm.RunHealthChecks(providersWithKey(providersCfg), driverReg, 3*time.Second)
	vfsInst := vfs.NewVFS(devReg)
	fsDriver := fs.NewDriver()
	_ = devReg.RegisterWithDriver("/dev/fs", fsDriver.FileFactory(), fsDriver)
	// /dev/shell — command execution timeout is config-overridable (Story 57.1
	// AC1). Zero means "unset"; NewDriverWithOptions falls back to
	// drivershell.DefaultTimeout in that case.
	shellTimeout, shellWarn := config.ResolveShellTimeout(filepath.Join(globalDir, "config.yaml"))
	if shellWarn != "" {
		fmt.Fprintf(os.Stderr, "[config] warn: %s\n", shellWarn)
	}
	shellDriver := drivershell.NewDriverWithOptions(drivershell.DriverOpts{Timeout: shellTimeout})
	_ = devReg.RegisterWithDriver("/dev/shell", drivershell.FileFactory(shellDriver, "/dev/shell"), shellDriver)
	searchRegistries := newSearchRegistries(globalDir)
	searchRegistries.forProject("") // logs the global backend, and hides its key from child processes
	allowPrivate, webWarn := config.ResolveWebAllowPrivateNetwork(filepath.Join(globalDir, "config.yaml"))
	if webWarn != "" {
		fmt.Fprintf(os.Stderr, "[config] warn: %s\n", webWarn)
	}
	webDriver := web.NewDriverWithOptions(web.DriverOpts{
		HTTPClient:        web.NewFetchClient(allowPrivate),
		Extractor:         newLLMExtractor(driverReg, providersCfg),
		SearchRegistryFor: searchRegistries.forProject,
	})
	_ = devReg.RegisterWithDriver("/dev/web", web.FileFactory(webDriver), webDriver)
	lspDriver := lsp.NewDriver()
	_ = devReg.RegisterWithDriver("/dev/lsp", lsp.FileFactory(lspDriver), lspDriver)
	defer lspDriver.CloseAll()

	// /dev/tasks (Story 33-2) — session-level task lists, one per project
	tasksDriver := tasks.NewDriver()
	_ = devReg.RegisterWithDriver("/dev/tasks", tasks.FileFactory(tasksDriver), tasksDriver)

	// /dev/memory/* devices are registered after dataDir resolution below, so
	// project memory can land under the per-project data root (Fix H).

	ctxMgr := rnixctx.NewManager()
	skillLoader := skills.NewSkillLoader([]string{filepath.Join(globalDir, "skills")})

	// Load global MCP configuration (optional, mcp.yaml may not exist)
	var mcpCfg *mcp.MCPGlobalConfig
	mcpPath := filepath.Join(globalDir, "mcp.yaml")
	if _, err := os.Stat(mcpPath); err == nil {
		mcpCfg, err = mcp.LoadMCPConfig(mcpPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[kernel] warn: failed to load %s: %v\n", mcpPath, err)
		}
	}

	agentLoader := agents.NewAgentLoader([]string{filepath.Join(globalDir, "agents")}, skillLoader, mcpCfg)

	// Load global config.yaml (optional, not critical)
	immuneCfg := kernel.DefaultImmuneConfig()
	checkpointCfg := kernel.DefaultCheckpointConfig()
	gcCfg := kernel.DefaultGcConfig()
	intentCfg := defaultIntentLimits()
	rawCaptureCfg := kernel.DefaultRawCaptureConfig()
	memoryCfg := kernelmemory.DefaultMemoryConfig()
	globalConfigPath := filepath.Join(globalDir, "config.yaml")
	if _, err := os.Stat(globalConfigPath); err == nil {
		data, err := os.ReadFile(globalConfigPath)
		if err != nil {
			gcCfg = kernel.GcConfig{} // the user may have turned the defaults off
			fmt.Fprintf(os.Stderr, "[kernel] warn: failed to read %s: %v\n", globalConfigPath, err)
		} else if len(data) > 0 {
			var parsed map[string]any
			if err := yaml.Unmarshal(data, &parsed); err != nil {
				gcCfg = kernel.GcConfig{}
				fmt.Fprintf(os.Stderr, "[kernel] warn: failed to parse %s: %v\n", globalConfigPath, err)
			} else {
				if immuneRaw, ok := parsed["immune"].(map[string]any); ok {
					var warnings []string
					immuneCfg, warnings = kernel.ParseImmuneConfig(immuneRaw)
					for _, w := range warnings {
						fmt.Fprintf(os.Stderr, "[kernel] warn: %s\n", w)
					}
				}
				if cpRaw, ok := parsed["checkpoint"].(map[string]any); ok {
					if v, ok := cpRaw["interval_steps"]; ok {
						if n, ok := toInt(v); ok {
							checkpointCfg.IntervalSteps = n
						} else {
							fmt.Fprintf(os.Stderr, "[kernel] warn: checkpoint.interval_steps invalid (%T %v), using default %d\n", v, v, checkpointCfg.IntervalSteps)
						}
					}
					if v, ok := cpRaw["interval_seconds"]; ok {
						if n, ok := toInt(v); ok {
							checkpointCfg.IntervalSeconds = n
						} else {
							fmt.Fprintf(os.Stderr, "[kernel] warn: checkpoint.interval_seconds invalid (%T %v), using default %d\n", v, v, checkpointCfg.IntervalSeconds)
						}
					}
				}
				if intentRaw, ok := parsed["intent"].(map[string]any); ok {
					var warnings []string
					intentCfg, warnings = parseIntentLimits(intentRaw)
					for _, w := range warnings {
						fmt.Fprintf(os.Stderr, "[kernel] warn: %s\n", w)
					}
				}
				if memoryRaw, ok := parsed["memory"]; ok && memoryRaw != nil {
					var err error
					if memoryCfg, err = kernelmemory.ParseMemorySection(memoryRaw); err != nil {
						fmt.Fprintf(os.Stderr, "[kernel] warn: memory section of %s ignored: %v\n", globalConfigPath, err)
					}
				}
				// Story 42.5 — gc retention policy. Zero / missing retention_days
				// and max_entries keep process data (AC#8); the raw_* limits are
				// on unless set to 0. Invalid types log a warning and
				// fall through to the existing default.
				if gcRaw, ok := parsed["gc"].(map[string]any); ok {
					if v, ok := gcRaw["retention_days"]; ok {
						if n, ok := toInt(v); ok {
							gcCfg.RetentionDays = n
						} else {
							fmt.Fprintf(os.Stderr, "[kernel] warn: gc.retention_days invalid (%T %v), using default %d\n", v, v, gcCfg.RetentionDays)
						}
					}
					if v, ok := gcRaw["max_entries"]; ok {
						if n, ok := toInt(v); ok {
							gcCfg.MaxEntries = n
						} else {
							fmt.Fprintf(os.Stderr, "[kernel] warn: gc.max_entries invalid (%T %v), using default %d\n", v, v, gcCfg.MaxEntries)
						}
					}
					if v, ok := gcRaw["interval_seconds"]; ok {
						if n, ok := toInt(v); ok {
							gcCfg.IntervalSeconds = n
						} else {
							fmt.Fprintf(os.Stderr, "[kernel] warn: gc.interval_seconds invalid (%T %v), using default %d\n", v, v, gcCfg.IntervalSeconds)
						}
					}
					if v, ok := gcRaw["raw_retention_days"]; ok {
						if n, ok := toInt(v); ok {
							gcCfg.RawRetentionDays = n
						} else {
							gcCfg.RawRetentionDays = 0 // deleting is final: do not guess
							fmt.Fprintf(os.Stderr, "[kernel] warn: gc.raw_retention_days invalid (%T %v), limit is off\n", v, v)
						}
					}
					if v, ok := gcRaw["raw_max_total_mb"]; ok {
						if n, ok := toInt(v); ok {
							gcCfg.RawMaxTotalBytes = int64(n) << 20
						} else {
							gcCfg.RawMaxTotalBytes = 0
							fmt.Fprintf(os.Stderr, "[kernel] warn: gc.raw_max_total_mb invalid (%T %v), limit is off\n", v, v)
						}
					}
					if v, ok := gcRaw["compress_after_days"]; ok {
						if n, ok := toInt(v); ok {
							gcCfg.CompressAfterDays = n
						} else {
							gcCfg.CompressAfterDays = 0
							fmt.Fprintf(os.Stderr, "[kernel] warn: gc.compress_after_days invalid (%T %v), compression is off\n", v, v)
						}
					}
				}
				// Story 56.1 — raw LLM request/response capture. CAP-4 mandates
				// default-on; users can opt out via raw_capture.enabled: false
				// or shrink the per-record cap via raw_capture.max_output_bytes.
				if rcRaw, ok := parsed["raw_capture"].(map[string]any); ok {
					if v, ok := rcRaw["enabled"]; ok {
						if b, ok := v.(bool); ok {
							rawCaptureCfg.Enabled = b
						} else {
							fmt.Fprintf(os.Stderr, "[kernel] warn: raw_capture.enabled invalid (%T %v), keeping default %v\n", v, v, rawCaptureCfg.Enabled)
						}
					}
					if v, ok := rcRaw["max_output_bytes"]; ok {
						if n, ok := toInt(v); ok {
							rawCaptureCfg.MaxOutputBytes = int64(n)
						} else {
							fmt.Fprintf(os.Stderr, "[kernel] warn: raw_capture.max_output_bytes invalid (%T %v), keeping default %d\n", v, v, rawCaptureCfg.MaxOutputBytes)
						}
					}
				}
			}
		}
	}

	// Resolve global data directory (session persistence).
	// Priority: RNIX_DATA_DIR env > XDG_DATA_HOME/rnix > ~/.local/share/rnix

	// /dev/memory/commit (Story 35.2) — persistent memory read/write.
	// Project memory resolves per-process under {dataDir}/projects/<id>/memory
	// (Fix H — same per-project root as steps/events); global memory and user
	// profile stay under {globalDir}/memory, independent of daemon CWD.
	var memStore *kernelmemory.MemoryStore
	if memoryCfg.Enabled {
		globalMemDir := filepath.Join(globalDir, "memory")
		memStore = kernelmemory.NewMemoryStore(globalMemDir, dataDir, memoryCfg)
		if err := memStore.Load(); err != nil {
			fmt.Fprintf(os.Stderr, "[memory] warn: failed to load memory: %v\n", err)
		}
		memDriver := driversmemory.NewDriver(memStore)
		_ = devReg.RegisterWithDriver("/dev/memory/commit", driversmemory.FileFactory(memDriver), memDriver)

		// /dev/memory/profile (Story 35.6) — user profile read/write
		if memoryCfg.UserProfile.Enabled {
			profileDriver := driversmemory.NewProfileDriver(memStore)
			_ = devReg.RegisterWithDriver("/dev/memory/profile", driversmemory.ProfileFileFactory(profileDriver), profileDriver)
		}
	}

	// Assemble GlobalConfig
	globalConfig := &config.GlobalConfig{
		Dir:       globalDir,
		DataDir:   dataDir,
		Providers: providersCfg,
		MCP:       mcpCfg,
		AgentsDir: filepath.Join(globalDir, "agents"),
		SkillsDir: filepath.Join(globalDir, "skills"),
	}

	// Create MountManager with TransportFactory for MCP server mounts
	transportFactory := func(cfg vfs.MCPConfig) (vfs.MCPTransport, error) {
		// Story 59.1 — branch on transport type. "http" → Streamable HTTP
		// (remote); "" / "stdio" → stdio subprocess (local). This single closure
		// is injected into both NewMountManager (Mount path) and
		// SetTransportFactory (RunMCPProbe path), so http is covered everywhere.
		if cfg.TransportType == "http" {
			return mcp.NewHTTPTransport(cfg), nil
		}
		tc := mcp.TransportConfig{
			Command: cfg.Command,
			Args:    cfg.Args,
			WorkDir: cfg.WorkDir,
			// Story 48.6 — carry the per-server timeout / output knobs through
			// to the transport (NewStdioTransport backfills any zero values).
			MountTimeout:   cfg.MountTimeout,
			RequestTimeout: cfg.RequestTimeout,
			MaxOutputBytes: cfg.MaxOutputBytes,
		}
		for k, v := range cfg.Env {
			tc.Env = append(tc.Env, k+"="+v)
		}
		return mcp.NewStdioTransport(tc), nil
	}
	mountMgr := vfs.NewMountManager(devReg, transportFactory)

	v, c, d, _ := buildVersionInfo()
	srv := ipc.NewServer(nil, agentLoader.Load, v, c, d)
	// Wire globalConfig + globalProvidersRaw onto the server eagerly so
	// k.SetProjectConfigLoader(srv.LoadProjectConfig) below can succeed
	// before LoadSuspendedFromDisk runs. The same setters are also called
	// later in the original spot (idempotent) so nearby code that assumes
	// they fire post-kernel-wire keeps working.
	srv.SetGlobalConfig(globalConfig)
	srv.SetGlobalProvidersRaw(globalProvidersRaw)
	k := kernel.NewKernel(vfsInst, ctxMgr, srv.CallbackMux())
	k.SetMountManager(mountMgr)
	// Story 48.3 — the kernel needs the same transport factory MountManager
	// uses, but stored independently so RunMCPProbe (the `mcp test` IPC path)
	// can spin up a one-shot transport without leaving a mount in the
	// registry. mountMgr keeps its own copy for the Mount syscall.
	k.SetTransportFactory(transportFactory)
	agentLoader.SetReloadedMCP(k.ReloadedMCPConfig)
	// Epic 44 follow-up — give the kernel a way to rebuild ProjectConfig from
	// a project directory so LoadSuspendedFromDisk can re-attach project
	// context to revived placeholders. Without this, placeholders for
	// processes using project-only providers (e.g. EchoMatrix's opencodego)
	// cannot reopen their LLM device on resume because the global VFS has no
	// such device. The loader must be injected before LoadSuspendedFromDisk
	// runs, and srv.SetGlobalConfig/SetGlobalProvidersRaw above ensure it has
	// the data it needs.
	k.SetProjectConfigLoader(srv.LoadProjectConfig)
	k.SetProviderResolver(driverReg.Names, func(name string) bool { _, ok := driverReg.Get(name); return ok })
	k.SetDefaultProvider(providersCfg.ResolveDefaultProvider())
	k.SetCostPerToken(func(provider string) float64 {
		for _, p := range providersCfg.Providers {
			if p.Name == provider {
				return p.CostPerToken
			}
		}
		return 0
	})
	k.SetContextWindowFunc(func(provider, model string) int {
		for _, p := range providersCfg.Providers {
			if p.Name == provider && p.Models != nil {
				if mc, ok := p.Models[model]; ok {
					return mc.ContextWindow
				}
			}
		}
		return 0
	})
	// Story 71.3 — inject the global-snapshot driver timeout lookup, adjacent
	// to SetContextWindowFunc and capturing the same providersCfg snapshot.
	// TimeoutSec is a ProviderConfig instance-level field (not per-model), hence
	// the provider-only signature. Project-level providers are covered separately
	// by lookupProjectDriverTimeoutSec (kernel/driver_timeout.go) reading
	// proc.ProjectConfig — this closure alone would repeat the 71.1 R5 defect
	// (project-only providers deriving from a zero base).
	k.SetDriverTimeoutFunc(func(provider string) time.Duration {
		for _, p := range providersCfg.Providers {
			if p.Name == provider && p.TimeoutSec > 0 {
				return time.Duration(p.TimeoutSec) * time.Second
			}
		}
		return 0
	})
	// Story 73.5 — inject the global-snapshot per-provider concurrency limit
	// lookup, adjacent to SetDriverTimeoutFunc and capturing the same
	// providersCfg snapshot (D1, level ② of the three-level chain). Project
	// level is covered separately by lookupProjectProviderConcurrencyLimit
	// (kernel/driver_timeout.go) reading proc.ProjectConfig. 0 = no
	// declaration → the resolver falls through to defaultMaxConcurrency (4).
	k.SetProviderConcurrencyLimitFunc(func(provider string) int {
		for _, p := range providersCfg.Providers {
			if p.Name == provider {
				return p.MaxConcurrency
			}
		}
		return 0
	})
	k.SetAgentLoader(agentLoader.Load)

	// Feature profile resolution (Story 52.2) — resolve before subsystem
	// assembly so flags can gate StemMatcher, DiffMemory, and ImmuneDaemon.
	featureFlags, featureProfile, featureWarnings := config.ResolveFeatures(globalConfigPath)
	for _, w := range featureWarnings {
		fmt.Fprintf(os.Stderr, "[config] warn: %s\n", w)
	}
	kFlags := kernel.FeatureFlags{
		ProfileName:   string(featureProfile),
		Planning:      featureFlags.Planning,
		Replan:        featureFlags.Replan,
		Specialize:    featureFlags.Specialize,
		DiscoverSkill: featureFlags.DiscoverSkill,
		Spawn:         featureFlags.Spawn,
		DiffMemory:    featureFlags.DiffMemory,
		StemMatcher:   featureFlags.StemMatcher,
		Immune:        featureFlags.Immune,
		Compaction:    featureFlags.Compaction,
	}
	k.SetFeatureFlags(kFlags)
	if featureProfile != config.ProfileFull {
		fmt.Fprintf(os.Stderr, "[config] feature profile: %s\n", featureProfile)
	}

	// Stem agent differentiation (Story 20.3) — gated by FeatureFlags.StemMatcher
	k.SetSkillLoader(skillLoader.LoadFull)
	if kFlags.StemMatcher {
		discovery := skills.NewSkillDiscovery(skillLoader, []string{filepath.Join(globalDir, "skills")})
		stemMatcher := kernel.NewStemMatcher(discovery)
		k.SetStemMatcher(stemMatcher)
	}

	// Differentiation memory (Story 20.4): persistence assembly relocated to the
	// data-store init section below (Story 51.1), where the data directory
	// is known. See the "Differentiation memory persistence" block.

	// Memory store injection (Story 35.2)
	if memStore != nil {
		k.SetMemoryStore(memStore)
	}

	// Writeback async knowledge extraction (Story 35.3)
	if memStore != nil && memoryCfg.Writeback.Enabled {
		defaultProv := ""
		if providersCfg != nil {
			defaultProv = providersCfg.DefaultProvider
		}
		wbCaller := newMemoryLLMCaller(driverReg, providersCfg, memoryCfg.Writeback.Model)
		wbWorker := kernelmemory.NewWritebackWorker(memStore, wbCaller, memoryCfg.Writeback, defaultProv)
		k.SetWritebackWorker(wbWorker)
	}

	// Set global data dir and load process history from disk
	k.SetDataDir(dataDir)
	k.SetCheckpointConfig(checkpointCfg)
	k.SetGcConfig(gcCfg)
	k.SetRawCaptureConfig(rawCaptureCfg)
	// Seed pidCounter from all per-project data dirs BEFORE LoadHistory /
	// LoadSuspendedFromDisk so NewProcess draws unique PIDs after restart.
	for _, projDir := range kernel.AllBaseDirs(dataDir) {
		if err := kernel.SeedPIDCounterFromDisk(projDir); err != nil {
			fmt.Fprintf(os.Stderr, "[kernel] warn: seed pid counter from %s: %v\n", projDir, err)
		}
	}
	if err := k.LoadHistory(); err != nil {
		fmt.Fprintf(os.Stderr, "[kernel] warn: load process history: %v\n", err)
	}
	// Recall cross-process search index (Story 35.4). Wired BEFORE
	// LoadSuspendedFromDisk/AutoResumeDaemonShutdown so resumed processes
	// can never commit memory ahead of memStore.SetRecallIndex (Story 35.8
	// review: startup-window writes would silently skip indexing).
	//
	// Story 72.4 — declared out here (nil when recall is disabled) so the
	// shutdown path below can persist the index. Never move the save into a
	// defer: runDaemon's early-return error paths abort before the index is
	// built, and saving a half-built index there would be both useless and slow.
	var recallIdx *kernelmemory.RecallIndex
	recallIndexPath := filepath.Join(dataDir, "recall", "index.json")
	if memStore != nil && memoryCfg.Recall.Enabled {
		recallIdx = kernelmemory.NewRecallIndex()
		recallIdx.SetDefaultMaxResults(memoryCfg.Recall.MaxResults)
		k.SetRecallIndex(recallIdx)

		// Story 72.4 — restore the persisted index instead of cold-scanning every
		// steps.jsonl on disk (measured 8.32 s → 145.8 ms on an 11 GB corpus).
		// Any load failure is a silent fall back to the full scan: a missing or
		// corrupt index.json must never block daemon startup.
		baseDirs := kernel.AllBaseDirs(dataDir)
		stepsDirs := make([]string, 0, len(baseDirs))
		for _, projBaseDir := range baseDirs {
			stepsDirs = append(stepsDirs, filepath.Join(projBaseDir, "steps"))
		}
		switch err := recallIdx.LoadIndex(recallIndexPath); {
		case err == nil:
			// Entries whose steps.jsonl grew (a resumed process kept writing) or
			// vanished (gc / manual rm) must be dropped here — otherwise the
			// `indexed` map makes the skip permanent and their newer steps stay
			// invisible for the rest of the index's life.
			if purged := recallIdx.InvalidateStale(stepsDirs); purged > 0 {
				fmt.Fprintf(os.Stderr, "[recall] invalidated %d stale/removed process(es) from persisted index\n", purged)
			}
		case errors.Is(err, os.ErrNotExist):
			// First run, or the previous daemon was killed before it could save.
		default:
			fmt.Fprintf(os.Stderr, "[recall] warn: load persisted index (falling back to full scan): %v\n", err)
		}

		// Start background index build across all project step directories.
		// Restored entries are skipped in microseconds; only new/invalidated ones
		// are parsed. Ready() flips once, after every directory is done.
		recallIdx.BuildAllFromDisksAsync(stepsDirs, kernelmemory.DefaultIndexBuildConcurrency)

		// Story 35.8 — index MEMORY.md § entries (global + per-project)
		recallIdx.IndexMemoryFile(kernelmemory.MemorySourceKeyGlobal, filepath.Join(globalDir, "memory", "MEMORY.md"))
		for _, projBaseDir := range kernel.AllBaseDirs(dataDir) {
			recallIdx.IndexMemoryFile(kernelmemory.MemorySourceKeyForBaseDir(projBaseDir), filepath.Join(projBaseDir, "memory", "MEMORY.md"))
		}
		memStore.SetRecallIndex(recallIdx)

		// Register /dev/memory/recall VFS device
		var recallCaller kernelmemory.LLMCaller
		if memoryCfg.Writeback.Enabled {
			// Reuse the writeback LLM adapter for recall summarization
			recallCaller = newMemoryLLMCaller(driverReg, providersCfg, memoryCfg.Writeback.Model)
		}
		recallDriver := driversmemory.NewRecallDriver(recallIdx, recallCaller)
		_ = devReg.RegisterWithDriver("/dev/memory/recall", driversmemory.RecallFileFactory(recallDriver), recallDriver)
	}

	// Skill dynamic management (Story 35.5), in the project of the calling process
	if memoryCfg.Skills.DynamicManage {
		skillDriver := driverskills.NewProjectSkillManageDriver(k.CheckDeclaredTools)
		_ = devReg.RegisterWithDriver("/dev/skills/manage", driverskills.SkillManageFileFactory(skillDriver), skillDriver)

		if k.WritebackWorker() != nil {
			k.WritebackWorker().SetSkillWriter(skills.ProjectWriter{})
		}
	}

	recordBaseDir := filepath.Join(dataDir, "records")
	recordMgr := debug.NewRecordManager(recordBaseDir)
	k.SetRecordManager(recordMgr)

	if dir := spawnDir(); hasProjectImmuneConfig(dir) {
		fmt.Fprintf(os.Stderr, "[kernel] warn: the immune section of %s is ignored: it applies to all projects and belongs in %s\n",
			filepath.Join(dir, ".rnix", "config.yaml"), globalConfigPath)
	}

	// Initialize reputation and synergy matrix (Story 21.3, 21.5)
	reputationDir := filepath.Join(dataDir, "reputation")
	reputationStore := kernel.NewReputationStore(reputationDir)
	synergyMatrix := kernel.NewSynergyMatrix(reputationDir)

	// Story 51.4 AR-1+EM-1: wire reputation/synergy into stem skill reranking.
	// Unconditional (not gated on immune Enabled) — reputation/synergy are
	// independent infrastructure that should collect data and influence stem
	// selection even when the immune system is disabled.
	k.SetReputationStoreForStem(reputationStore)
	k.SetSynergyMatrixForStem(synergyMatrix)
	k.SetStemEpsilon(0.1)

	// Differentiation memory persistence (Story 51.1): replay differentiation
	// paths (intent → skills) from disk and persist new Records, so stem-agent
	// "accumulated adaptation" survives daemon restarts instead of resetting to
	// keyword matching on every restart (audit AR-3). Co-located here (not at the
	// stem-matcher assembly above) because it needs the data directory. On load
	// failure, fall back to pure in-memory — never panic or block daemon startup.
	// Logic lives in assembleDiffMemory so AC7 has direct regression coverage.
	if kFlags.DiffMemory {
		k.SetDiffMemory(assembleDiffMemory(dataDir))
	}

	// Initialize immune daemon (Story 22.1) — conditional on config + feature flags
	var immuneDaemon *kernel.ImmuneDaemon
	if immuneCfg.Enabled && kFlags.Immune {
		immuneDir := filepath.Join(dataDir, "immune")
		immuneStore := kernel.NewImmuneStore(immuneDir)
		immuneDaemon = kernel.NewImmuneDaemon(immuneStore, immuneCfg)

		if err := immuneDaemon.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "[kernel] warn: immune daemon start failed: %v\n", err)
		} else {
			modeStr := "enforce mode"
			if immuneCfg.WarnOnly {
				modeStr = "warn-only mode"
			}
			fmt.Fprintf(os.Stderr, "[immune] started (%s)\n", modeStr)
		}
		k.SetImmuneDaemon(immuneDaemon)

		// Story 22.2: set suspendFn after kernel is available (to call Kill with SIGPAUSE)
		// Story 66.3: attribute the enforcement suspend to the immune watchdog.
		immuneDaemon.SetSuspendFunc(func(pid types.PID) error {
			return k.KillWithOrigin(pid, types.SIGPAUSE,
				kernel.KillAttribution{Origin: types.KillOriginWatchdog, Requester: "immune"})
		})

		// Story 51.3 (EM-2): wire reputation store + migration function so
		// supervisor fault migration can actually find candidates and spawn
		// a replacement agent (breaking the second activation gap where
		// migrateFn was nil even with a populated similarity matrix).
		immuneDaemon.SetReputationStore(reputationStore)
		immuneDaemon.SetMigrateFunc(func(intent, agentName string, contextMessages []string) (types.PID, error) {
			agentInfo, err := agentLoader.Load(agentName)
			if err != nil {
				return 0, fmt.Errorf("load agent %q for migration: %w", agentName, err)
			}
			return k.Spawn(intent, agentInfo, kernel.SpawnOpts{})
		})
	}

	// Initialize span persistence (Story 15.1)
	traceBaseDir := filepath.Join(dataDir, "traces")
	k.SetSpanWriter(debug.NewSpanWriter(traceBaseDir))

	// Initialize heartbeat monitor (Story 30.6)
	hm := kernel.NewHeartbeatMonitor(k, 30*time.Second)
	k.SetHeartbeatMonitor(hm)
	hm.Start()

	srv.SetKernel(k)
	srv.SetContextManager(ctxMgr)
	srv.SetSkillLoader(skillLoader)
	srv.SetReputationStore(reputationStore)
	srv.SetSynergyMatrix(synergyMatrix)
	srv.SetImmuneDaemon(immuneDaemon)
	srv.SetGlobalConfig(globalConfig)
	srv.SetGlobalProvidersRaw(globalProvidersRaw)
	srv.SetFeatureProfile(string(featureProfile), map[string]bool{
		"planning":       featureFlags.Planning,
		"replan":         featureFlags.Replan,
		"specialize":     featureFlags.Specialize,
		"discover_skill": featureFlags.DiscoverSkill,
		"spawn":          featureFlags.Spawn,
		"diff_memory":    featureFlags.DiffMemory,
		"stem_matcher":   featureFlags.StemMatcher,
		"immune":         featureFlags.Immune,
		"compaction":     featureFlags.Compaction,
	})
	srv.SetProviderStatusFunc(func() []ipc.ProviderStatusWire {
		statuses := driverReg.HealthStatuses()
		wires := make([]ipc.ProviderStatusWire, len(statuses))
		for i, ps := range statuses {
			wires[i] = ipc.ProviderStatusWire{
				Name:   ps.Name,
				Driver: ps.Driver,
				Health: string(ps.Health),
			}
		}
		return wires
	})

	// Intent manager initialization (Story 19.1, normalized in Story 37.1)
	vfsCaller := intentdriver.NewVFSCaller(devReg, providersCfg.ResolveDefaultProvider())
	intentDecomposer := intent.NewDecomposer(vfsCaller)
	intentSpawner := &ipc.IntentKernelSpawner{
		SpawnFunc: func(ctx context.Context, node *intent.IntentNode) (types.PID, error) {
			opts := kernel.SpawnOpts{Model: node.Model, Provider: node.Provider}
			if cfg := intentdriver.ProjectConfigFromContext(ctx); cfg != nil {
				if pc, ok := cfg.(*config.ProjectConfig); ok {
					opts.ProjectConfig = pc
				}
			}
			var callerProvider, callerModel string
			if cpInfo, ok := intentdriver.CallerProcessInfoFromContext(ctx); ok {
				opts.ParentPID = cpInfo.PID
				opts.Depth = cpInfo.Depth + 1
				if caller, ok := k.GetProcess(cpInfo.PID); ok {
					callerProvider, callerModel = caller.Provider, caller.Model
					limits := k.ChildLimits(caller)
					opts.AllowedDevices, opts.AllowedTools, opts.DeniedDevices = limits.AllowedDevices, limits.AllowedTools, limits.DeniedDevices
				}
			}
			var agentInfo *agents.AgentInfo
			if node.Agent != "" {
				// Without its agent the task would run without the agent's limits.
				var err error
				if agentInfo, err = loadProjectAgent(node.Agent, opts.ProjectConfig, agentLoader.Load); err != nil {
					return 0, fmt.Errorf("load agent %q: %w", node.Agent, err)
				}
			}
			// F3 (model routing 401): inherit the caller's provider/model when the
			// node leaves them unset, and route a bare provider-name-as-model to
			// that provider — see resolveChildSpawnRouting.
			knownProviders := make([]string, len(providersCfg.Providers))
			for i, p := range providersCfg.Providers {
				knownProviders[i] = p.Name
			}
			opts.Provider, opts.Model = resolveChildSpawnRouting(opts.Provider, opts.Model, callerProvider, callerModel, knownProviders)
			if !slices.Contains(opts.DeniedDevices, "/dev/intent") {
				opts.DeniedDevices = append(opts.DeniedDevices, "/dev/intent")
			}
			opts.MaxTurns = intentCfg.MaxSteps
			opts.MaxTokens = intentCfg.MaxTokens
			// F4: prepend completed upstream dependency results so sequential
			// sub-tasks (list → call → write-result) see prior output.
			spawnIntent := node.Intent
			if node.Context != "" {
				spawnIntent = node.Context + "\n---\nCurrent task: " + node.Intent
			}
			pid, err := k.Spawn(spawnIntent, agentInfo, opts)
			return pid, err
		},
		UUIDFunc: func(pid types.PID) string {
			if p, ok := k.GetProcess(pid); ok {
				return p.UUID
			}
			return ""
		},
		FindFunc: func(uuid string) (types.PID, bool) {
			p, ok := k.GetProcessByUUID(uuid)
			if !ok {
				return 0, false
			}
			state := p.GetState()
			return p.PID, state != types.StateZombie && state != types.StateDead
		},
		AwaitFunc: func(ctx context.Context, uuid string) (intent.ExitStatus, bool) {
			p, es, found := k.WaitUUID(ctx, uuid)
			if !found {
				return intent.ExitStatus{}, false
			}
			// A task that suspended itself counts as failed. End it: nothing would
			// use its result if it were resumed.
			if p != nil && p.GetState() == types.StateSuspended {
				_ = k.KillWithOrigin(p.PID, types.SIGKILL,
					kernel.KillAttribution{Origin: types.KillOriginWatchdog, Requester: "intent-reconciler"})
			}
			return intent.ExitStatus{Code: es.Code, Reason: es.Reason, Result: es.Result, Err: es.Err, Permanent: exitIsPermanent(es)}, true
		},
		KeepOnCancelFunc: func(ctx context.Context) bool {
			caller, ok := intentdriver.CallerProcessInfoFromContext(ctx)
			if !ok {
				return false
			}
			p, ok := k.GetProcess(caller.PID)
			return ok && p.IsSuspendRequested()
		},
		KillFunc: func(pid types.PID) error {
			return k.KillWithOrigin(pid, types.SIGKILL,
				kernel.KillAttribution{Origin: types.KillOriginWatchdog, Requester: "intent-reconciler"})
		},
	}
	reconcilerCfg := intent.DefaultReconcilerConfig()
	reconcilerCfg.DefaultTimeout = intentCfg.Timeout
	reconcilerCfg.DefaultMaxRetries = intentCfg.MaxAttempts
	intentMgr := intent.NewManager(intentDecomposer, intentSpawner, reconcilerCfg)
	if err := intentMgr.OpenStore(filepath.Join(dataDir, "intents"), intentCfg.HistoryMax); err != nil {
		fmt.Fprintf(os.Stderr, "[kernel] warn: intents are not saved: %v\n", err)
	}
	srv.SetIntentManager(ipc.NewIntentManagerAdapter(intentMgr))

	// /dev/intent VFS device (Story 37.1)
	intentDrv := intentdriver.NewDriver(intentMgr)
	intentDrv.CallerUUID = intentSpawner.UUIDFunc
	if err := devReg.RegisterWithDriver("/dev/intent", intentdriver.FileFactory(intentDrv), intentDrv); err != nil {
		return fmt.Errorf("register /dev/intent: %w", err)
	}

	// /dev/tty (Story 33-2) — user interaction via ask_user callback through IPC
	askUser := func(ctx context.Context, questions []tty.Question) ([]tty.Answer, error) {
		questionsJSON, err := json.Marshal(questions)
		if err != nil {
			return nil, fmt.Errorf("marshal questions: %w", err)
		}
		pid, pidErr := extractAskUserPID(ctx)
		if pidErr != nil {
			return nil, pidErr
		}
		requestID := fmt.Sprintf("ask-%d-%d", pid, time.Now().UnixNano())

		// Run OnAskUser in a goroutine so we can select on ctx.Done()
		type askResult struct {
			data []byte
			err  error
		}
		resultCh := make(chan askResult, 1)
		go func() {
			data, err := srv.CallbackMux().OnAskUser(pid, requestID, questionsJSON)
			resultCh <- askResult{data, err}
		}()

		select {
		case res := <-resultCh:
			if res.err != nil {
				return nil, res.err
			}
			var answers []tty.Answer
			if err := json.Unmarshal(res.data, &answers); err != nil {
				return nil, fmt.Errorf("unmarshal answers: %w", err)
			}
			return answers, nil
		case <-ctx.Done():
			return nil, fmt.Errorf("process cancelled while waiting for user response: %w", ctx.Err())
		}
	}
	ttyDriver := tty.NewDriver(askUser)
	intentDrv.ApprovePlan = func(ctx context.Context, caller types.PID, tree *intent.IntentTree) error {
		if info, err := k.GetProcInfo(caller); err != nil || !strings.HasPrefix(info.Intent, intentdriver.ConfirmPlanPrefix) {
			return nil
		}
		return approvePlan(ctx, tree, askUser)
	}
	_ = devReg.RegisterWithDriver("/dev/tty", tty.FileFactory(ttyDriver), ttyDriver)

	// /dev/cron (Story 33-2) — scheduled recurring jobs
	cronDataDir := filepath.Join(dataDir, "cron")
	cronRuns := xsync.NewSyncMap[types.PID, string]() // PID → UUID, which survives a resume
	cronDriver := cron.NewDriver(cronDataDir, func(job cron.CronJob) (types.PID, error) {
		opts := kernel.SpawnOpts{AllowedDevices: job.AllowedDevices, AllowedTools: job.AllowedTools, DeniedDevices: job.DeniedDevices}
		if job.ProjectDir != "" {
			pc, err := srv.LoadProjectConfig(job.ProjectDir)
			if err != nil {
				return 0, fmt.Errorf("cron: load project %s: %w", job.ProjectDir, err)
			}
			opts.ProjectConfig = pc
		}
		agentInfo, err := loadProjectAgent(job.Agent, opts.ProjectConfig, agentLoader.Load)
		if err != nil {
			return 0, fmt.Errorf("cron: load agent %q: %w", job.Agent, err)
		}
		pid, err := k.Spawn(job.Prompt, agentInfo, opts)
		if err == nil {
			if proc, ok := k.GetProcess(pid); ok {
				cronRuns.Store(pid, proc.UUID)
			}
			go func() { _, _ = k.Wait(pid) }() // nobody else collects the result
		}
		return pid, err
	})
	cronDriver.SetLimitsFunc(func(job *cron.CronJob) error {
		creator, ok := k.GetProcess(job.CreatorPID)
		if !ok {
			return fmt.Errorf("creating process %d not found", job.CreatorPID)
		}
		limits := k.ChildLimits(creator)
		job.AllowedDevices, job.AllowedTools, job.DeniedDevices = limits.AllowedDevices, limits.AllowedTools, limits.DeniedDevices
		return nil
	})
	cronDriver.SetRunningFunc(func(pid types.PID) bool {
		uuid, ok := cronRuns.Load(pid)
		if !ok {
			return false
		}
		if proc, ok := k.GetProcessByUUID(uuid); ok {
			if s := proc.GetState(); s != types.StateZombie && s != types.StateDead {
				return true
			}
		}
		cronRuns.Delete(pid)
		return false
	})
	_ = devReg.RegisterWithDriver("/dev/cron", cron.FileFactory(cronDriver), cronDriver)
	defer cronDriver.Close()
	srv.SetKeepAliveFunc(cronDriver.HasJobs)

	procFS := vfs.NewProcFS(k, ctxMgr)
	_ = devReg.Register("/proc", procFS.FileFactory())

	// Everything a process can use is registered now. From here on processes may
	// run, so nothing below may register devices or change kernel wiring.
	if err := srv.Listen(socketPath); err != nil {
		return fmt.Errorf("daemon: listen failed: %w", err)
	}

	// Resumed tasks need a graceful stop, so handle signals before resuming.
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	stopRequested := watchDaemonSignals(sigCh, func() {
		fmt.Fprintln(os.Stderr, "\n[daemon] forced exit")
		os.Exit(1)
	})

	// Story 44.3 — reload Suspended placeholders from disk so daemon restart
	// preserves the user's pause state without auto-resuming. Failure here is
	// non-fatal: dashboard / top will simply not show the placeholders.
	if loaded, lerr := k.LoadSuspendedFromDisk(); lerr != nil {
		fmt.Fprintf(os.Stderr, "[kernel] warn: load suspended placeholders: %v\n", lerr)
	} else if loaded > 0 {
		fmt.Fprintf(os.Stderr, "[kernel] reloaded %d suspended placeholder(s) — use 'rnix resume <uuid>' to wake\n", loaded)
	}

	// Auto-resume processes that were suspended by daemon shutdown (not user-initiated).
	if autoResumed := k.AutoResumeDaemonShutdown(); autoResumed > 0 {
		fmt.Fprintf(os.Stderr, "[kernel] auto-resumed %d process(es) suspended by daemon shutdown\n", autoResumed)
	}
	// Only informs, and reads the whole history: clients need not wait for it.
	go func() {
		if resumable, rerr := k.ListResumable(); rerr != nil {
			fmt.Fprintf(os.Stderr, "[kernel] warn: list resumable: %v\n", rerr)
		} else if n := len(resumable); n > 0 {
			fmt.Fprintf(os.Stderr, "[kernel] Found %d resumable process(es), run 'rnix ps -a'\n", n)
		}
	}()

	// Story 42.5 — disk gc background loop. Lives for the daemon lifetime;
	// cancelled when gcDaemonCancel fires below at shutdown. Disabled config
	// (both retention dials 0) makes StartGcDaemon return immediately.
	gcDaemonCtx, gcDaemonCancel := context.WithCancel(context.Background())
	defer gcDaemonCancel()
	go k.StartGcDaemon(gcDaemonCtx)

	// Story 66.5 — OS process-group reconcile loop. Periodically reaps CLI-agent
	// subprocesses (self-tagged with RNIX_PROC_UUID) that outlived their rnix
	// owner (daemon crash / cross-restart residue). Linux-only; no-op elsewhere.
	// Lives for the daemon lifetime; cancelled at shutdown.
	reconcileCtx, reconcileCancel := context.WithCancel(context.Background())
	defer reconcileCancel()
	go k.StartOSReconcileDaemon(reconcileCtx)

	if err := cronDriver.LoadAndStart(); err != nil {
		fmt.Fprintf(os.Stderr, "[kernel] warn: cron load failed: %v\n", err)
	}

	// Clients that connected since Listen are waiting in the backlog; they first
	// see the daemon with its tasks already resumed.
	srv.Serve()

	// Story 45.1 AC#4 — daemon startup banner. Output AFTER Serve
	// starts (so the banner is a deterministic signal "daemon is ready to
	// accept IPC") and BEFORE Bootstrap (so downstream tail -F can grep
	// commit= without waiting for every init service to come online). The
	// banner is a single stderr line; existing [init] ✓ output is preserved.
	bv, bc, bd, _ := buildVersionInfo()
	fmt.Fprintf(os.Stderr, "[rnix] starting daemon version=%s commit=%s built=%s pid=%d socket=%s\n",
		defaultIfEmpty(bv, "0.0.0"),
		defaultIfEmpty(bc, "unknown"),
		defaultIfEmpty(bd, "unknown"),
		os.Getpid(),
		socketPath)

	// Init bootstrap sequence (Story 10.5)
	// Daemon bootstrap is global-only: read <globalDir>/init.yaml, never a
	// project-level .rnix/init.yaml (the daemon is shared across projects).
	initCfg, err := loadInitConfig(globalDir)
	if err != nil {
		srv.Shutdown()
		srv.Wait()
		k.Shutdown()
		os.Remove(socketPath)
		return fmt.Errorf("daemon: init config error: %w", err)
	}
	initResult, err := kernel.Bootstrap(k, initCfg, agentLoader.Load)
	if err != nil {
		srv.Shutdown()
		srv.Wait()
		k.Shutdown()
		os.Remove(socketPath)
		return fmt.Errorf("daemon: bootstrap failed: %w", err)
	}
	for _, svc := range initResult.Started {
		fmt.Fprintf(os.Stderr, "[init] \u2713 %s\n", svc)
	}
	for _, warn := range initResult.Warnings {
		fmt.Fprintf(os.Stderr, "[init] \u26a0 %s\n", warn)
	}

	select {
	case <-stopRequested:
		fmt.Fprintln(os.Stderr, "[daemon] shutting down...")
		srv.Shutdown()
	case <-srv.Done():
	}

	k.Shutdown()
	immuneDaemon.Stop()
	srvDone := make(chan struct{})
	go func() { srv.Wait(); close(srvDone) }()
	select {
	case <-srvDone:
	case <-time.After(10 * time.Second):
		log.Println("[daemon] srv.Wait timed out after 10s — forcing exit")
	}

	// Story 72.4 — persist the recall index so the next start skips the full
	// cold scan. Runs after srv.Wait so no request can still be mutating the
	// index. Best effort by design: a save failure must not change the exit code
	// or hold up shutdown, and a daemon killed with SIGKILL simply cold-scans
	// next time (the fingerprint check makes a stale index safe, never wrong).
	if recallIdx != nil {
		if err := recallIdx.SaveIndex(recallIndexPath); err != nil {
			fmt.Fprintf(os.Stderr, "[recall] warn: save index: %v\n", err)
		}
	}
	// Only remove the socket if we still own it (PID file matches our PID): a
	// daemon with another data directory may have taken it over.
	pidPath := filepath.Join(filepath.Dir(socketPath), "rnix.pid")
	if data, err := os.ReadFile(pidPath); err == nil {
		if pidStr := strings.TrimSpace(string(data)); pidStr == strconv.Itoa(os.Getpid()) {
			os.Remove(socketPath)
			os.Remove(pidPath)
		}
	} else {
		os.Remove(socketPath)
	}

	return nil
}

// loadProjectAgent prefers the agent definition of the project over the global one.
func loadProjectAgent(name string, pc *config.ProjectConfig, global func(string) (*agents.AgentInfo, error)) (*agents.AgentInfo, error) {
	if pc == nil || pc.AgentLoader == nil {
		return global(name)
	}
	loaded, err := pc.AgentLoader(name)
	if err != nil {
		return nil, err
	}
	info, ok := loaded.(*agents.AgentInfo)
	if !ok {
		return nil, fmt.Errorf("unexpected agent type %T", loaded)
	}
	return info, nil
}

// spawnDir returns the directory agents started from here work in: the project
// root, or the current directory outside a project. Without it their tools would
// run wherever the daemon happened to be started.
func spawnDir() string {
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	if dir, err := config.ProjectDir(cwd); err == nil && dir != "" {
		return dir
	}
	return cwd
}

// watchDaemonSignals is the only receiver of sigCh. The returned channel closes on
// the first signal, whenever the daemon gets around to looking; the second calls
// force.
func watchDaemonSignals(sigCh <-chan os.Signal, force func()) <-chan struct{} {
	stop := make(chan struct{})
	go func() {
		<-sigCh
		close(stop)
		<-sigCh
		force()
	}()
	return stop
}

// diffMemoryMaxEntries caps the daemon's differentiation-memory store; once
// exceeded, the lowest-HitCount / oldest entry is evicted (kernel.evictOne).
const diffMemoryMaxEntries = 256

// assembleDiffMemory builds the kernel's differentiation-memory store for the
// daemon (Story 51.1 / audit AR-3). It wires the store to on-disk persistence at
// <dataDir>/diffmemory/diffmemory.json so stem-agent "accumulated
// adaptation" (intent → skills) survives daemon restarts instead of resetting to
// keyword matching every boot.
//
// On load failure it warns to stderr and falls back to a pure in-memory store: a
// corrupt or unreadable persistence file must never panic or block daemon
// startup. The returned store is always non-nil and ready to use.
func assembleDiffMemory(dataDir string) *kernel.DiffMemory {
	diffMemoryPath := filepath.Join(dataDir, "diffmemory", "diffmemory.json")
	diffMemory, err := kernel.NewDiffMemoryWithPersistence(diffMemoryMaxEntries, diffMemoryPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[kernel] warn: load diff memory persistence: %v; falling back to in-memory\n", err)
		return kernel.NewDiffMemory(diffMemoryMaxEntries)
	}
	return diffMemory
}

// loadInitConfig resolves the daemon's bootstrap init configuration. The daemon
// is a single per-user process shared across ALL projects (one socket), so its
// bootstrap — init-time services + supervisor trees — is a GLOBAL concern and is
// read ONLY from <globalDir>/init.yaml. It deliberately does NOT read any
// project-level (.rnix/init.yaml) file: which project happens to auto-start the
// daemon is nondeterministic, so binding daemon bootstrap to a CWD-relative
// project config would be both surprising and fragile (a malformed project file
// would brick the shared daemon). Project-scoped config — agents, skills, MCP
// servers, env — is resolved per-spawn instead, not at daemon bootstrap.
func loadInitConfig(globalDir string) (*kernel.InitConfig, error) {
	globalInit := filepath.Join(globalDir, "init.yaml")
	if _, err := os.Stat(globalInit); err == nil {
		return kernel.LoadInitConfig(globalInit)
	}

	// No global init.yaml: use default empty config.
	return kernel.DefaultInitConfig(), nil
}

// llmExtractorAdapter adapts an llm.LLMDriver to the web.ContentExtractor
// interface, enabling web_fetch to process content+prompt through a secondary
// model (following CC's queryHaiku pattern).
type llmExtractorAdapter struct {
	driver llm.LLMDriver
	model  string
}

func (a *llmExtractorAdapter) Extract(ctx context.Context, content, prompt string) (string, error) {
	modelPrompt := web.MakeSecondaryModelPrompt(content, prompt)
	resp, err := a.driver.Call(ctx, llm.LLMRequest{
		Intent:    modelPrompt,
		Model:     a.model,
		MaxTokens: 4000,
	})
	if err != nil {
		return "", err
	}
	if resp.Content == "" {
		return "", fmt.Errorf("empty response from secondary model")
	}
	return resp.Content, nil
}

// providersWithKey leaves out the providers whose API key is not in the daemon's
// environment. It may be in the .env file of a project, so there is nothing to
// check yet.
func providersWithKey(cfg *llm.ProvidersConfig) *llm.ProvidersConfig {
	checked := *cfg
	checked.Providers = slices.DeleteFunc(slices.Clone(cfg.Providers), func(p llm.ProviderConfig) bool {
		return p.APIKeyEnv != "" && os.Getenv(p.APIKeyEnv) == ""
	})
	return &checked
}

func hasProjectImmuneConfig(projectDir string) bool {
	data, err := os.ReadFile(filepath.Join(projectDir, ".rnix", "config.yaml"))
	if err != nil {
		return false
	}
	var parsed struct {
		Immune map[string]any `yaml:"immune"`
	}
	return yaml.Unmarshal(data, &parsed) == nil && parsed.Immune != nil
}

// searchRegistries holds the /dev/web search backends of each project.
type searchRegistries struct {
	globalDir string
	client    *http.Client
	built     *xsync.SyncMap[string, func() *web.SearchBackendRegistry]
}

func newSearchRegistries(globalDir string) *searchRegistries {
	return &searchRegistries{
		globalDir: globalDir,
		client:    web.NewSearchClient(),
		built:     xsync.NewSyncMap[string, func() *web.SearchBackendRegistry](),
	}
}

// forProject returns the search backends for processes of projectDir, reading its
// configuration on first use. An empty projectDir means the global configuration.
func (r *searchRegistries) forProject(projectDir string) *web.SearchBackendRegistry {
	build, _ := r.built.LoadOrStore(projectDir, sync.OnceValue(func() *web.SearchBackendRegistry {
		return r.build(projectDir)
	}))
	return build()
}

// build uses web-search.yaml of the project or else the global one, and without
// either picks a backend by the API keys that are set. Keys come from the .env
// files of the project first, then from the environment.
func (r *searchRegistries) build(projectDir string) *web.SearchBackendRegistry {
	var dotenvVars map[string]string
	if projectDir != "" {
		var err error
		if dotenvVars, err = config.LoadDotenvDir(projectDir, os.Getenv("RNIX_ENV")); err != nil {
			log.Printf("[web] warning: loading project .env failed: %v", err)
		}
	}
	opts := web.BuildOpts{EnvLookup: config.NewEnvLookup(dotenvVars), HTTPClient: r.client}

	cfg, err := web.LoadWebSearchConfig(r.globalDir, projectDir)
	if err != nil {
		log.Printf("[web] warning: web-search.yaml load failed: %v (falling back to env auto-detect)", err)
		cfg = nil
	}
	if cfg == nil {
		return web.BuildRegistryAuto(opts)
	}
	registry := web.BuildRegistryFromConfig(cfg, opts)
	if name, ok := registry.DefaultName(); ok {
		log.Printf("[web] search backend configured from web-search.yaml: %s", name)
	}
	return registry
}

// newLLMExtractor creates a ContentExtractor from the default LLM provider.
// Returns nil if no suitable provider is available.
func newLLMExtractor(driverReg *llm.DriverRegistry, cfg *llm.ProvidersConfig) web.ContentExtractor {
	providerName := cfg.ResolveDefaultProvider()
	driver, ok := driverReg.Get(providerName)
	if !ok {
		return nil
	}
	for _, p := range cfg.Providers {
		if p.Name == providerName && llm.IsCLIDriver(p.Driver) {
			// A CLI provider is a full agent with its own tools. It must not be
			// started on the text of an arbitrary web page.
			return nil
		}
	}
	// Use the provider's default model — the provider config should point to
	// a fast model suitable for utility calls.
	return &llmExtractorAdapter{driver: driver, model: driver.Info().DefaultModel}
}

// newMemoryLLMCaller returns the LLM used to extract and summarize memories: the
// default provider, with model if one is configured. It returns nil if there is
// none or if it is a CLI provider, which is a full agent with its own tools and
// must not be started on recorded conversations (see newLLMExtractor).
func newMemoryLLMCaller(driverReg *llm.DriverRegistry, cfg *llm.ProvidersConfig, model string) kernelmemory.LLMCaller {
	if cfg == nil {
		return nil
	}
	name := cfg.ResolveDefaultProvider()
	for _, p := range cfg.Providers {
		if p.Name == name && llm.IsCLIDriver(p.Driver) {
			return nil
		}
	}
	return &writebackLLMAdapter{driverReg: driverReg, model: model, defaultProvider: name}
}

// writebackLLMAdapter adapts an llm.DriverRegistry to the kernelmemory.LLMCaller
// interface for async writeback knowledge extraction (Story 35.3).
type writebackLLMAdapter struct {
	driverReg       *llm.DriverRegistry
	model           string
	defaultProvider string
}

func (a *writebackLLMAdapter) Call(ctx context.Context, systemPrompt, userPrompt string, maxTokens int) (string, error) {
	driver, ok := a.driverReg.Get(a.defaultProvider)
	if !ok {
		return "", fmt.Errorf("LLM provider %q not found for writeback", a.defaultProvider)
	}
	resp, err := driver.Call(ctx, llm.LLMRequest{
		Model:        a.model, // "" = the provider's default model
		Intent:       userPrompt,
		SystemPrompt: systemPrompt,
		MaxTokens:    maxTokens,
	})
	if err != nil {
		return "", err
	}
	return resp.Content, nil
}

func main() {
	if err := rootCmd.Execute(); err != nil {
		os.Exit(2)
	}
	if exitCode != 0 {
		os.Exit(exitCode)
	}
}
