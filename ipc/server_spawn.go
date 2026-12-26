package ipc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"slices"

	"github.com/rnixai/rnix/agents"
	"github.com/rnixai/rnix/drivers/llm"
	"github.com/rnixai/rnix/drivers/mcp"
	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/kernel"
	"github.com/rnixai/rnix/skills"
	"github.com/rnixai/rnix/vfs"

	"github.com/goccy/go-yaml"
)

func (s *Server) handleSpawn(conn net.Conn, rawPayload json.RawMessage) {
	var req SpawnRequest
	if err := json.Unmarshal(rawPayload, &req); err != nil {
		writeResponse(conn, Response{OK: false, Error: &ErrorPayload{Code: "INVALID", Message: "invalid spawn request"}})
		return
	}

	// Build project config and project-aware loaders (Story 25.3)
	projectCfg, agentLoaderFn, err := s.resolveProjectContext(req.ProjectDir, req.RnixEnv)
	if err != nil {
		writeResponse(conn, Response{OK: false, Error: &ErrorPayload{Code: "CONFIG_ERROR", Message: err.Error()}})
		return
	}
	if projectCfg == nil && req.ProjectDir != "" {
		log.Printf("[spawn] project context resolution failed — step/event data will use global fallback (projectDir=%q)", req.ProjectDir)
	}

	var agentInfo *agents.AgentInfo
	agentName := req.Agent
	if agentName == "" {
		agentName = "stem"
	}
	if agentLoaderFn != nil {
		info, loadErr := agentLoaderFn(agentName)
		if loadErr != nil {
			if req.Agent != "" {
				writeResponse(conn, Response{OK: false, Error: &ErrorPayload{Code: "NOT_FOUND", Message: fmt.Sprintf("agent %q not found: %v", req.Agent, loadErr)}})
				return
			}
			// Implicit stem default failed: proceed without agent
		} else {
			agentInfo = info
		}
	}

	if len(req.Skills) > 0 {
		agentInfo, err = withSkills(agentInfo, req.Skills, s.skillSearchDirs(req.ProjectDir))
		if err != nil {
			writeResponse(conn, Response{OK: false, Error: &ErrorPayload{Code: "NOT_FOUND", Message: err.Error()}})
			return
		}
	}

	eventCh := make(chan StreamEvent, 64)

	var parentPID types.PID
	var depth int
	if req.ParentPID > 0 {
		if parent, ok := s.kern.GetProcess(req.ParentPID); ok {
			parentPID = req.ParentPID
			depth = parent.Depth + 1
		} else {
			log.Printf("[spawn] parent PID %d not found (stale RNIX_PARENT_PID or daemon restarted?) — spawning as root", req.ParentPID)
		}
	}

	spawnOpts := kernel.SpawnOpts{
		Model:            req.Model,
		Provider:         req.Provider,
		FallbackModel:    req.FallbackModel,
		FallbackProvider: req.FallbackProvider,
		ReasoningEffort:  req.ReasoningEffort,
		MaxTurns:         req.MaxSteps,
		ContextBudget:    req.ContextBudget,
		MaxTokens:        req.MaxTokens,
		TimeoutMs:        req.TimeoutMs,
		ParentPID:        parentPID,
		Depth:            depth,
		TraceID:          types.TraceID(req.TraceID),
		ParentSpanID:     types.SpanID(req.ParentSpanID),
		ProjectConfig:    projectCfg,
		ComposeNode:      req.ComposeNode,
		JudgedByCaller:   req.JudgedByCaller,
		ComposeFile:      req.ComposeFile,
		SystemPrompt:     req.SystemPrompt,
		ComposeDeps:      req.ComposeDeps,
		Tools:            req.Tools,
		PipelineIndex:    req.PipelineIndex,
		PipelineTotal:    req.PipelineTotal,
	}

	pid, err := s.kern.Spawn(req.Intent, agentInfo, spawnOpts)
	if parentPID > 0 && isSpawnParentNotFound(err) {
		log.Printf("[spawn] parent PID %d disappeared during spawn — retrying as root", parentPID)
		spawnOpts.ParentPID = 0
		spawnOpts.Depth = 0
		pid, err = s.kern.Spawn(req.Intent, agentInfo, spawnOpts)
	}
	if err != nil {
		writeResponse(conn, Response{OK: false, Error: &ErrorPayload{Code: "INTERNAL", Message: err.Error()}})
		return
	}

	s.callbackMux.register(pid, eventCh)
	defer s.callbackMux.unregister(pid)
	defer s.kern.Reap(pid) // Reap top-level process after stream ends (no CLI Wait in daemon mode)

	// Compensate for OnSpawn event lost during kern.Spawn (fires before register)
	// Retrieve process to access resolved provider/model
	proc, ok := s.kern.GetProcess(pid)
	if !ok {
		writeStreamEvent(conn, StreamEvent{Type: StreamError, Payload: marshalJSON(ErrorPayload{Code: "INTERNAL", Message: "process vanished after spawn"})})
		return
	}
	// Story 66.4: proc.FallbackResolveError is the only reliable CLI-visible
	// channel for a spawn-time fallback resolve failure — any event the kernel
	// emits during kern.Spawn is lost (callbackMux registers only after Spawn
	// returns, see the compensation comment above). Backfill it onto the spawn
	// payload so the CLI can render a warning line.
	spawnPP := ProgressPayload{Event: "spawn", PID: pid, Intent: req.Intent, Provider: proc.Provider, Model: proc.Model, ReasoningEffort: proc.ReasoningEffort, UUID: proc.UUID, Warning: proc.FallbackResolveError}
	spawnPayload, _ := json.Marshal(spawnPP)
	select {
	case eventCh <- StreamEvent{Type: StreamProgress, Payload: spawnPayload}:
	default:
	}

	// Compensate for OnStemDiff event lost during kern.Spawn (fires before register)
	if len(proc.StemMatches) > 0 {
		wireMatches := make([]StemMatchWire, len(proc.StemMatches))
		for i, mr := range proc.StemMatches {
			wireMatches[i] = StemMatchWire{Name: mr.Name, Score: mr.Score}
		}
		stemPP := ProgressPayload{Event: "stem_diff", PID: pid, StemMatches: wireMatches, StemSelected: proc.StemSelected, FromMemory: proc.StemFromMemory}
		stemPayload, _ := json.Marshal(stemPP)
		select {
		case eventCh <- StreamEvent{Type: StreamProgress, Payload: stemPayload}:
		default:
		}
	}

	payload, _ := json.Marshal(SpawnResponse{PID: pid, UUID: proc.UUID})
	writeResponse(conn, Response{OK: true, Payload: payload})

	completion := make(chan StreamEvent, 1)
	waitCtx, stopWaiting := context.WithCancel(context.Background())
	defer stopWaiting()
	go func() {
		defer close(completion)
		// A pause by the user is not the end; the stream stays open.
		proc, exit, waitErr := kernel.AwaitExit(waitCtx, proc, true)
		if waitErr != nil {
			return
		}
		pid := proc.PID
		pp := ProgressPayload{
			Event:      "complete",
			PID:        pid,
			ExitCode:   exit.Code,
			ExitReason: exit.Reason,
		}
		if info, err := s.kern.GetProcInfo(pid); err == nil {
			pp.Result = info.Result
			pp.TokensUsed = info.TokensUsed
		}
		if exit.Err != nil {
			pp.ErrorMessage = exit.Err.Error()
		}
		// Include SpanID for compose parent-child trace (Story 15.1)
		if spanID, ok := s.kern.GetSpanID(pid); ok {
			pp.SpanID = string(spanID)
		}

		payload, _ := json.Marshal(pp)
		completion <- StreamEvent{Type: StreamComplete, Payload: payload}
	}()

	streamProcessEvents(conn, eventCh, completion, s.done)
}

