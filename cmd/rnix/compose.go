package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/rnixai/rnix/agents"
	"github.com/rnixai/rnix/compose"
	"github.com/rnixai/rnix/drivers/mcp"
	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/internal/ui"
	"github.com/rnixai/rnix/internal/xsync"
	"github.com/rnixai/rnix/ipc"
	"github.com/rnixai/rnix/kernel"
	"github.com/rnixai/rnix/skills"
	"github.com/rnixai/rnix/vfs"
	"github.com/spf13/cobra"
)

var composeCmd = &cobra.Command{
	Use:   "compose",
	Short: "Multi-agent orchestration",
	Long:  "Manage multi-agent workflows defined in .rnix/compose.yaml.",
}

var composeUpCmd = &cobra.Command{
	Use:   "up",
	Short: "Start all agents defined in compose file",
	Long:  "Parse .rnix/compose.yaml, resolve dependencies, and spawn all agents in DAG order.",
	Example: `  rnix compose up                      # Use .rnix/compose.yaml in current directory
  rnix compose up -f my-workflow.yaml   # Use specified file
  rnix compose up --json                # JSON output mode`,
	RunE: runComposeUp,
}

var flagComposeFile string

var composeDownCmd = &cobra.Command{
	Use:   "down",
	Short: "Stop all agents defined in compose file",
	Long:  "Stop all running agents from the compose orchestration and release resources.",
	Example: `  rnix compose down                      # Stop agents from .rnix/compose.yaml
  rnix compose down -f my-workflow.yaml   # Stop agents from specified file
  rnix compose down --json                # JSON output mode`,
	RunE: runComposeDown,
}

var flagComposeDownFile string

func init() {
	composeUpCmd.Flags().StringVarP(&flagComposeFile, "file", "f", ".rnix/compose.yaml", "Compose file path")
	composeCmd.AddCommand(composeUpCmd)
	composeDownCmd.Flags().StringVarP(&flagComposeDownFile, "file", "f", ".rnix/compose.yaml", "Compose file path")
	composeCmd.AddCommand(composeDownCmd)
}

// ipcKernelSpawner adapts IPC Client to compose.KernelSpawner interface.
type ipcKernelSpawner struct {
	socketPath string
	projectDir string
	file       string // absolute path of the compose file
	waitChans  *xsync.SyncMap[types.PID, chan waitResult]
	results    *xsync.SyncMap[types.PID, string]
	tokens     *xsync.SyncMap[types.PID, int]
	spanIDs    *xsync.SyncMap[types.PID, types.SpanID]
	interrupt  *processInterrupter
}

type waitResult struct {
	status compose.ComposeExitStatus
	err    error
}

func newIPCKernelSpawner(socketPath, projectDir string) *ipcKernelSpawner {
	return &ipcKernelSpawner{
		socketPath: socketPath,
		projectDir: projectDir,
		waitChans:  xsync.NewSyncMap[types.PID, chan waitResult](),
		results:    xsync.NewSyncMap[types.PID, string](),
		tokens:     xsync.NewSyncMap[types.PID, int](),
		spanIDs:    xsync.NewSyncMap[types.PID, types.SpanID](),
		interrupt:  newProcessInterrupter(socketPath),
	}
}

func (s *ipcKernelSpawner) Spawn(intent string, agent *agents.AgentInfo, opts compose.ComposeSpawnOpts) (types.PID, error) {
	client, err := ipc.Dial(s.socketPath)
	if err != nil {
		return 0, fmt.Errorf("compose: ipc dial: %w", err)
	}

	req := ipc.SpawnRequest{
		Intent:          intent,
		Model:           opts.Model,
		Provider:        opts.Provider,
		ReasoningEffort: opts.ReasoningEffort,
		MaxTokens:       opts.MaxTokens,
		Tools:           opts.Tools,
		Skills:          opts.Skills,
		TraceID:         string(opts.TraceID),
		ParentSpanID:    string(opts.ParentSpanID),
		ProjectDir:      s.projectDir,
		RnixEnv:         os.Getenv("RNIX_ENV"),
		ComposeNode:     opts.ComposeNode,
		JudgedByCaller:  opts.JudgedByCaller,
		ComposeDeps:     opts.ComposeDeps,
		ComposeFile:     s.file,
		SystemPrompt:    opts.SystemPrompt,
	}
	if agent != nil {
		req.Agent = agent.Manifest.Name
	}

	type startResult struct {
		pid types.PID
		err error
	}
	startCh := make(chan startResult, 1)
	waitCh := make(chan waitResult, 1)

	go func() {
		defer client.Close()
		// Report the PID as soon as the process runs, not when it has ended:
		// until then nobody could wait for it or stop it.
		started := false
		start := func(pid types.PID) {
			if started {
				return
			}
			started = true
			s.waitChans.Store(pid, waitCh)
			s.interrupt.Track(pid)
			startCh <- startResult{pid: pid}
		}
		pid, final, spawnErr := client.SpawnAndWatch(req, func(ev ipc.StreamEvent) {
			var pp ipc.ProgressPayload
			if ev.Type == ipc.StreamProgress && json.Unmarshal(ev.Payload, &pp) == nil && pp.Event == "spawn" {
				start(pp.PID)
			}
		})
		if pid == 0 {
			startCh <- startResult{err: spawnErr}
			return
		}
		start(pid)
		s.interrupt.Done(pid)

		status := compose.ComposeExitStatus{}
		if final != nil {
			status.Code = final.ExitCode
			status.Reason = final.ExitReason
			if final.ErrorMessage != "" {
				status.Reason = final.ErrorMessage
			}
			if final.Result != "" {
				s.results.Store(pid, final.Result)
			}
			if final.TokensUsed > 0 {
				s.tokens.Store(pid, final.TokensUsed)
			}
			if final.SpanID != "" {
				s.spanIDs.Store(pid, types.SpanID(final.SpanID))
			}
		}
		waitCh <- waitResult{status: status, err: spawnErr}
	}()

	r := <-startCh
	return r.pid, r.err
}

