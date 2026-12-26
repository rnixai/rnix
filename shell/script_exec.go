package shell

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ScriptResult holds the outcome of a script execution.
type ScriptResult struct {
	LastResult   string
	LastExitCode int
	TotalTokens  int
	Elapsed      time.Duration

	// parallelExit is the first failure of a `parallel` task whose result is not
	// assigned. The script goes on after it, but does not end with success.
	parallelExit int
}

// SuspendController bridges the shell-side executor to the kernel's Suspend
// state machine without violating the "shell imports nothing" dependency rule
// (see project-context.md §"依赖方向（严格单向）"). The ipc layer provides the
// concrete *kernel.Process adapter (Story 44.2 AC#3).
type SuspendController interface {
	// IsSuspendRequested reports whether the controlled process has been
	// asked to suspend (Ctrl+C → SIGPAUSE → SuspendSubtree).
	IsSuspendRequested() bool
	// ResumedCh returns a channel that is closed when the controlled process
	// transitions back to Running. The returned channel may differ between
	// calls — the executor must re-fetch it after each Resume cycle.
	// Implementations must be safe for concurrent ResumedCh() calls (multiple
	// goroutines may observe the same suspend, e.g. parallel block).
	ResumedCh() <-chan struct{}
}

// ScriptExecutor runs a parsed Script sequentially.
type ScriptExecutor struct {
	spawner      KernelSpawner
	env          *Environment
	captures     map[string]*SpawnResult
	functions    map[string]*FnDef
	callDepth    int
	OnStageStart StageCallback
	// OnEvent receives first-class control-flow events (Story 43.2 / OBS-1).
	// nil = zero-overhead (fast-path skip). Hook implementations MUST be
	// pure callbacks: no IO, no blocking. Panics inside the hook are
	// recovered by emitEvent so a faulty observer never breaks execution.
	// Thread-safety: OnEvent may be invoked from worker goroutines launched
	// by `parallel` blocks (ScriptSpawn fires from the per-task goroutine),
	// so implementations must be safe for concurrent calls.
	OnEvent     func(ScriptEvent)
	fileReader  FileReader
	sourceStack map[string]bool
	scriptDir   string
	// suspendCtrl bridges to the kernel Suspend state machine (Story 44.2).
	// nil = fast-path skip (mock spawner / unit-test scenarios), so the
	// existing shell tests stay unaffected. Wrapped in atomic.Pointer
	// (Story 44.2 review P6) so SetSuspendController/load are race-safe
	// even though the production path (`server_pipeline.go:373` → Execute)
	// is sequential — the public setter cannot rely on caller ordering.
	suspendCtrl atomic.Pointer[suspendCtrlHolder]
}

// suspendCtrlHolder boxes the interface so atomic.Pointer can store a stable
// concrete type. Storing the interface directly via atomic.Value would require
// the same concrete type on every Store, which we can't guarantee.
type suspendCtrlHolder struct {
	ctrl SuspendController
}

// SetSuspendController injects the SuspendController used to park execution at
// statement boundaries when a SIGPAUSE-driven suspend is requested. Passing
// nil restores the zero-overhead fast path (Story 44.2 AC#2 / AC#3).
func (e *ScriptExecutor) SetSuspendController(ctrl SuspendController) {
	if ctrl == nil {
		e.suspendCtrl.Store(nil)
		return
	}
	e.suspendCtrl.Store(&suspendCtrlHolder{ctrl: ctrl})
}

// loadSuspendController returns the currently injected controller or nil if
// none / cleared. The fast path through this loader is a single atomic.Load.
func (e *ScriptExecutor) loadSuspendController() SuspendController {
	h := e.suspendCtrl.Load()
	if h == nil {
		return nil
	}
	return h.ctrl
}

// waitIfSuspended parks the executor at a statement boundary while the injected
// SuspendController reports IsSuspendRequested(). It emits ScriptStmtPaused
// before parking and ScriptStmtResumed after the wait. Returns ctx.Err() if the
// context is cancelled during the wait (daemon shutdown / SIGKILL), else nil
// once resumed. nil controller → immediate no-op fast path (Story 44.2 AC#2).
//
// Story 44.2 review P3+P4: emit ScriptStmtResumed on every exit path that
// emitted ScriptStmtPaused (including ctx-cancellation) to keep Timeline
// pairings symmetric. Fetch ResumedCh() BEFORE the IsSuspendRequested check
// to close the TOCTOU race where a fast Unsuspend between the check and the
// fetch could hand back the new (unclosed) chan instead of the about-to-close
// old chan.
func (e *ScriptExecutor) waitIfSuspended(ctx context.Context, stmtKind string, line int) error {
	ctrl := e.loadSuspendController()
	if ctrl == nil {
		return nil
	}
	// Fetch the chan BEFORE the IsSuspendRequested check so that a concurrent
	// Unsuspend either (a) hands us the old chan that it then closes — select
	// wakes immediately, OR (b) hands us the new chan but IsSuspendRequested
	// already reads false — we short-circuit without emitting an unpaired
	// Paused. Reversing the order would let case-(b) hand back a stale-old
	// chan that the post-Unsuspend close has already missed.
	ch := ctrl.ResumedCh()
	if hasEnded(ctrl) {
		return errScriptTerminated
	}
	if !ctrl.IsSuspendRequested() {
		return nil
	}
	e.emitEvent(ScriptStmtPaused, line, "", map[string]any{
		"stmt_kind": stmtKind,
		"reason":    "user_paused",
	})
	select {
	case <-ctx.Done():
		e.emitEvent(ScriptStmtResumed, line, "", map[string]any{
			"stmt_kind": stmtKind,
			"reason":    "ctx_cancelled",
		})
		return ctx.Err()
	case <-ch:
		// Resumed, or killed while paused: a kill wakes us the same way.
		if hasEnded(ctrl) {
			e.emitEvent(ScriptStmtResumed, line, "", map[string]any{
				"stmt_kind": stmtKind,
				"reason":    "terminated",
			})
			return errScriptTerminated
		}
	}
	e.emitEvent(ScriptStmtResumed, line, "", map[string]any{
		"stmt_kind": stmtKind,
	})
	return nil
}

