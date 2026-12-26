package compose

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/rnixai/rnix/agents"
	"github.com/rnixai/rnix/debug"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/internal/xsync"
	"github.com/rnixai/rnix/kernel"
)

// Engine orchestrates multi-agent workflows based on a ComposeSpec.
type Engine struct {
	spec            *ComposeSpec
	dag             *DAG
	kernel          KernelSpawner
	agentLoader     AgentLoaderFunc
	budgetPool      *kernel.BudgetPool
	reputationStore *kernel.ReputationStore
	synergyMatrix   *kernel.SynergyMatrix
	onNodeDone      func(ScheduleResult)
}

// SetOnNodeDone sets a function called with each node of a run as soon as it has
// ended or was skipped, one call at a time.
func (e *Engine) SetOnNodeDone(fn func(ScheduleResult)) {
	e.onNodeDone = fn
}

// SetSynergyMatrix sets the synergy matrix for recording skill combination results (Story 21.5).
func (e *Engine) SetSynergyMatrix(m *kernel.SynergyMatrix) {
	e.synergyMatrix = m
}

// NewEngine creates a new compose engine, building the DAG and detecting cycles.
func NewEngine(spec *ComposeSpec, ks KernelSpawner, al AgentLoaderFunc) (*Engine, error) {
	dag, err := BuildDAG(spec)
	if err != nil {
		return nil, fmt.Errorf("compose engine: %w", err)
	}
	e := &Engine{
		spec:        spec,
		dag:         dag,
		kernel:      ks,
		agentLoader: al,
	}
	if spec.TokenBudget > 0 {
		e.budgetPool = kernel.NewBudgetPool(spec.TokenBudget)
	}
	return e, nil
}

// NewEngineWithReputation creates a compose engine with an optional ReputationStore
// for persisting SLA evaluation results.
func NewEngineWithReputation(spec *ComposeSpec, ks KernelSpawner, al AgentLoaderFunc, rs *kernel.ReputationStore) (*Engine, error) {
	e, err := NewEngine(spec, ks, al)
	if err != nil {
		return nil, err
	}
	e.reputationStore = rs
	return e, nil
}

// Execute runs all agents, each as soon as those it depends on have succeeded.
// The results are in topological order.
func (e *Engine) Execute(ctx context.Context) ([]ScheduleResult, error) {
	// Check context before starting
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	traceID := debug.GenerateTraceID()

	layers, err := e.dag.TopologicalSort()
	if err != nil {
		return nil, err
	}

	agentQuotas := e.computeAgentQuotas()
	resultMap := make(map[string]*ScheduleResult)
	pids := xsync.NewSyncMap[string, types.PID]()

	return e.runLayers(ctx, layers, 0, traceID, resultMap, pids, agentQuotas)
}

// computeAgentQuotas derives per-agent token budgets from the TokenBudget pool,
// distributing proportionally by Priority weight. Returns a name->quota map;
// the map is empty when no budget pool is configured.
func (e *Engine) computeAgentQuotas() map[string]int {
	agentQuotas := make(map[string]int)
	if e.budgetPool == nil {
		return agentQuotas
	}
	totalWeight := 0
	weights := make(map[string]int)
	for name, spec := range e.spec.Agents {
		w := int(kernel.ParsePriority(spec.Priority))
		weights[name] = w
		totalWeight += w
	}
	if totalWeight > 0 {
		for name, w := range weights {
			agentQuotas[name] = e.spec.TokenBudget * w / totalWeight
		}
	}
	return agentQuotas
}