func (s *ipcKernelSpawner) Wait(pid types.PID) (compose.ComposeExitStatus, error) {
	ch, ok := s.waitChans.Load(pid)
	if !ok {
		return compose.ComposeExitStatus{}, fmt.Errorf("compose: no wait channel for PID %d", pid)
	}

	wr := <-ch

	// Clean up
	s.waitChans.Delete(pid)

	return wr.status, wr.err
}

// Kill stops a node that ran out of time.
func (s *ipcKernelSpawner) Kill(pid types.PID) error {
	client, err := ipc.DialTimeout(s.socketPath, 2*time.Second)
	if err != nil {
		return err
	}
	defer client.Close()
	return client.Kill(pid, types.SIGTERM, types.KillOriginCompose)
}

func (s *ipcKernelSpawner) GetProcessResult(pid types.PID) (string, bool) {
	return s.results.Load(pid)
}

func (s *ipcKernelSpawner) GetSpanID(pid types.PID) (types.SpanID, bool) {
	return s.spanIDs.Load(pid)
}

func (s *ipcKernelSpawner) GetTokensUsed(pid types.PID) (int, bool) {
	return s.tokens.Load(pid)
}

// SeedHistorical injects a previously-completed node's result/tokens/spanID
// into the spawner's internal caches so subsequent calls to GetProcessResult /
// GetTokensUsed / GetSpanID return the historical values without requiring a
// fresh Spawn (Story 42.4). The compose engine uses this when resuming a DAG
// from a failed node: upstream nodes' outputs (loaded from procHistory) are
// seeded so downstream system-prompt construction works as if Execute() had
// run the upstream nodes fresh.
func (s *ipcKernelSpawner) SeedHistorical(pid types.PID, result string, tokens int, spanID types.SpanID) {
	if pid == 0 {
		return
	}
	if result != "" {
		s.results.Store(pid, result)
	}
	if tokens > 0 {
		s.tokens.Store(pid, tokens)
	}
	if spanID != "" {
		s.spanIDs.Store(pid, spanID)
	}
}

// newComposeEngine builds the engine with what the daemon would use: the agents
// and skills visible from the project, and the reputation of earlier runs.
func newComposeEngine(spec *compose.ComposeSpec, spawner compose.KernelSpawner, projectDir string) (*compose.Engine, error) {
	globalDir, err := config.GlobalDir()
	if err != nil {
		return nil, err
	}
	var agentDirs []string
	if projectDir != "" {
		agentDirs = append(agentDirs, filepath.Join(projectDir, ".rnix", "agents"))
	}
	agentDirs = append(agentDirs, filepath.Join(globalDir, "agents"))
	var skillDirs []string
	for _, scope := range config.ResolveSkillScopes(projectDir) {
		skillDirs = append(skillDirs, scope.Path)
	}

	loadMCP := func(dir string) *mcp.MCPGlobalConfig {
		path := filepath.Join(dir, "mcp.yaml")
		if _, err := os.Stat(path); err != nil {
			return nil
		}
		cfg, err := mcp.LoadMCPConfig(path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[compose] warn: failed to load %s: %v\n", path, err)
			return nil
		}
		return cfg
	}
	mcpCfg := loadMCP(globalDir)
	if projectDir != "" {
		mcpCfg = mcp.MergeGlobalConfig(mcpCfg, loadMCP(filepath.Join(projectDir, ".rnix")))
	}
	loader := agents.NewAgentLoader(agentDirs, skills.NewSkillLoader(skillDirs), mcpCfg)

	var reputation *kernel.ReputationStore
	if dataDir, err := config.DataDir(); err == nil {
		reputation = kernel.NewReputationStore(filepath.Join(dataDir, "reputation"))
	}
	return compose.NewEngineWithReputation(spec, spawner, loader.Load, reputation)
}