// errScriptTerminated ends a script whose process was killed.
var errScriptTerminated = errors.New("script terminated")

// hasEnded reports whether the process behind ctrl was killed. Controllers that
// cannot tell are taken to be alive.
func hasEnded(ctrl SuspendController) bool {
	t, ok := ctrl.(interface{ HasEnded() bool })
	return ok && t.HasEnded()
}

// NewScriptExecutor creates a ScriptExecutor with the given spawner and environment.
func NewScriptExecutor(spawner KernelSpawner, env *Environment) *ScriptExecutor {
	return NewScriptExecutorWithReader(spawner, env, &OSFileReader{})
}

// NewScriptExecutorWithReader creates a ScriptExecutor with an injected FileReader.
func NewScriptExecutorWithReader(spawner KernelSpawner, env *Environment, reader FileReader) *ScriptExecutor {
	captures := make(map[string]*SpawnResult)
	env.captures = captures
	return &ScriptExecutor{
		spawner:     spawner,
		env:         env,
		captures:    captures,
		fileReader:  reader,
		sourceStack: make(map[string]bool),
	}
}

// SetScriptDir sets the base directory for resolving relative source paths.
func (e *ScriptExecutor) SetScriptDir(dir string) {
	e.scriptDir = dir
}

// SetFileReader sets the file reader implementation.
func (e *ScriptExecutor) SetFileReader(r FileReader) {
	e.fileReader = r
}

// Execute runs each statement in order using recursive block execution.
// Supports export, spawn, pipeline, if/else/end, assignment spawn, and on-error.
func (e *ScriptExecutor) Execute(ctx context.Context, script *Script) (*ScriptResult, error) {
	start := time.Now()
	result := &ScriptResult{}
	stageNum := 0
	totalStages := countExecutableStages(script)

	e.functions = script.Functions

	_, err := e.executeBlock(ctx, script.Statements, result, &stageNum, totalStages)
	result.Elapsed = time.Since(start)

	if exitErr, ok := errors.AsType[*ErrScriptExit](err); ok {
		result.LastExitCode = exitErr.Code
		return result, nil
	}
	if _, ok := errors.AsType[*ErrFnReturn](err); ok {
		return nil, fmt.Errorf("return outside function")
	}
	if err != nil {
		return nil, err
	}
	if result.LastExitCode == 0 {
		result.LastExitCode = result.parallelExit
	}
	return result, nil
}

// emitEvent delivers a ScriptEvent to the OnEvent hook if one is attached.
// Fast-path: when OnEvent is nil this is a single load+compare and returns
// without allocating Meta-related state in the caller's hot path.
//
// Panic isolation: a deferred recover ensures a faulty observer (Story 43.2
// AC#1) can never bring down the script-runner. Per the same AC the helper
// performs no IO and no blocking — the kernel-side EmitScriptEvent receives
// the event on the same goroutine and writes asynchronously via the existing
// emitEvent path (see kernel/observe.go).
func (e *ScriptExecutor) emitEvent(kind ScriptEventKind, line int, intent string, meta map[string]any) {
	if e.OnEvent == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[script_exec] OnEvent hook panic (kind=%s line=%d): %v", kind, line, r)
		}
	}()
	e.OnEvent(ScriptEvent{Kind: kind, Line: line, Intent: intent, Meta: meta})
}

// conditionString renders a Condition back to a short human-readable form
// ("$var.prop == value") for the ScriptCondition / ScriptWhileIter event
// payloads. Output is intentionally ASCII-only and unquoted so it matches
// what the script parser would accept verbatim — copying a condition out
// of Timeline back into a script must round-trip (the parser does not
// strip quotes; quoting the RHS here would silently turn `!= 5` into
// `!= "5"` and break the script).
func conditionString(cond *Condition) string {
	if cond == nil {
		return ""
	}
	var sb strings.Builder
	sb.WriteByte('$')
	sb.WriteString(cond.VarName)
	if cond.Property != "" {
		sb.WriteByte('.')
		sb.WriteString(cond.Property)
	}
	sb.WriteByte(' ')
	sb.WriteString(cond.Operator)
	sb.WriteByte(' ')
	sb.WriteString(cond.Value)
	return sb.String()
}

// executeBlock runs stmts in order. stopped reports that a statement failed and
// ends the script; every enclosing block has to pass it on.
func (e *ScriptExecutor) executeBlock(ctx context.Context, stmts []Statement,
	result *ScriptResult, stageNum *int, totalStages int) (stopped bool, err error) {

	for _, stmt := range stmts {
		// Story 44.2: park at the statement boundary if a SIGPAUSE-driven
		// suspend is in flight, BEFORE emitting Begin / checking ctx — so the
		// suspend anchor lands at the not-yet-run statement and resume picks
		// up exactly here (no skip, no replay).
		if err := e.waitIfSuspended(ctx, string(stmt.Kind), stmt.Line); err != nil {
			return false, err
		}
		// Story 43.2 (OBS-1): emit Begin BEFORE the ctx.Err() check so a
		// statement that we are about to skip due to cancellation still
		// produces a Begin/End pair (with error="context canceled"). Without
		// this, Timeline silently drops the cancelled-at statement and shows
		// the previous one as the last activity.
		if e.OnEvent != nil {
			e.emitEvent(ScriptStmtBegin, stmt.Line, "", map[string]any{
				"stmt_kind": string(stmt.Kind),
			})
		}
		if err := ctx.Err(); err != nil {
			if e.OnEvent != nil {
				e.emitEvent(ScriptStmtEnd, stmt.Line, "", map[string]any{
					"stmt_kind": string(stmt.Kind),
					"error":     err.Error(),
				})
			}
			return false, err
		}

		stop, stmtExitCode, stmtErr := e.executeStatement(ctx, stmt, result, stageNum, totalStages)

		if e.OnEvent != nil {
			endMeta := map[string]any{
				"stmt_kind": string(stmt.Kind),
			}
			if stmtErr != nil && !isFlowControl(stmtErr) {
				// Flow-control sentinels (ErrFnReturn / ErrScriptExit) are
				// intentional jumps, not failures — they're propagated via
				// the err return below, but the End event omits the error
				// label so Timeline does not paint them red.
				endMeta["error"] = stmtErr.Error()
			}
			// D1: exit_code reflects THIS statement's own outcome (from
			// executeStatement), not the sticky global result.LastExitCode
			// — wrappers (if/while/for/fn/source/parallel) do not bleed a
			// child's exit_code into their own End event.
			if stmtExitCode != 0 {
				endMeta["exit_code"] = stmtExitCode
			}
			// P10: signal that this statement aborted the enclosing block
			// even though it returned no error (e.g. spawn with no assign
			// and non-zero exit). Timeline can render this distinct from
			// a normal success.
			if stop && stmtErr == nil {
				endMeta["stopped"] = true
			}
			e.emitEvent(ScriptStmtEnd, stmt.Line, "", endMeta)
		}

		if stmtErr != nil {
			return false, stmtErr
		}
		if stop {
			return true, nil
		}
	}
	return false, nil
}