// withSkills returns a copy of the agent with further skills. The caller asked
// for exactly these, so nothing is picked automatically on top. They add
// instructions only: a skill must neither lift nor tighten the limits of the agent.
func withSkills(agent *agents.AgentInfo, names, dirs []string) (*agents.AgentInfo, error) {
	var out agents.AgentInfo
	if agent != nil {
		out = *agent
	}
	out.Skills = slices.Clone(out.Skills)
	out.Manifest.Skills = slices.Clone(out.Manifest.Skills)
	loader := skills.NewSkillLoader(dirs)
	for _, name := range names {
		if slices.ContainsFunc(out.Skills, func(s *skills.SkillInfo) bool { return s.Manifest.Name == name }) {
			continue
		}
		info, err := loader.LoadFull(name)
		if err != nil {
			return nil, fmt.Errorf("skill %q: %w", name, err)
		}
		skill := *info
		skill.Manifest.AllowedToolsRaw = ""
		out.Skills = append(out.Skills, &skill)
		out.Manifest.Skills = append(out.Manifest.Skills, name)
	}
	return &out, nil
}

func isSpawnParentNotFound(err error) bool {
	if err == nil {
		return false
	}
	var scErr *kernel.SyscallError
	return errors.As(err, &scErr) && scErr.Syscall == "Spawn" && scErr.Code == types.ErrNotFound
}