// runComposeUp implements the `rnix compose up` command.
func runComposeUp(cmd *cobra.Command, args []string) error {
	mode := resolveOutputMode()
	renderer := ui.NewRenderer(os.Stdout, mode)
	ui.InitStyles(renderer.Profile)

	// 1. Parse compose file
	spec, err := compose.ParseFile(flagComposeFile)
	if err != nil {
		outputError(renderer, mode, "compose", err.Error(),
			"compose file parse failed", "check .rnix/compose.yaml syntax")
		exitCode = 2
		return nil
	}

	// 2. Connect to daemon
	daemonClient, err := ipc.EnsureDaemon()
	if err != nil {
		outputError(renderer, mode, "daemon", err.Error(),
			"daemon startup failed", "check if rnix is installed correctly")
		exitCode = 2
		return nil
	}
	defer daemonClient.Close()

	socketPath := ipc.SocketPath()

	// 3. Discover project directory
	cwd, _ := os.Getwd()
	projectDir, _ := config.ProjectDir(cwd)

	// 4. Create IPC KernelSpawner adapter
	spawner := newIPCKernelSpawner(socketPath, cmp.Or(projectDir, cwd))
	spawner.file = newComposeScope(flagComposeFile).file

	// 5. Create Engine
	engine, err := newComposeEngine(spec, spawner, projectDir)
	if err != nil {
		outputError(renderer, mode, "compose", err.Error(),
			"compose engine creation failed", "check .rnix/compose.yaml for circular dependencies")
		exitCode = 2
		return nil
	}

	// 6. Set up signal handling
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	defer watchInterrupts(func() {
		if mode != ui.ModeJSON && mode != ui.ModeQuiet {
			prefix := ui.KernelStyle.Render("[compose]")
			fmt.Fprintf(renderer.Writer, "%s interrupted (SIGINT), cancelling...\n", prefix)
		}
		spawner.interrupt.Interrupt() // before cancel, which lets this command exit
		cancel()
	}, nil)()

	// 7. Output header
	ui.RenderComposeHeader(renderer, spec.Intent)

	// 8. Execute orchestration
	if mode != ui.ModeJSON {
		done := 0
		engine.SetOnNodeDone(func(res compose.ScheduleResult) {
			done++
			ui.RenderComposeProgress(renderer, res.Name, res.Status(), done, len(spec.Agents), res.ExitCode)
		})
	}
	results, execErr := engine.Execute(ctx)

	// 9. Output summary
	if mode == ui.ModeJSON {
		renderComposeJSON(renderer, results, execErr, spawner)
	} else {
		renderComposeResults(renderer, results, spawner)
		renderComposeOutputs(renderer, spec, results, flagComposeFile)
	}

	// 10. Set exit code
	if execErr != nil {
		exitCode = 1
		return nil
	}
	for _, r := range results {
		if r.Err != nil {
			exitCode = 1
			return nil
		}
	}

	return nil
}

// renderComposeResults outputs the summary table.
func renderComposeResults(r *ui.Renderer, results []compose.ScheduleResult, spawner *ipcKernelSpawner) {
	// Enrich results with token data from the IPC spawner
	tokenMap := make(map[string]int)
	if spawner != nil {
		for _, res := range results {
			if res.PID > 0 {
				if tokens, ok := spawner.tokens.Load(res.PID); ok {
					tokenMap[res.Name] = tokens
				}
			}
		}
	}

	ui.RenderComposeSummary(r, results, tokenMap)
}

// renderComposeOutputs shows what the workflow produced: the output of the nodes
// nothing else consumes. The others are in the JSON output and in `rnix log`.
func renderComposeOutputs(r *ui.Renderer, spec *compose.ComposeSpec, results []compose.ScheduleResult, composeFile string) {
	if r.OutputMode == ui.ModeQuiet {
		return
	}
	consumed := make(map[string]bool)
	for _, agent := range spec.Agents {
		for dep := range agent.DependsOn {
			consumed[dep] = true
		}
	}
	for _, res := range results {
		if !consumed[res.Name] && res.Output != "" {
			fmt.Fprintf(r.Writer, "\n%s\n%s\n", ui.KernelStyle.Render("["+res.Name+"]"), res.Output)
		}
	}
	if i := slices.IndexFunc(results, func(res compose.ScheduleResult) bool { return res.Suspended }); i >= 0 {
		fmt.Fprintf(r.Writer, "\n  %s was suspended and can go on:\n    rnix compose resume --node %s -f %s\n",
			results[i].Name, results[i].Name, composeFile)
	}
}