// isFlowControl reports whether err is a script flow-control sentinel
// (function return or controlled exit) rather than a real failure. Used to
// keep ScriptStmtEnd events truthful: a clean `return` from inside a function
// must not paint the statement as errored.
func isFlowControl(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := errors.AsType[*ErrFnReturn](err); ok {
		return true
	}
	var exit *ErrScriptExit
	return errors.As(err, &exit)
}

// executeStatement dispatches a single Statement and reports back to the
// caller whether the surrounding block should stop early. stop==true means
// "the original switch returned nil from the block" (a non-error abort, e.g.
// spawn failure with no on-error and no assignment); stop==false means the
// caller should keep iterating. exitCode is the statement's own exit code
// (NOT the sticky global result.LastExitCode) — wrapper statements
// (if/while/for/fn/source/parallel) return 0 to avoid bleeding a child's
// exit_code into the wrapper's End event. Leaf statements that produce an
// exit code (spawn, pipeline, wait) capture the value at the moment it is
// produced, even if a subsequent assign-zeroing clears the global.
//
// All emit points for ScriptSpawn / ScriptCondition / ScriptWhileIter live
// inside this method so the call-site ordering required by AC#2 (Spawn
// strictly precedes its StmtEnd, Condition precedes the body, etc.) is
// preserved.
func (e *ScriptExecutor) executeStatement(ctx context.Context, stmt Statement,
	result *ScriptResult, stageNum *int, totalStages int) (stop bool, stmtExitCode int, err error) {

	switch stmt.Kind {
	case StmtExport:
		expandedValue := e.env.Expand(stmt.Export.Value)
		e.env.Set(stmt.Export.Key, expandedValue)

	case StmtArrayLit:
		items := make([]string, len(stmt.ArrayLit.Items))
		for i, item := range stmt.ArrayLit.Items {
			items[i] = e.env.Expand(item)
		}
		e.env.SetArray(stmt.Assign, items)

	case StmtMapLit:
		m := make(map[string]string, len(stmt.MapLit.Entries))
		for _, entry := range stmt.MapLit.Entries {
			m[entry.Key] = e.env.Expand(entry.Value)
		}
		e.env.SetMap(stmt.Assign, m)

	case StmtAssignIndex:
		ia := stmt.IndexAssign
		arr, ok := e.env.GetArray(ia.VarName)
		if !ok {
			return false, 0, fmt.Errorf("line %d: variable %q is not an array", stmt.Line, ia.VarName)
		}
		expandedIdx := e.env.Expand(ia.Index)
		idx, atoiErr := strconv.Atoi(expandedIdx)
		if atoiErr != nil {
			return false, 0, fmt.Errorf("line %d: invalid array index %q", stmt.Line, ia.Index)
		}
		if idx < 0 || idx >= len(arr) {
			return false, 0, fmt.Errorf("line %d: array %q index %d out of range (length %d)", stmt.Line, ia.VarName, idx, len(arr))
		}
		arr[idx] = e.env.Expand(ia.Value)
		e.env.SetArray(ia.VarName, arr)

	case StmtAssignProp:
		pa := stmt.PropAssign
		m, ok := e.env.GetMap(pa.VarName)
		if !ok {
			return false, 0, fmt.Errorf("line %d: variable %q is not a map", stmt.Line, pa.VarName)
		}
		m[pa.Property] = e.env.Expand(pa.Value)
		e.env.SetMap(pa.VarName, m)

	case StmtSpawn:
		*stageNum++
		expandedIntent, expandErr := e.env.ExpandStrict(stmt.Spawn.Intent)
		if expandErr != nil {
			return false, 0, fmt.Errorf("line %d: %w", stmt.Line, expandErr)
		}
		expandedAgent, expandErr := e.env.ExpandStrict(stmt.Spawn.Agent)
		if expandErr != nil {
			return false, 0, fmt.Errorf("line %d: --agent: %w", stmt.Line, expandErr)
		}
		expandedModel, expandErr := e.env.ExpandStrict(stmt.Spawn.Model)
		if expandErr != nil {
			return false, 0, fmt.Errorf("line %d: --model: %w", stmt.Line, expandErr)
		}
		expandedProvider, expandedFbProvider, expandedFbModel, expandedEffort, expandedTools, provErr := expandSpawnProviders(e.env, stmt.Spawn, "", stmt.Line)
		if provErr != nil {
			return false, 0, provErr
		}
		if e.OnStageStart != nil {
			e.OnStageStart(*stageNum, totalStages, expandedIntent)
		}
		// OBS-1: ScriptSpawn fires before SpawnAndWait so Timeline can show
		// "we entered spawn, then waited" — the matched StmtEnd from
		// executeBlock fires after this returns, preserving call-site order.
		if e.OnEvent != nil {
			e.emitEvent(ScriptSpawn, stmt.Line, expandedIntent, map[string]any{
				"intent":           expandedIntent,
				"agent":            expandedAgent,
				"model":            expandedModel,
				"provider":         expandedProvider,
				"reasoning_effort": expandedEffort,
				"tools":            expandedTools,
				"assign":           stmt.Assign,
			})
		}
		res, exitCode, tokens, spawnErr := e.spawner.SpawnAndWait(ctx, SpawnRequest{
			Intent:           expandedIntent,
			Agent:            expandedAgent,
			Model:            expandedModel,
			Provider:         expandedProvider,
			FallbackProvider: expandedFbProvider,
			FallbackModel:    expandedFbModel,
			ReasoningEffort:  expandedEffort,
			Tools:            expandedTools,
		})
		if spawnErr != nil {
			return false, 0, fmt.Errorf("spawn: %w", spawnErr)
		}
		if stmt.Spawn.ResultLastLine {
			res = extractLastLine(res)
		}
		result.LastResult = res
		result.LastExitCode = exitCode
		result.TotalTokens += tokens
		// D1: capture spawn's own exit code BEFORE the assign-zeroing below
		// clears the global. End event must reflect what THIS spawn produced.
		stmtExitCode = exitCode

		if stmt.Assign != "" {
			e.captures[stmt.Assign] = &SpawnResult{
				ExitCode: exitCode, Result: res, Tokens: tokens,
			}
			e.env.Set(stmt.Assign, res)
		}

		if exitCode != 0 && stmt.OnError != nil {
			*stageNum++
			hIntent, hExpandErr := e.env.ExpandStrict(stmt.OnError.Intent)
			if hExpandErr != nil {
				return false, 0, fmt.Errorf("line %d: on-error: %w", stmt.Line, hExpandErr)
			}
			hAgent, hExpandErr := e.env.ExpandStrict(stmt.OnError.Agent)
			if hExpandErr != nil {
				return false, 0, fmt.Errorf("line %d: on-error: --agent: %w", stmt.Line, hExpandErr)
			}
			hModel, hExpandErr := e.env.ExpandStrict(stmt.OnError.Model)
			if hExpandErr != nil {
				return false, 0, fmt.Errorf("line %d: on-error: --model: %w", stmt.Line, hExpandErr)
			}
			hProvider, hFbProvider, hFbModel, hEffort, hTools, hPErr := expandSpawnProviders(e.env, stmt.OnError, "on-error: ", stmt.Line)
			if hPErr != nil {
				return false, 0, hPErr
			}
			if e.OnStageStart != nil {
				e.OnStageStart(*stageNum, totalStages, hIntent)
			}
			hRes, hExitCode, hTokens, hErr := e.spawner.SpawnAndWait(
				ctx, SpawnRequest{
					Intent:           hIntent,
					Agent:            hAgent,
					Model:            hModel,
					Provider:         hProvider,
					FallbackProvider: hFbProvider,
					FallbackModel:    hFbModel,
					ReasoningEffort:  hEffort,
					Tools:            hTools,
				})
			if hErr != nil {
				return false, 0, fmt.Errorf("on-error: %w", hErr)
			}
			if stmt.OnError.ResultLastLine {
				hRes = extractLastLine(hRes)
			}
			result.LastResult = hRes
			result.LastExitCode = hExitCode
			result.TotalTokens += hTokens
			// D1: on-error handler's exit code supersedes — the statement's
			// final outcome IS the handler's outcome.
			stmtExitCode = hExitCode

			if stmt.Assign != "" {
				e.captures[stmt.Assign] = &SpawnResult{
					ExitCode: hExitCode, Result: hRes, Tokens: hTokens,
				}
				e.env.Set(stmt.Assign, hRes)
			}
		}

		// When result is assigned to a variable, the script handles errors
		// via the variable — don't let LastExitCode leak to loop break checks.
		if stmt.Assign != "" {
			result.LastExitCode = 0
		}

		if result.LastExitCode != 0 && stmt.Assign == "" {
			return true, stmtExitCode, nil
		}

	case StmtPipeline:
		*stageNum++
		expanded, expandErr := expandPipelineCommandsStrict(e.env, stmt.Pipeline)
		if expandErr != nil {
			return false, 0, fmt.Errorf("line %d: %w", stmt.Line, expandErr)
		}
		if e.OnStageStart != nil {
			e.OnStageStart(*stageNum, totalStages, "pipeline")
		}
		pExec := NewPipelineExecutor(e.spawner)
		pResult, pErr := pExec.Execute(ctx, expanded)
		if pErr != nil {
			return false, 0, fmt.Errorf("pipeline: %w", pErr)
		}
		if len(pResult.Stages) > 0 {
			last := pResult.Stages[len(pResult.Stages)-1]
			result.LastResult = last.Result
			result.LastExitCode = last.ExitCode
			stmtExitCode = last.ExitCode
		}
		result.TotalTokens += pResult.TotalTokens

		if result.LastExitCode != 0 && stmt.OnError != nil {
			*stageNum++
			hIntent, hExpandErr := e.env.ExpandStrict(stmt.OnError.Intent)
			if hExpandErr != nil {
				return false, 0, fmt.Errorf("line %d: on-error: %w", stmt.Line, hExpandErr)
			}
			hAgent, hExpandErr := e.env.ExpandStrict(stmt.OnError.Agent)
			if hExpandErr != nil {
				return false, 0, fmt.Errorf("line %d: on-error: --agent: %w", stmt.Line, hExpandErr)
			}
			hModel, hExpandErr := e.env.ExpandStrict(stmt.OnError.Model)
			if hExpandErr != nil {
				return false, 0, fmt.Errorf("line %d: on-error: --model: %w", stmt.Line, hExpandErr)
			}
			hProvider, hFbProvider, hFbModel, hEffort, hTools, hPErr := expandSpawnProviders(e.env, stmt.OnError, "on-error: ", stmt.Line)
			if hPErr != nil {
				return false, 0, hPErr
			}
			if e.OnStageStart != nil {
				e.OnStageStart(*stageNum, totalStages, hIntent)
			}
			hRes, hExitCode, hTokens, hErr := e.spawner.SpawnAndWait(
				ctx, SpawnRequest{
					Intent:           hIntent,
					Agent:            hAgent,
					Model:            hModel,
					Provider:         hProvider,
					FallbackProvider: hFbProvider,
					FallbackModel:    hFbModel,
					ReasoningEffort:  hEffort,
					Tools:            hTools,
				})
			if hErr != nil {
				return false, 0, fmt.Errorf("on-error: %w", hErr)
			}
			if stmt.OnError.ResultLastLine {
				hRes = extractLastLine(hRes)
			}
			result.LastResult = hRes
			result.LastExitCode = hExitCode
			result.TotalTokens += hTokens
			stmtExitCode = hExitCode
		}

		if result.LastExitCode != 0 {
			return true, stmtExitCode, nil
		}

	case StmtParallel:
		if parErr := e.executeParallel(ctx, stmt, result, stageNum, totalStages); parErr != nil {
			return false, 0, parErr
		}

	case StmtIf:
		left, match, condErr := e.evalConditionWithLeft(&stmt.If.Condition)
		if condErr != nil {
			// P3: emit ScriptCondition with error BEFORE returning, so
			// Timeline can show which condition failed to evaluate.
			if e.OnEvent != nil {
				e.emitEvent(ScriptCondition, stmt.Line, "", map[string]any{
					"condition": conditionString(&stmt.If.Condition),
					"left":      left,
					"result":    false,
					"error":     condErr.Error(),
				})
			}
			return false, 0, fmt.Errorf("if condition: %w", condErr)
		}
		if e.OnEvent != nil {
			e.emitEvent(ScriptCondition, stmt.Line, "", map[string]any{
				"condition": conditionString(&stmt.If.Condition),
				"left":      left,
				"result":    match,
			})
		}
		var branch []Statement
		if match {
			branch = stmt.If.Then
		} else {
			branch = stmt.If.Else
		}
		if len(branch) > 0 {
			// Wrapper: do NOT propagate child exit to our own End event
			// (the child's own End already carried it). Just request stop.
			if stopped, blockErr := e.executeBlock(ctx, branch, result, stageNum, totalStages); stopped || blockErr != nil {
				return stopped, 0, blockErr
			}
		}

	case StmtFor:
		list := stmt.For.List
		if len(list) == 1 && strings.HasPrefix(list[0], "$") {
			varName := list[0][1:]
			if arr, ok := e.env.GetArray(varName); ok {
				list = arr
			}
		}
		for _, item := range list {
			// Story 44.2: suspend boundary at each iteration head — a SIGPAUSE
			// arriving mid-loop parks here before the next iteration body.
			if susErr := e.waitIfSuspended(ctx, string(stmt.Kind), stmt.Line); susErr != nil {
				return false, 0, susErr
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return false, 0, ctxErr
			}
			e.env.Set(stmt.For.VarName, e.env.Expand(item))
			if stopped, blockErr := e.executeBlock(ctx, stmt.For.Body, result, stageNum, totalStages); stopped || blockErr != nil {
				e.env.Delete(stmt.For.VarName)
				return stopped, 0, blockErr
			}
		}
		e.env.Delete(stmt.For.VarName)

	case StmtWhile:
		iterations := 0
		for {
			// Story 44.2: suspend boundary at each iteration head — without
			// this, a while-true loop (dev-auto.ash) would keep evaluating its
			// condition and never park after a SIGPAUSE between iterations.
			if susErr := e.waitIfSuspended(ctx, string(stmt.Kind), stmt.Line); susErr != nil {
				return false, 0, susErr
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return false, 0, ctxErr
			}
			left, match, condErr := e.evalConditionWithLeft(&stmt.While.Condition)
			if condErr != nil {
				// P3: emit ScriptCondition with error before returning.
				if e.OnEvent != nil {
					e.emitEvent(ScriptCondition, stmt.Line, "", map[string]any{
						"condition": conditionString(&stmt.While.Condition),
						"left":      left,
						"result":    false,
						"error":     condErr.Error(),
					})
				}
				return false, 0, fmt.Errorf("while condition: %w", condErr)
			}
			if e.OnEvent != nil {
				e.emitEvent(ScriptCondition, stmt.Line, "", map[string]any{
					"condition": conditionString(&stmt.While.Condition),
					"left":      left,
					"result":    match,
				})
			}
			if !match {
				break
			}
			iterations++
			if e.OnEvent != nil {
				e.emitEvent(ScriptWhileIter, stmt.Line, "", map[string]any{
					"iteration": iterations,
					"condition": conditionString(&stmt.While.Condition),
				})
			}
			if stopped, blockErr := e.executeBlock(ctx, stmt.While.Body, result, stageNum, totalStages); stopped || blockErr != nil {
				return stopped, 0, blockErr
			}
			if iterations >= MaxLoopIterations {
				return false, 0, fmt.Errorf("while loop exceeded maximum iterations (%d), possible infinite loop", MaxLoopIterations)
			}
		}

	case StmtBuiltin:
		// Capture LastExitCode before/after so `wait` (which sets it) surfaces
		// in this statement's End event; other builtins (sleep, exit) leave
		// the global untouched and we report 0.
		preExitCode := result.LastExitCode
		if biErr := e.executeBuiltin(ctx, stmt.Builtin, result); biErr != nil {
			return false, 0, biErr
		}
		if result.LastExitCode != preExitCode {
			stmtExitCode = result.LastExitCode
		}

	case StmtFnDef:
		// definitions are registered at parse time, not executed

	case StmtFnCall:
		if _, isBuiltin := builtinFunctions[stmt.FnCall.Name]; isBuiltin {
			returnVal, biErr := e.executeBuiltinFn(ctx, stmt)
			if biErr != nil {
				return false, 0, fmt.Errorf("line %d: %w", stmt.Line, biErr)
			}
			if stmt.Assign != "" && stmt.FnCall.Name != "keys" {
				e.env.Set(stmt.Assign, returnVal)
			}
			break
		}

		fnDef, ok := e.functions[stmt.FnCall.Name]
		if !ok {
			return false, 0, fmt.Errorf("undefined function %q", stmt.FnCall.Name)
		}
		if e.callDepth >= MaxCallDepth {
			return false, 0, fmt.Errorf("maximum call depth (%d) exceeded, possible infinite recursion", MaxCallDepth)
		}

		expandedArgs := make([]string, len(stmt.FnCall.Args))
		for i, arg := range stmt.FnCall.Args {
			expandedArgs[i] = e.env.Expand(arg)
		}

		type saveEntry struct {
			value   string
			existed bool
		}
		saved := make(map[string]saveEntry)
		for i, paramName := range fnDef.Params {
			if old, ok := e.env.Get(paramName); ok {
				saved[paramName] = saveEntry{value: old, existed: true}
			} else {
				saved[paramName] = saveEntry{existed: false}
			}
			e.env.Set(paramName, expandedArgs[i])
		}

		e.callDepth++
		stopped, fnErr := e.executeBlock(ctx, fnDef.Body, result, stageNum, totalStages)
		e.callDepth--

		for paramName, entry := range saved {
			if entry.existed {
				e.env.Set(paramName, entry.value)
			} else {
				e.env.Delete(paramName)
			}
		}

		returnValue := ""
		if returnErr, ok := errors.AsType[*ErrFnReturn](fnErr); ok {
			returnValue = returnErr.Value
			fnErr = nil
		}
		if stopped || fnErr != nil {
			return stopped, 0, fnErr
		}
		if stmt.Assign != "" {
			e.env.Set(stmt.Assign, returnValue)
		}

	case StmtReturn:
		value := ""
		if stmt.Return.Value != "" {
			value = e.expandReturnValue(stmt.Return.Value)
		}
		return false, 0, &ErrFnReturn{Value: value}

	case StmtSource:
		if stopped, srcErr := e.executeSource(ctx, stmt, result, stageNum, totalStages); stopped || srcErr != nil {
			return stopped, 0, srcErr
		}
	}
	return false, stmtExitCode, nil
}