// MergeProjectProviders returns the providers a project works with: its own
// providers.yaml on top of the global one, given as raw YAML.
func MergeProjectProviders(globalRaw []byte, projectPath string) (*llm.ProvidersConfig, error) {
	projectRaw, err := os.ReadFile(projectPath)
	if err != nil {
		return nil, fmt.Errorf("reading project providers %s: %w", projectPath, err)
	}
	if len(globalRaw) == 0 || len(projectRaw) == 0 {
		cfg, err := llm.LoadProvidersConfig(projectPath)
		if err != nil {
			return nil, fmt.Errorf("project providers config %s: %w", projectPath, err)
		}
		return cfg, nil
	}

	var globalMap, projectMap map[string]any
	if err := yaml.Unmarshal(globalRaw, &globalMap); err != nil {
		return nil, fmt.Errorf("parsing global providers YAML: %w", err)
	}
	if err := yaml.Unmarshal(projectRaw, &projectMap); err != nil {
		return nil, fmt.Errorf("parsing project providers YAML: %w", err)
	}
	merged := config.DeepMergeYAML(globalMap, projectMap)
	if baseSlice, ok := globalMap["providers"].([]any); ok {
		if overSlice, ok := projectMap["providers"].([]any); ok {
			merged["providers"] = config.MergeNamedSlice(baseSlice, overSlice, "name")
		}
	}
	mergedBytes, err := yaml.Marshal(merged)
	if err != nil {
		return nil, fmt.Errorf("marshaling merged providers: %w", err)
	}
	cfg, err := llm.ParseProvidersConfig(mergedBytes)
	if err != nil {
		return nil, fmt.Errorf("validating merged providers config: %w", err)
	}
	return cfg, nil
}

// skillSearchDirs returns where skills are looked up for a project ("" = none),
// via the same agentskills.io scope resolver the CLI uses, so spawn-time skill
// visibility matches `rnix skill list`. This adds project + user .agents/skills
// (the cross-tool shared namespace). Default opts: no ancestor traversal
// (projectDir is already the resolved root, matching CLI behavior).
func (s *Server) skillSearchDirs(projectDir string) []string {
	var dirs []string
	for _, sp := range config.ResolveSkillScopes(projectDir) {
		dirs = append(dirs, sp.Path)
	}
	// gc.SkillsDir equals the user-native scope path in production (both are
	// GlobalDir()/skills) and is deduped here; tests / custom configs may point it
	// elsewhere, so keep it searchable as the lowest-priority fallback.
	if gc := s.globalConfig; gc != nil && gc.SkillsDir != "" && !slices.Contains(dirs, gc.SkillsDir) {
		dirs = append(dirs, gc.SkillsDir)
	}
	return dirs
}