// renderComposeJSON outputs the compose results as JSON.
func renderComposeJSON(r *ui.Renderer, results []compose.ScheduleResult, execErr error, spawner *ipcKernelSpawner) {
	if execErr != nil && len(results) == 0 {
		resp := JSONResponse{
			OK:    false,
			Error: jsonErrorData{Code: "COMPOSE_ERROR", Message: execErr.Error()},
		}
		data, _ := json.Marshal(resp)
		fmt.Fprintln(r.Writer, string(data))
		return
	}

	// Collect token data from the IPC spawner
	tokenMap := make(map[string]int)
	if spawner != nil {
		for _, res := range results {
			if res.PID > 0 {
				if tokens, ok := spawner.tokens.Load(res.PID); ok {
					tokenMap[res.Name] = tokens
				}
			}
		}
	}

	ui.RenderComposeSummaryJSON(r, results, tokenMap)
}

// matchComposeProcesses splits the processes that run nodes of a compose spec into
// those that can still be stopped, suspended ones included, and those that ended.
// procs must be limited to the compose file, see composeScope.
func matchComposeProcesses(procs []vfs.ProcInfo, spec *compose.ComposeSpec) (running []vfs.ProcInfo, completed []vfs.ProcInfo) {
	for _, p := range procs {
		if _, ok := spec.Agents[p.ComposeNode]; !ok {
			continue
		}
		if p.State != types.StateZombie && p.State != types.StateDead {
			running = append(running, p)
		} else {
			completed = append(completed, p)
		}
	}
	return running, completed
}

// runComposeDown implements the `rnix compose down` command.
func runComposeDown(cmd *cobra.Command, args []string) error {
	mode := resolveOutputMode()
	renderer := ui.NewRenderer(os.Stdout, mode)
	ui.InitStyles(renderer.Profile)

	// 1. Parse compose file
	spec, err := compose.ParseFile(flagComposeDownFile)
	if err != nil {
		outputError(renderer, mode, "compose", err.Error(),
			"compose file parse failed", "check .rnix/compose.yaml syntax")
		exitCode = 2
		return nil
	}

	// 2. Connect to daemon (do NOT use EnsureDaemon — compose down should not start a daemon)
	client, err := ipc.Dial(ipc.SocketPath())
	if err != nil {
		// Daemon not running: nothing to stop
		if mode == ui.ModeJSON {
			ui.RenderComposeDownSummaryJSON(renderer, nil, nil, nil)
		} else if mode != ui.ModeQuiet {
			prefix := ui.KernelStyle.Render("[compose]")
			fmt.Fprintf(renderer.Writer, "%s No daemon running, nothing to stop\n", prefix)
		}
		return nil
	}
	defer client.Close()

	// 3. List all daemon processes
	procs, err := client.ListProcs()
	if err != nil {
		outputError(renderer, mode, "compose", err.Error(),
			"failed to list processes", "check daemon status")
		exitCode = 1
		return nil
	}

	// 4. Match compose processes
	running, completed := matchComposeProcesses(newComposeScope(flagComposeDownFile).only(procs), spec)

	// 5. No matching processes
	if len(running) == 0 && len(completed) == 0 {
		if mode == ui.ModeJSON {
			ui.RenderComposeDownSummaryJSON(renderer, nil, nil, nil)
		} else if mode != ui.ModeQuiet {
			prefix := ui.KernelStyle.Render("[compose]")
			fmt.Fprintf(renderer.Writer, "%s No matching processes found for compose file\n", prefix)
		}
		return nil
	}

	// 5.5 Output header
	ui.RenderComposeDownHeader(renderer, flagComposeDownFile)

	// 6. Kill running processes (best-effort)
	var killed []ui.ComposeDownEntry
	var killErrors []string
	for _, p := range running {
		killErr := client.Kill(p.PID, types.SIGTERM, types.KillOriginCompose)
		if killErr != nil {
			killErrors = append(killErrors, fmt.Sprintf("PID %d: %v", p.PID, killErr))
		} else {
			killed = append(killed, ui.ComposeDownEntry{PID: p.PID, Intent: p.Intent})
		}
	}

	// 7. Build skipped list
	var skipped []ui.ComposeDownEntry
	for _, p := range completed {
		skipped = append(skipped, ui.ComposeDownEntry{PID: p.PID, Intent: p.Intent, State: p.State.String()})
	}

	// 8. Output summary
	if mode == ui.ModeJSON {
		ui.RenderComposeDownSummaryJSON(renderer, killed, skipped, killErrors)
	} else {
		ui.RenderComposeDownSummary(renderer, killed, skipped, killErrors)
	}

	// 9. Set exit code
	if len(killErrors) > 0 {
		exitCode = 1
	}

	return nil
}