func (e *ScriptExecutor) executeSource(ctx context.Context, stmt Statement, result *ScriptResult, stageNum *int, totalStages int) (stopped bool, err error) {
	expandedPath, err := e.env.ExpandStrict(stmt.Source.Path)
	if err != nil {
		return false, fmt.Errorf("line %d: source: %w", stmt.Line, err)
	}

	// Resolve relative paths based on scriptDir
	if !filepath.IsAbs(expandedPath) {
		base := e.scriptDir
		if base == "" {
			base, _ = filepath.Abs(".")
		}
		expandedPath = filepath.Join(base, expandedPath)
	}
	absPath, err := filepath.Abs(expandedPath)
	if err != nil {
		return false, fmt.Errorf("line %d: source %q: %w", stmt.Line, expandedPath, err)
	}

	// Circular reference detection
	if e.sourceStack[absPath] {
		return false, fmt.Errorf("line %d: source %q: circular reference detected", stmt.Line, stmt.Source.Path)
	}

	content, err := e.fileReader.ReadFile(absPath)
	if err != nil {
		return false, fmt.Errorf("line %d: source %q: %w", stmt.Line, stmt.Source.Path, err)
	}

	content = stripShebang(content)

	sourcedScript, err := ParseScript(content)
	if err != nil {
		return false, fmt.Errorf("line %d: source %q: %w", stmt.Line, stmt.Source.Path, err)
	}

	// Register sourced script's functions into current function table
	maps.Copy(e.functions, sourcedScript.Functions)

	// Push source stack, save and set scriptDir
	e.sourceStack[absPath] = true
	prevDir := e.scriptDir
	e.scriptDir = filepath.Dir(absPath)

	stopped, err = e.executeBlock(ctx, sourcedScript.Statements, result, stageNum, totalStages)

	// Restore scriptDir and pop source stack
	e.scriptDir = prevDir
	delete(e.sourceStack, absPath)

	return stopped, err
}