// resolveProjectContext builds a ProjectConfig and project-aware agent loader for a spawn request.
// If projectDir is empty, returns (nil, s.agentLoader, nil) — pure global mode.
// If projectDir has no .rnix/, the config only carries it as working directory.
// Otherwise loads .env files, merges project providers with global,
// creates project-level LLM drivers, and builds project-aware loaders.
func (s *Server) resolveProjectContext(projectDir, rnixEnv string) (*config.ProjectConfig, AgentLoaderFunc, error) {
	if projectDir == "" {
		return nil, s.agentLoader, nil
	}

	gc := s.globalConfig
	if gc == nil {
		return nil, s.agentLoader, nil
	}

	// F-01: Sanitize projectDir — clean path and require absolute
	projectDir = filepath.Clean(projectDir)
	if !filepath.IsAbs(projectDir) {
		return nil, s.agentLoader, nil
	}

	if _, err := os.Stat(filepath.Join(projectDir, ".rnix")); err != nil {
		if info, err := os.Stat(projectDir); err != nil || !info.IsDir() {
			return nil, s.agentLoader, nil
		}
		// Not a project: global configuration, but the caller's directory.
		return &config.ProjectConfig{ProjectDir: projectDir}, s.agentLoader, nil
	}

	// F-02: Validate rnixEnv early (also validated in LoadDotenvDir, but defense-in-depth)
	if rnixEnv != "" && !config.ValidateEnvName(rnixEnv) {
		return nil, nil, fmt.Errorf("invalid RNIX_ENV value: %q", rnixEnv)
	}

	// Build search directories (project first, global second)
	projectAgentsDir := filepath.Join(projectDir, ".rnix", "agents")
	agentDirs := []string{projectAgentsDir, gc.AgentsDir}

	skillDirs := s.skillSearchDirs(projectDir)

	// Load .env files from project directory
	dotenvVars, dotenvErr := config.LoadDotenvDir(projectDir, rnixEnv)
	if dotenvErr != nil {
		return nil, nil, fmt.Errorf("loading .env files from %s: %w", projectDir, dotenvErr)
	}
	envLookup := config.NewEnvLookup(dotenvVars)

	// Merge project providers.yaml with global (raw YAML bytes → DeepMergeYAML)
	projectProvidersPath := filepath.Join(projectDir, ".rnix", "providers.yaml")
	var mergedProvidersCfg *llm.ProvidersConfig

	if _, statErr := os.Stat(projectProvidersPath); statErr == nil {
		var mergeErr error
		mergedProvidersCfg, mergeErr = MergeProjectProviders(s.globalProvidersRaw, projectProvidersPath)
		if mergeErr != nil {
			return nil, nil, mergeErr
		}
	}

	// F-12: If no project providers.yaml, shallow-copy global config to preserve immutability
	if mergedProvidersCfg == nil {
		if gcProviders, ok := gc.Providers.(*llm.ProvidersConfig); ok && gcProviders != nil {
			copied := *gcProviders
			mergedProvidersCfg = &copied
		}
	}

	// Build ProjectConfig snapshot
	projCfg := &config.ProjectConfig{
		ProjectDir:  projectDir,
		Providers:   mergedProvidersCfg,
		AgentDirs:   agentDirs,
		SkillDirs:   skillDirs,
		EnvSnapshot: dotenvVars,
	}

	// Create project-level LLM drivers and LLMFileOpener if we have merged providers
	if mergedProvidersCfg != nil {
		factories := make(map[string]vfs.VFSFileFactory)
		var projectOnlyProviders []ProviderStatusWire
		globalProviders, _ := gc.Providers.(*llm.ProvidersConfig)
		for _, pc := range mergedProvidersCfg.Providers {
			if err := llm.CheckKeyScope(pc, globalProviders, dotenvVars); err != nil {
				log.Printf("[ipc] warning: %v", err)
				factories[pc.Name] = func(string, vfs.OpenFlag, string) (vfs.VFSFile, error) {
					return nil, types.NewDriverError("Open", "/dev/llm/"+pc.Name, err, types.ErrPermission)
				}
				continue
			}
			driver, driverErr := llm.CreateDriverWithEnv(pc, envLookup)
			if driverErr != nil {
				log.Printf("[ipc] warning: project provider %q: %v", pc.Name, driverErr)
				continue
			}
			factories[pc.Name] = llm.FileFactory(driver, "/dev/llm/"+pc.Name, pc.Mode)
		}

		// Track project-only providers (defined in project providers.yaml but not in global)
		if projectRawProviders := mergedProvidersCfg.Providers; len(projectRawProviders) > 0 {
			globalNames := s.globalProviderNames()
			for _, pc := range projectRawProviders {
				if _, isGlobal := globalNames[pc.Name]; !isGlobal {
					projectOnlyProviders = append(projectOnlyProviders, ProviderStatusWire{
						Name:   pc.Name,
						Driver: pc.Driver,
						Health: "unchecked",
						Source: "project",
					})
				}
			}
			if len(projectOnlyProviders) > 0 {
				s.projectProviders.Store(projectDir, projectOnlyProviders)
			}
		}

		if len(factories) > 0 {
			projCfg.LLMFileOpener = func(provider string, flags int) (any, error) {
				factory, ok := factories[provider]
				if !ok {
					return nil, fmt.Errorf("project provider %q not found", provider)
				}
				return factory("", vfs.OpenFlag(flags), projectDir)
			}
		}

		projCfg.DefaultProvider = mergedProvidersCfg.ResolveDefaultProvider()
	}

	// Resolve MCP config for the project-aware agent loader: the daemon's global
	// mcp.yaml (cached on globalConfig.MCP) merged with the project's optional
	// .rnix/mcp.yaml (project overrides global). Passing this — instead of nil —
	// is what lets an agent's declared `mcp:` servers (e.g. stem's playwright)
	// actually resolve and mount when spawned in a project context. A project with
	// no .rnix/mcp.yaml falls back to the global config (the EchoMatrix case).
	// See investigations/spawn-mcp-not-available-investigation.md.
	var globalMCP *mcp.MCPGlobalConfig
	if gc.MCP != nil {
		if gm, ok := gc.MCP.(*mcp.MCPGlobalConfig); ok {
			globalMCP = gm
		} else {
			// Defensive: globalConfig.MCP should always be *mcp.MCPGlobalConfig
			// (set in cmd/rnix/main.go). A type mismatch would otherwise silently
			// drop global MCP servers — the exact failure class this fix removes —
			// so surface it rather than swallow it.
			log.Printf("[ipc] warning: globalConfig.MCP has unexpected type %T; ignoring global MCP servers", gc.MCP)
		}
	}
	if s.kern != nil {
		if reloaded, ok := s.kern.ReloadedMCPConfig(); ok {
			globalMCP = reloaded
		}
	}
	var projectMCP *mcp.MCPGlobalConfig
	projectMCPPath := filepath.Join(projectDir, ".rnix", "mcp.yaml")
	if _, statErr := os.Stat(projectMCPPath); statErr == nil {
		loaded, loadErr := mcp.LoadMCPConfig(projectMCPPath)
		if loadErr != nil {
			return nil, nil, fmt.Errorf("loading project mcp config %s: %w", projectMCPPath, loadErr)
		}
		projectMCP = loaded
	}
	mergedMCP := mcp.MergeGlobalConfig(globalMCP, projectMCP)

	// Create project-aware skill and agent loaders
	projectSkillLoader := skills.NewSkillLoader(skillDirs)
	projectAgentLoader := agents.NewAgentLoader(agentDirs, projectSkillLoader, mergedMCP)

	// Wrap both loaders into opaque types.AgentLoaderFunc / SkillLoaderFunc and
	// stash on ProjectConfig so kernel/tool_exec.go ActionSpawn / ActionSpecialize
	// can prefer the project-aware lookup over k.agentLoader / k.skillLoader.
	// Without this, sub-agent spawn from a project-context process would silently
	// fall back to ~/.config/rnix/agents/ and ignore .rnix/agents/ overrides.
	projCfg.AgentLoader = func(name string) (any, error) {
		return projectAgentLoader.Load(name)
	}
	projCfg.SkillLoader = func(name string) (any, error) {
		return projectSkillLoader.LoadFull(name)
	}

	return projCfg, projectAgentLoader.Load, nil
}