// executeNode spawns and waits for a single agent node.
func (e *Engine) executeNode(ctx context.Context, name string, traceID types.TraceID, pids *xsync.SyncMap[string, types.PID], agentQuotas map[string]int) *ScheduleResult {
	start := time.Now()

	node := e.dag.Nodes[name]
	agentSpec := e.spec.Agents[name]

	// Auto-select: if Candidates is specified, pick the best agent (Story 21.3)
	selectedAgent := agentSpec.Agent
	if len(agentSpec.Candidates) > 0 {
		if e.reputationStore != nil {
			best, err := e.reputationStore.SelectBest(agentSpec.Candidates)
			if err == nil {
				selectedAgent = best
			} else {
				selectedAgent = agentSpec.Candidates[0]
			}
		} else {
			selectedAgent = agentSpec.Candidates[0]
		}
	}

	// Load agent info
	var agentInfo *agents.AgentInfo
	if selectedAgent != "" && e.agentLoader != nil {
		ai, err := e.agentLoader(selectedAgent)
		if err != nil {
			return &ScheduleResult{
				Name:     name,
				Err:      fmt.Errorf("load agent %q: %w", selectedAgent, err),
				Duration: time.Since(start),
			}
		}
		agentInfo = ai
	} else if e.agentLoader != nil {
		// Best-effort fallback: try loading agent by compose name.
		// Errors are ignored here since the agent field was not explicitly set.
		ai, _ := e.agentLoader(name)
		agentInfo = ai // may be nil if agent not found, which is acceptable
	}

	// Build spawn options with upstream output injection
	// Model priority: agent-level model > spec-level model (global default)
	model := agentSpec.Model
	if model == "" {
		model = e.spec.Model
	}
	// Provider priority: agent-level > spec-level (global default) > empty (system default)
	provider := agentSpec.Provider
	if provider == "" {
		provider = e.spec.Provider
	}
	// ReasoningEffort priority: agent-level > spec-level > empty (driver default)
	effort := agentSpec.ReasoningEffort
	if effort == "" {
		effort = e.spec.ReasoningEffort
	}
	opts := ComposeSpawnOpts{
		Model:           model,
		Provider:        provider,
		ReasoningEffort: effort,
		MaxTokens:       agentSpec.MaxTokens,
		Skills:          agentSpec.Skills,
		Tools:           agentSpec.Tools,
		TraceID:         traceID,
		ComposeNode:     name,
	}
	if opts.Tools == nil {
		opts.Tools = e.spec.Tools
	}
	opts.JudgedByCaller = agentSpec.SLA != nil && !agentSpec.SLA.IsEmpty() && e.reputationStore != nil && e.synergyMatrix != nil
	if node != nil {
		opts.ComposeDeps = append([]string(nil), node.DependsOn...)
	}

	// Apply BudgetPool quota to MaxTokens (lifetime cost control)
	if quota, ok := agentQuotas[name]; ok && quota > 0 {
		q := int64(quota)
		if opts.MaxTokens > 0 {
			if q < opts.MaxTokens {
				opts.MaxTokens = q
			}
		} else {
			opts.MaxTokens = q
		}
	}
	// ParentSpanID from first upstream dependency (Story 15.1)
	if node != nil && len(node.DependsOn) > 0 {
		if depPID, ok := pids.Load(node.DependsOn[0]); ok {
			if parentSpanID, ok := e.kernel.GetSpanID(depPID); ok {
				opts.ParentSpanID = parentSpanID
			}
		}
	}
	upstreamPrompt := e.buildUpstreamPrompt(name, pids)
	if upstreamPrompt != "" {
		opts.SystemPrompt = upstreamPrompt
	}

	// Spawn the agent
	pid, err := e.kernel.Spawn(agentSpec.Intent, agentInfo, opts)
	if err != nil {
		return &ScheduleResult{
			Name:     name,
			Err:      fmt.Errorf("spawn agent %q: %w", name, err),
			Duration: time.Since(start),
		}
	}

	// Track PID for output passthrough (thread-safe via xsync.SyncMap)
	pids.Store(name, pid)

	// Register agent with BudgetPool now that PID is known (Story 21.1)
	if e.budgetPool != nil {
		priority := kernel.ParsePriority(agentSpec.Priority)
		e.budgetPool.AllocateQuota(pid, name, priority)
	}

	// Wait for completion, respecting context cancellation
	type waitResult struct {
		status ComposeExitStatus
		err    error
	}
	waitCh := make(chan waitResult, 1)
	go func() {
		status, werr := e.kernel.Wait(pid)
		waitCh <- waitResult{status: status, err: werr}
	}()

	var timeout <-chan time.Time
	limit := time.Duration(agentSpec.TimeoutMs) * time.Millisecond
	if limit > 0 {
		timer := time.NewTimer(limit)
		defer timer.Stop()
		timeout = timer.C
	}

	cancelled := func() *ScheduleResult {
		return &ScheduleResult{Name: name, PID: pid, Err: ctx.Err(), Duration: time.Since(start)}
	}
	var wr waitResult
	var timeoutErr error
	select {
	case <-ctx.Done():
		return cancelled()
	case wr = <-waitCh:
	case <-timeout:
		timeoutErr = fmt.Errorf("agent %q %w after %s (timeout_ms)", name, ErrTimeout, limit)
		if killer, ok := e.kernel.(ProcessKiller); ok {
			if err := killer.Kill(pid); err != nil {
				timeoutErr = fmt.Errorf("%w; stopping PID %d failed: %w", timeoutErr, pid, err)
			}
		}
		// What it has used and written so far arrives with its end.
		grace := time.NewTimer(timeoutKillGrace)
		defer grace.Stop()
		select {
		case <-ctx.Done():
			return cancelled()
		case wr = <-waitCh:
			if wr.err == nil && wr.status.Code == 0 {
				timeoutErr = nil // it finished just in time
			}
		case <-grace.C:
		}
	}

	result := &ScheduleResult{
		Name:     name,
		PID:      pid,
		ExitCode: wr.status.Code,
		Duration: time.Since(start),
	}
	switch {
	case timeoutErr != nil:
		result.Err = timeoutErr
		result.ExitCode = cmp.Or(result.ExitCode, 1)
	case wr.err != nil:
		result.Err = wr.err
	case wr.status.Code != 0:
		result.Err = fmt.Errorf("agent %q exited with code %d: %s", name, wr.status.Code, wr.status.Reason)
		result.Suspended = wr.status.Code == kernel.ExitSuspended && strings.HasPrefix(wr.status.Reason, "suspended")
	}
	// Retrieve process output
	if output, ok := e.kernel.GetProcessResult(pid); ok {
		result.Output = output
	}
	// Retrieve token usage (Story 21.1)
	if tokensUsed, ok := e.kernel.GetTokensUsed(pid); ok {
		result.TokensUsed = tokensUsed
	}
	// SLA evaluation (Story 21.2)
	if agentSpec.SLA != nil && !agentSpec.SLA.IsEmpty() {
		e.evaluateSLA(agentSpec, result, cmp.Or(selectedAgent, name), agentInfo)
	}
	return result
}