func (e *ScriptExecutor) executeBuiltin(ctx context.Context, stmt *BuiltinStmt, result *ScriptResult) error {
	switch stmt.Command {
	case "wait":
		expanded := e.env.Expand(stmt.Args[0])
		pid, err := strconv.Atoi(expanded)
		if err != nil {
			return fmt.Errorf("wait: invalid PID %q: %w", expanded, err)
		}
		exitCode, err := e.spawner.Wait(ctx, pid)
		if err != nil {
			return fmt.Errorf("wait: %w", err)
		}
		result.LastExitCode = exitCode
		return nil

	case "sleep":
		d, err := time.ParseDuration(stmt.Args[0])
		if err != nil {
			return fmt.Errorf("sleep: invalid duration: %w", err)
		}
		select {
		case <-time.After(d):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}

	case "exit":
		code, err := strconv.Atoi(stmt.Args[0])
		if err != nil {
			return fmt.Errorf("exit: invalid code %q: %w", stmt.Args[0], err)
		}
		return &ErrScriptExit{Code: code}
	}

	return fmt.Errorf("unknown builtin command: %q", stmt.Command)
}

type parallelTask struct {
	idx                     int
	stmt                    Statement
	expandedIntent          string
	expandedAgent           string
	expandedModel           string
	expandedProvider        string
	expandedFbProvider      string
	expandedFbModel         string
	expandedEffort          string
	expandedTools           []string
	expandedOnError         string
	expandedOnErrAgent      string
	expandedOnErrModel      string
	expandedOnErrProvider   string
	expandedOnErrFbProvider string
	expandedOnErrFbModel    string
	expandedOnErrEffort     string
	expandedOnErrTools      []string
	expandedPipeline        *Pipeline
}

type parallelResult struct {
	result   string
	exitCode int
	tokens   int
	err      error
}

func (e *ScriptExecutor) executeParallel(ctx context.Context, stmt Statement, result *ScriptResult, stageNum *int, totalStages int) error {
	body := stmt.Parallel.Body
	if len(body) == 0 {
		return nil
	}

	// Phase A: sequentially expand all intents on the main goroutine
	tasks := make([]parallelTask, 0, len(body))
	for idx, s := range body {
		task := parallelTask{idx: idx, stmt: s}
		switch s.Kind {
		case StmtSpawn:
			expanded, err := e.env.ExpandStrict(s.Spawn.Intent)
			if err != nil {
				return fmt.Errorf("line %d: %w", s.Line, err)
			}
			task.expandedIntent = expanded
			task.expandedAgent, err = e.env.ExpandStrict(s.Spawn.Agent)
			if err != nil {
				return fmt.Errorf("line %d: --agent: %w", s.Line, err)
			}
			task.expandedModel, err = e.env.ExpandStrict(s.Spawn.Model)
			if err != nil {
				return fmt.Errorf("line %d: --model: %w", s.Line, err)
			}
			task.expandedProvider, task.expandedFbProvider, task.expandedFbModel, task.expandedEffort, task.expandedTools, err = expandSpawnProviders(e.env, s.Spawn, "", s.Line)
			if err != nil {
				return err
			}
		case StmtPipeline:
			expanded, err := expandPipelineCommandsStrict(e.env, s.Pipeline)
			if err != nil {
				return fmt.Errorf("line %d: %w", s.Line, err)
			}
			task.expandedPipeline = expanded
		}
		if s.OnError != nil {
			expandedOnErr, err := e.env.ExpandStrict(s.OnError.Intent)
			if err != nil {
				return fmt.Errorf("line %d: on-error: %w", s.Line, err)
			}
			task.expandedOnError = expandedOnErr
			task.expandedOnErrAgent, err = e.env.ExpandStrict(s.OnError.Agent)
			if err != nil {
				return fmt.Errorf("line %d: on-error: --agent: %w", s.Line, err)
			}
			task.expandedOnErrModel, err = e.env.ExpandStrict(s.OnError.Model)
			if err != nil {
				return fmt.Errorf("line %d: on-error: --model: %w", s.Line, err)
			}
			task.expandedOnErrProvider, task.expandedOnErrFbProvider, task.expandedOnErrFbModel, task.expandedOnErrEffort, task.expandedOnErrTools, err = expandSpawnProviders(e.env, s.OnError, "on-error: ", s.Line)
			if err != nil {
				return err
			}
		}
		tasks = append(tasks, task)
	}

	// Phase B: execute all tasks in parallel
	results := make([]parallelResult, len(tasks))
	var wg sync.WaitGroup
	wg.Add(len(tasks))
	for i, task := range tasks {
		go func(idx int, t parallelTask) {
			defer wg.Done()
			switch t.stmt.Kind {
			case StmtSpawn:
				// D2: emit ScriptSpawn for spawns launched inside `parallel`.
				// OnEvent contract requires implementations to be thread-safe
				// because this fires from a worker goroutine, not the main
				// executor goroutine.
				if e.OnEvent != nil {
					e.emitEvent(ScriptSpawn, t.stmt.Line, t.expandedIntent, map[string]any{
						"intent":           t.expandedIntent,
						"agent":            t.expandedAgent,
						"model":            t.expandedModel,
						"provider":         t.expandedProvider,
						"reasoning_effort": t.expandedEffort,
						"tools":            t.expandedTools,
						"assign":           t.stmt.Assign,
						"parallel":         true,
					})
				}
				res, exitCode, tokens, err := e.spawner.SpawnAndWait(ctx, SpawnRequest{
					Intent:           t.expandedIntent,
					Agent:            t.expandedAgent,
					Model:            t.expandedModel,
					Provider:         t.expandedProvider,
					FallbackProvider: t.expandedFbProvider,
					FallbackModel:    t.expandedFbModel,
					ReasoningEffort:  t.expandedEffort,
					Tools:            t.expandedTools,
				})
				if err == nil && t.stmt.Spawn.ResultLastLine {
					res = extractLastLine(res)
				}
				results[idx] = parallelResult{result: res, exitCode: exitCode, tokens: tokens, err: err}
			case StmtPipeline:
				pExec := NewPipelineExecutor(e.spawner)
				pResult, err := pExec.Execute(ctx, t.expandedPipeline)
				if err != nil {
					results[idx] = parallelResult{err: err}
				} else {
					pr := parallelResult{tokens: pResult.TotalTokens}
					if len(pResult.Stages) > 0 {
						last := pResult.Stages[len(pResult.Stages)-1]
						pr.result = last.Result
						pr.exitCode = last.ExitCode
					}
					results[idx] = pr
				}
			}
			if pr := results[idx]; pr.exitCode != 0 && pr.err == nil && t.stmt.OnError != nil {
				results[idx] = e.runParallelOnError(ctx, t, pr)
			}
		}(i, task)
	}
	wg.Wait()

	// Phase C: sequentially collect results on the main goroutine
	var firstErr error
	for i, pr := range results {
		if pr.err != nil {
			if firstErr == nil {
				firstErr = pr.err
			}
			continue
		}
		result.TotalTokens += pr.tokens
		result.LastResult = pr.result
		if pr.exitCode != 0 && tasks[i].stmt.Assign == "" && result.parallelExit == 0 {
			result.parallelExit = pr.exitCode
		}
		*stageNum++
		if e.OnStageStart != nil {
			intent := tasks[i].expandedIntent
			if tasks[i].stmt.Kind == StmtPipeline {
				intent = "pipeline"
			}
			e.OnStageStart(*stageNum, totalStages, intent)
		}

		s := tasks[i].stmt
		if s.Assign != "" {
			e.captures[s.Assign] = &SpawnResult{
				ExitCode: pr.exitCode, Result: pr.result, Tokens: pr.tokens,
			}
			e.env.Set(s.Assign, pr.result)
		}
	}

	result.LastExitCode = 0 // failures are in parallelExit
	return firstErr
}