// timeoutKillGrace is how long a node stopped by its timeout has to end.
const timeoutKillGrace = 10 * time.Second

// evaluateSLA scores a finished run and records it for the agent that did the
// work, which is what a later choice between candidates goes by.
func (e *Engine) evaluateSLA(node *AgentSpec, result *ScheduleResult, agentName string, agentInfo *agents.AgentInfo) {
	durationMs := result.Duration.Milliseconds()
	slaResult := node.SLA.Evaluate(agentName, result.TokensUsed, durationMs, result.Output)
	if result.Err != nil {
		// An agent that fails early uses few tokens and little time.
		slaResult.Passed = false
		slaResult.Checks = append(slaResult.Checks, kernel.SLACheckResult{
			Name: "completed", Actual: fmt.Sprintf("exit code %d", result.ExitCode), Limit: "exit code 0",
		})
	}
	result.SLAResult = slaResult
	// The name becomes a file name.
	if e.reputationStore != nil && !strings.ContainsAny(agentName, `/\`) {
		if err := e.reputationStore.RecordResult(agentName, slaResult); err != nil {
			log.Printf("[compose] recording the result of %q: %v", agentName, err)
		}
	}
	// Record synergy matrix data (Story 21.5)
	var skillNames []string
	if agentInfo != nil {
		for _, s := range agentInfo.Skills {
			skillNames = append(skillNames, s.Manifest.Name)
		}
	}
	for _, name := range node.Skills {
		if !slices.Contains(skillNames, name) {
			skillNames = append(skillNames, name)
		}
	}
	if e.synergyMatrix != nil && len(skillNames) > 0 {
		_ = e.synergyMatrix.RecordCombo(kernel.SynergyRecord{
			ComboKey:   kernel.NewComboKey(skillNames),
			Skills:     skillNames,
			Passed:     slaResult.Passed,
			TokensUsed: result.TokensUsed,
			DurationMs: durationMs,
			Timestamp:  time.Now(),
		})
	}
}

// maxUpstreamRunes caps the output of one upstream agent, which stays in the
// system prompt of every request.
const maxUpstreamRunes = 20000

// buildUpstreamPrompt constructs the system prompt prefix containing upstream agent outputs.
func (e *Engine) buildUpstreamPrompt(name string, pids *xsync.SyncMap[string, types.PID]) string {
	node := e.dag.Nodes[name]
	if len(node.DependsOn) == 0 {
		return ""
	}

	var parts []string
	for _, dep := range node.DependsOn {
		pid, hasPID := pids.Load(dep)
		if !hasPID {
			continue
		}
		output, ok := e.kernel.GetProcessResult(pid)
		if !ok || output == "" {
			continue
		}
		if r := []rune(output); len(r) > maxUpstreamRunes {
			output = string(r[:maxUpstreamRunes]) + "\n…(truncated)"
		}
		parts = append(parts, fmt.Sprintf("### %s output:\n%s", dep, output))
	}

	if len(parts) == 0 {
		return ""
	}

	return "## Upstream Agent Output\n" + strings.Join(parts, "\n")
}

// ExecuteFromNode runs the compose DAG starting *after* a node that has already
// been resumed externally (Story 42.4). Upstream nodes are not respawned; their
// historical results are injected via the upstreamResults map. The resumedNode
// itself is seeded with the supplied resumedResult, then the engine schedules
// nodes from the next layer onward using the standard runLayers helper.
func (e *Engine) ExecuteFromNode(
	ctx context.Context,
	resumedNode string,
	resumedResult HistoricalNodeResult,
	upstreamResults map[string]HistoricalNodeResult,
) ([]ScheduleResult, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	if _, ok := e.dag.Nodes[resumedNode]; !ok {
		return nil, fmt.Errorf("ErrInvalid: resumed node %q not in compose DAG", resumedNode)
	}

	layers, err := e.dag.TopologicalSort()
	if err != nil {
		return nil, err
	}

	allLayers := slices.Clone(layers)

	resumedLayerIdx := -1
	for i, layer := range layers {
		if slices.Contains(layer, resumedNode) {
			resumedLayerIdx = i
			break
		}
	}
	if resumedLayerIdx < 0 {
		return nil, fmt.Errorf("ErrInvalid: resumed node %q not found in topological sort", resumedNode)
	}

	// Validate every upstream dependency of resumedNode has a historical result.
	// Walk transitive dependencies so a chain A→B→C resumed at C also requires
	// A to be present (matches Story 42.4 Dev Notes: no auto-recursive resume).
	required := transitiveUpstream(e.dag, resumedNode)
	for dep := range required {
		if _, ok := upstreamResults[dep]; !ok {
			return nil, fmt.Errorf("ErrInvalid: upstream node %q has no successful run, cannot resume from %q", dep, resumedNode)
		}
	}

	traceID := debug.GenerateTraceID()
	agentQuotas := e.computeAgentQuotas()
	resultMap := make(map[string]*ScheduleResult)
	pids := xsync.NewSyncMap[string, types.PID]()

	seeder, _ := e.kernel.(HistoricalSeeder)

	// Only what depends on the resumed node is left to run.
	for i := resumedLayerIdx + 1; i < len(layers); i++ {
		layers[i] = slices.DeleteFunc(slices.Clone(layers[i]), func(name string) bool {
			return !transitiveUpstream(e.dag, name)[resumedNode]
		})
	}

	// Seed historical results in topological order so allResults stays
	// deterministic when the seeded entries are emitted at the head. They include
	// other branches that a downstream node needs.
	for _, layer := range allLayers {
		for _, name := range layer {
			if name == resumedNode {
				continue
			}
			h, ok := upstreamResults[name]
			if !ok {
				continue
			}
			r := &ScheduleResult{
				Name:       name,
				PID:        h.PID,
				ExitCode:   h.ExitCode,
				Output:     h.Output,
				TokensUsed: h.Tokens,
			}
			resultMap[name] = r
			if h.PID != 0 {
				pids.Store(name, h.PID)
			}
			if seeder != nil {
				seeder.SeedHistorical(h.PID, h.Output, h.Tokens, h.SpanID)
			}
		}
	}

	// Seed resumed node itself.
	resumedSched := &ScheduleResult{
		Name:       resumedNode,
		PID:        resumedResult.PID,
		ExitCode:   resumedResult.ExitCode,
		Output:     resumedResult.Output,
		TokensUsed: resumedResult.Tokens,
	}
	resultMap[resumedNode] = resumedSched
	if resumedResult.PID != 0 {
		pids.Store(resumedNode, resumedResult.PID)
	}
	if seeder != nil {
		seeder.SeedHistorical(resumedResult.PID, resumedResult.Output, resumedResult.Tokens, resumedResult.SpanID)
	}

	return e.runLayers(ctx, layers, resumedLayerIdx+1, traceID, resultMap, pids, agentQuotas)
}

// TransitiveUpstream returns the set of node names that target transitively
// depends on (excluding target itself). Used by ExecuteFromNode to ensure
// every reachable upstream has a historical record before scheduling downstream.
// Exported so CLI callers (cmd/rnix/compose_resume.go) can reuse the same walk
// without duplicating logic.
func TransitiveUpstream(dag *DAG, target string) map[string]bool {
	out := make(map[string]bool)
	var walk func(name string)
	walk = func(name string) {
		node, ok := dag.Nodes[name]
		if !ok {
			return
		}
		for _, dep := range node.DependsOn {
			if out[dep] {
				continue
			}
			out[dep] = true
			walk(dep)
		}
	}
	walk(target)
	return out
}

// transitiveUpstream is the package-private alias kept for callers inside this
// package; new code should call TransitiveUpstream.
func transitiveUpstream(dag *DAG, target string) map[string]bool {
	return TransitiveUpstream(dag, target)
}

// runLayers runs the nodes of layers[startLayerIdx:], using the supplied
// resultMap / pids as pre-seeded state. A node starts as soon as everything it
// depends on has succeeded, not when the whole layer before it is done. Both
// Execute (startLayerIdx=0) and ExecuteFromNode (startLayerIdx > 0) use it
// (Story 42.4).
func (e *Engine) runLayers(
	ctx context.Context,
	layers [][]string,
	startLayerIdx int,
	traceID types.TraceID,
	resultMap map[string]*ScheduleResult,
	pids *xsync.SyncMap[string, types.PID],
	agentQuotas map[string]int,
) ([]ScheduleResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if resultMap == nil {
		resultMap = make(map[string]*ScheduleResult)
	}
	if pids == nil {
		pids = xsync.NewSyncMap[string, types.PID]()
	}

	// Seed allResults from any pre-populated resultMap entries (preserving
	// topological order so ExecuteFromNode produces a deterministic result
	// sequence: upstream historical nodes first, then resumed node, then
	// freshly scheduled downstream nodes).
	var allResults []ScheduleResult
	seeded := make(map[string]bool, len(resultMap))
	for layerIdx := 0; layerIdx < startLayerIdx && layerIdx < len(layers); layerIdx++ {
		for _, name := range layers[layerIdx] {
			if r, ok := resultMap[name]; ok && !seeded[name] {
				allResults = append(allResults, *r)
				seeded[name] = true
			}
		}
	}

	var order []string
	if startLayerIdx < len(layers) {
		order = slices.Concat(layers[startLayerIdx:]...)
	}
	// Nodes already in resultMap were pre-seeded by ExecuteFromNode.
	waiting := slices.DeleteFunc(slices.Clone(order), func(name string) bool {
		return resultMap[name] != nil
	})
	fresh := slices.Clone(waiting)
	settle := func(r *ScheduleResult) {
		resultMap[r.Name] = r
		if e.onNodeDone != nil {
			e.onNodeDone(*r)
		}
	}

	finished := make(chan *ScheduleResult)
	running := 0
	var stopErr error // set once no further node may start
	for {
		if stopErr == nil {
			if err := ctx.Err(); err != nil {
				stopErr = err
			} else if len(waiting) > 0 && e.budgetPool != nil && e.budgetPool.IsExhausted() {
				stopErr = fmt.Errorf("budget_exhausted: token budget pool depleted")
			}
		}
		if stopErr == nil {
			// waiting is in topological order, so one pass also reaches everything
			// that depends on a node skipped here.
			waiting = slices.DeleteFunc(waiting, func(name string) bool {
				ready, err := e.dependenciesMet(name, order, resultMap)
				if err != nil {
					settle(&ScheduleResult{Name: name, Err: err})
					return true
				}
				if !ready || (e.spec.MaxParallel > 0 && running >= e.spec.MaxParallel) {
					return false
				}
				running++
				go func() {
					started := time.Now()
					result := e.executeNode(ctx, name, traceID, pids, agentQuotas)
					result.StartedAt = started
					finished <- result
				}()
				return true
			})
		}
		if running == 0 {
			break
		}
		r := <-finished
		running--
		// Record token usage to BudgetPool (Story 21.1)
		if r.PID != 0 && r.TokensUsed > 0 && e.budgetPool != nil {
			_ = e.budgetPool.RecordUsage(r.PID, r.TokensUsed)
		}
		settle(r)
	}

	for _, name := range waiting {
		settle(&ScheduleResult{Name: name, Err: fmt.Errorf("%w: %w", ErrSkipped, stopErr)})
	}
	for _, name := range fresh {
		allResults = append(allResults, *resultMap[name])
	}
	return allResults, stopErr
}

// dependenciesMet reports whether a node may start. The error says why it never
// will. order holds the nodes of this run.
func (e *Engine) dependenciesMet(name string, order []string, results map[string]*ScheduleResult) (bool, error) {
	ready := true
	for _, dep := range e.dag.Nodes[name].DependsOn {
		switch r := results[dep]; {
		case r != nil && r.Err != nil:
			return false, fmt.Errorf("%w: upstream dependency failed: %s", ErrSkipped, dep)
		case r != nil:
		case slices.Contains(order, dep):
			ready = false
		default:
			// Another branch that never succeeded, see ExecuteFromNode.
			return false, fmt.Errorf("%w: upstream node %q has no successful run, resume it as well", ErrSkipped, dep)
		}
	}
	return ready, nil
}