// runParallelOnError runs the on-error handler of a failed task. Its outcome
// replaces that of the task; the tokens add up.
func (e *ScriptExecutor) runParallelOnError(ctx context.Context, t parallelTask, failed parallelResult) parallelResult {
	if e.OnEvent != nil {
		e.emitEvent(ScriptSpawn, t.stmt.Line, t.expandedOnError, map[string]any{
			"intent":           t.expandedOnError,
			"agent":            t.expandedOnErrAgent,
			"model":            t.expandedOnErrModel,
			"provider":         t.expandedOnErrProvider,
			"reasoning_effort": t.expandedOnErrEffort,
			"tools":            t.expandedOnErrTools,
			"assign":           t.stmt.Assign,
			"parallel":         true,
			"on_error":         true,
		})
	}
	res, exitCode, tokens, err := e.spawner.SpawnAndWait(ctx, SpawnRequest{
		Intent:           t.expandedOnError,
		Agent:            t.expandedOnErrAgent,
		Model:            t.expandedOnErrModel,
		Provider:         t.expandedOnErrProvider,
		FallbackProvider: t.expandedOnErrFbProvider,
		FallbackModel:    t.expandedOnErrFbModel,
		ReasoningEffort:  t.expandedOnErrEffort,
		Tools:            t.expandedOnErrTools,
	})
	if err != nil {
		failed.err = err
		return failed
	}
	if t.stmt.OnError.ResultLastLine {
		res = extractLastLine(res)
	}
	return parallelResult{result: res, exitCode: exitCode, tokens: failed.tokens + tokens}
}

func (e *ScriptExecutor) expandReturnValue(val string) string {
	if strings.HasPrefix(val, "$") {
		ref := val[1:]
		if before, after, ok := strings.Cut(ref, "."); ok {
			varName := before
			property := after
			if capture, ok := e.captures[varName]; ok {
				switch property {
				case "result":
					return capture.Result
				case "exitcode":
					return strconv.Itoa(capture.ExitCode)
				}
			}
		}
	}
	return e.env.Expand(val)
}

func (e *ScriptExecutor) executeBuiltinFn(_ context.Context, stmt Statement) (string, error) {
	name := stmt.FnCall.Name
	args := stmt.FnCall.Args

	switch name {
	case "len":
		arg := args[0]
		varName := strings.TrimPrefix(arg, "$")
		n, err := e.env.LenOf(varName)
		if err != nil {
			return "", err
		}
		return strconv.Itoa(n), nil

	case "append":
		arrName := strings.TrimPrefix(args[0], "$")
		arr, ok := e.env.GetArray(arrName)
		if !ok {
			return "", fmt.Errorf("append: variable %q is not an array", arrName)
		}
		val := e.env.Expand(args[1])
		arr = append(arr, val)
		e.env.SetArray(arrName, arr)
		return "", nil

	case "keys":
		mapName := strings.TrimPrefix(args[0], "$")
		m, ok := e.env.GetMap(mapName)
		if !ok {
			return "", fmt.Errorf("keys: variable %q is not a map", mapName)
		}
		var keyList []string
		for k := range m {
			keyList = append(keyList, k)
		}
		sortStrings(keyList)
		if stmt.Assign != "" {
			e.env.SetArray(stmt.Assign, keyList)
		}
		return "", nil
	}

	return "", fmt.Errorf("unknown builtin function %q", name)
}

// evalConditionWithLeft evaluates a Condition and returns both the
// computed left-hand side (so OBS-1 ScriptCondition events can record what
// the executor actually saw) and the boolean match result. Story 43.2 AC#2
// requires `left` to surface in the event Meta alongside `condition` and
// `result`.
func (e *ScriptExecutor) evalConditionWithLeft(cond *Condition) (string, bool, error) {
	var left string

	// Handle ${...} brace expression (expanded at eval time)
	if strings.HasPrefix(cond.VarName, "{") && strings.HasSuffix(cond.VarName, "}") {
		expr := "$" + cond.VarName
		left = e.env.Expand(expr)
	} else if cond.Property != "" {
		// First check captures (spawn result properties)
		capture, ok := e.captures[cond.VarName]
		if ok {
			switch cond.Property {
			case "exitcode":
				left = strconv.Itoa(capture.ExitCode)
			case "result":
				left = capture.Result
			default:
				return "", false, fmt.Errorf("unknown property %q on %q", cond.Property, cond.VarName)
			}
		} else {
			// Try map property access
			m, mOk := e.env.GetMap(cond.VarName)
			if mOk {
				val, valOk := m[cond.Property]
				if valOk {
					left = val
				}
			} else {
				return "", false, fmt.Errorf("undefined result variable: %q", cond.VarName)
			}
		}
	} else {
		val, ok := e.env.Get(cond.VarName)
		if !ok {
			left = ""
		} else {
			left = val
		}
	}

	right := e.conditionValue(cond.Value)
	switch cond.Operator {
	case "==":
		return left, left == right, nil
	case "!=":
		return left, left != right, nil
	}
	return left, false, fmt.Errorf("unknown operator: %q", cond.Operator)
}

// conditionValue evaluates the right-hand side of a condition: '...' is literal,
// variables are expanded in "..." and in a bare word, where $NAME.result and
// $NAME.exitcode also work as on the left.
func (e *ScriptExecutor) conditionValue(raw string) string {
	if inner, ok := unquoteWhole(raw, '\''); ok {
		return inner
	}
	if inner, ok := unquoteWhole(raw, '"'); ok {
		return e.env.Expand(inner)
	}
	if ref, ok := strings.CutPrefix(raw, "$"); ok {
		if name, property, ok := strings.Cut(ref, "."); ok {
			if capture, ok := e.captures[name]; ok {
				switch property {
				case "exitcode":
					return strconv.Itoa(capture.ExitCode)
				case "result":
					return capture.Result
				}
			} else if m, ok := e.env.GetMap(name); ok {
				return m[property]
			}
		}
	}
	return e.env.Expand(raw)
}

// unquoteWhole strips a pair of quote characters that encloses all of s.
func unquoteWhole(s string, quote byte) (string, bool) {
	if len(s) < 2 || s[0] != quote || s[len(s)-1] != quote || strings.IndexByte(s[1:len(s)-1], quote) >= 0 {
		return s, false
	}
	return s[1 : len(s)-1], true
}
