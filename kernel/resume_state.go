package kernel

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	rnixctx "github.com/rnixai/rnix/context"
	"github.com/rnixai/rnix/drivers/llm"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

// defaultStepTimeout applies when neither the caller, the agent manifest nor a
// persisted snapshot says otherwise.
const defaultStepTimeout = 5 * time.Minute

const (
	interruptedToolResult = "[interrupted] This tool call was cut off when the process was suspended and has no result. " +
		"It may not have run at all. Check the current state before calling it again."
	lostChildResult = "[interrupted] The process was suspended while waiting for this child process and its result is not available. " +
		"Part of its work may already be done. Check the current state before spawning it again."
	cancelledInIntent = "cancelled while executing an intent"
	cliResumeNote     = "Note: this task was started earlier and is now being continued in a fresh session. " +
		"The earlier conversation is not available here and part of the work may already be done. " +
		"Check the current state before repeating any step that has side effects."
)

// launchConfigLocked snapshots the settings needed to resume p faithfully.
// Caller holds p.mu.
func (p *Process) launchConfigLocked() *vfs.LaunchConfig {
	lc := &vfs.LaunchConfig{
		StepTimeoutMs:       p.StepTimeout.Milliseconds(),
		MaxTokens:           p.Budget.MaxTokens,
		MaxCost:             p.Budget.MaxCost,
		UsedCost:            p.Budget.UsedCost,
		FallbackModel:       p.FallbackModel,
		FallbackProvider:    p.FallbackProvider,
		LoopThreshold:       p.LoopThreshold,
		CoarseLoopThreshold: p.CoarseLoopThreshold,
		CompactThreshold:    p.CompactThreshold,
		GracePeriodMs:       p.GracePeriod.Milliseconds(),
		AgentTemplate:       p.AgentTemplate,
		Depth:               p.Depth,
		PlanningDisabled:    !p.PlanningEnabled,
		ProjectDocDisabled:  !p.ProjectDocInjection,
		Language:            p.Language,
		FailedChildren:      p.failedChildren,
		CLIFollowUp:         p.cliFollowUp,
		CLISession:          p.cliSession,
		CLINewInput:         p.cliNewInput,
	}
	for _, ds := range p.DeferredSkills {
		lc.DeferredSkills = append(lc.DeferredSkills, vfs.DeferredSkill{
			Name: ds.Name, Description: ds.Description, SearchHint: ds.SearchHint,
		})
	}
	if p.pendingChild != nil {
		pc := *p.pendingChild
		lc.PendingChild = &pc
	}
	return lc
}

// restoreProcState copies everything a snapshot says about a process onto a new
// instance. It is shared by `rnix resume` and the daemon-restart loader so the
// two cannot drift apart. proc.ProjectConfig must already be set (the fallback
// provider may exist only at project level). It must run before
// rehydrateRuntimeStateFromDisk, which reads these fields.
func (k *KernelImpl) restoreProcState(proc *Process, info vfs.ProcInfo) {
	proc.Provider = info.Provider
	proc.Model = info.Model
	proc.ReasoningEffort = info.ReasoningEffort
	// Story 79.3: the drop_block latch survives resume on purpose — the stale
	// thinking blocks live in the history.
	proc.ThinkingBindingDrop = info.ThinkingBindingDrop
	proc.AllowedDevices = append([]string(nil), info.AllowedDevices...)
	// Story 37.6: keeps the anti-recursive-orchestration guard.
	proc.DeniedDevices = append([]string(nil), info.DeniedDevices...)
	// Story 54.1 (NFR87): legacy snapshots rebuild the list from AllowedDevices.
	k.restoreAllowedTools(proc, info.AllowedTools)
	proc.MaxSteps = info.MaxSteps
	proc.ContextBudget = info.ContextBudget
	proc.ContextWindow = info.ContextWindow
	// Story 71.3 AC5: only an explicit timeout is persisted; otherwise rehydrate
	// derives it from the current providers.yaml.
	if info.CompactTimeout > 0 {
		proc.CompactTimeout = info.CompactTimeout
		proc.compactTimeoutExplicit = true
	}
	proc.ComposeNode = info.ComposeNode
	proc.ComposeFile = info.ComposeFile
	proc.ComposeDeps = append([]string(nil), info.ComposeDeps...)
	proc.PipelineIndex = info.PipelineIndex
	proc.PipelineTotal = info.PipelineTotal

	// Feature flags follow the running daemon, not the snapshot.
	proc.FeatureFlags = k.featureFlags
	proc.CompactionDisabled = !proc.FeatureFlags.Compaction

	proc.mu.Lock()
	defer proc.mu.Unlock()
	proc.resumed = true
	proc.TokensUsed = info.TokensUsed
	proc.CumInputTokens = info.CumInputTokens
	proc.CumCachedInputTokens = info.CumCachedInputTokens
	proc.CumCacheCreationInputTokens = info.CumCacheCreationInputTokens
	proc.CumOutputTokens = info.CumOutputTokens
	// Story 71.1: the backpressure section needs this from step one.
	proc.LastInputTokens = info.LastInputTokens
	proc.LastHeartbeat = time.Now()
	// Story 48.1: the prompt-synthesis fallback reads mcpConfigs before
	// reattachMCPMounts prunes servers that fail to come up.
	if len(info.MCPMounts) > 0 {
		proc.MCPMounts = make([]string, 0, len(info.MCPMounts))
		proc.mcpConfigs = make([]vfs.MCPConfig, 0, len(info.MCPMounts))
		for _, m := range info.MCPMounts {
			proc.MCPMounts = append(proc.MCPMounts, m.Path)
			proc.mcpConfigs = append(proc.mcpConfigs, m.Config)
		}
	}

	lc := info.Launch
	if lc == nil { // snapshot from before launch settings were persisted
		proc.StepTimeout = defaultStepTimeout
		proc.Budget = ProcessBudget{MaxTokens: info.MaxTokens, MaxCost: info.MaxCost, UsedCost: info.UsedCost}
		return
	}
	proc.StepTimeout = time.Duration(lc.StepTimeoutMs) * time.Millisecond
	proc.Budget = ProcessBudget{MaxTokens: lc.MaxTokens, MaxCost: lc.MaxCost, UsedCost: lc.UsedCost}
	proc.LoopThreshold = lc.LoopThreshold
	proc.CoarseLoopThreshold = lc.CoarseLoopThreshold
	proc.CompactThreshold = lc.CompactThreshold
	proc.GracePeriod = time.Duration(lc.GracePeriodMs) * time.Millisecond
	proc.AgentTemplate = lc.AgentTemplate
	proc.Depth = lc.Depth
	if lc.PlanningDisabled {
		proc.PlanningEnabled = false
		proc.FeatureFlags.Planning = false
	}
	proc.ProjectDocInjection = !lc.ProjectDocDisabled
	proc.Language = lc.Language
	for _, ds := range lc.DeferredSkills {
		proc.DeferredSkills = append(proc.DeferredSkills, DeferredSkillMeta{
			Name: ds.Name, Description: ds.Description, SearchHint: ds.SearchHint,
		})
	}
	proc.cliFollowUp = lc.CLIFollowUp
	proc.cliSession, proc.cliNewInput = lc.CLISession, lc.CLINewInput
	if lc.FallbackProvider != "" {
		proc.FallbackModel = lc.FallbackModel
		proc.FallbackProvider = lc.FallbackProvider
		dev, err := k.resolveFallbackDevice(proc.ProjectConfig, lc.FallbackProvider)
		if err != nil {
			proc.FallbackResolveError = err.Error()
			log.Printf("[resume] uuid=%s: fallback provider %q unavailable: %v", proc.UUID, lc.FallbackProvider, err)
		} else {
			proc.FallbackDevice = dev
		}
	}
	// A finished run's verdict must not leak into a continuation of it.
	if info.State != types.StateDead && info.State != types.StateZombie {
		proc.failedChildren = lc.FailedChildren
		if lc.PendingChild != nil {
			pc := *lc.PendingChild
			proc.pendingChild = &pc
		}
	}
}

// fillProcInfoFromCheckpoint supplies what proc-info.json lacks from the
// checkpoint. proc-info.json is never older than checkpoint.json, so its values
// win; the checkpoint matters when the file is missing or predates a field.
func fillProcInfoFromCheckpoint(info *vfs.ProcInfo, cp *CheckpointProcState) {
	str := func(dst *string, v string) {
		if *dst == "" {
			*dst = v
		}
	}
	num := func(dst *int, v int) {
		if *dst == 0 {
			*dst = v
		}
	}
	list := func(dst *[]string, v []string) {
		if len(*dst) == 0 {
			*dst = append([]string(nil), v...)
		}
	}
	str(&info.Provider, cp.Provider)
	str(&info.Model, cp.Model)
	str(&info.ReasoningEffort, cp.ReasoningEffort)
	str(&info.Intent, cp.Intent)
	str(&info.ParentUUID, cp.ParentUUID)
	str(&info.ProjectDir, cp.ProjectDir)
	info.ThinkingBindingDrop = info.ThinkingBindingDrop || cp.ThinkingBindingDrop
	list(&info.Skills, cp.Skills)
	list(&info.AllowedDevices, cp.AllowedDevices)
	list(&info.DeniedDevices, cp.DeniedDevices)
	list(&info.AllowedTools, cp.AllowedTools)
	num(&info.MaxSteps, cp.MaxSteps)
	num(&info.TokensUsed, cp.UsedTokens)
	num(&info.CumInputTokens, cp.CumInputTokens)
	num(&info.CumCachedInputTokens, cp.CumCachedInputTokens)
	num(&info.CumCacheCreationInputTokens, cp.CumCacheCreationInputTokens)
	num(&info.CumOutputTokens, cp.CumOutputTokens)
	if info.Launch == nil {
		info.MaxTokens, info.MaxCost, info.UsedCost = cp.MaxTokens, cp.MaxCost, cp.UsedCost
	}
}

// persistSuspendState records exactly where a suspended process stopped: the
// interrupted turn is made well-formed, then the prompt and a checkpoint are
// written synchronously, regardless of the periodic throttle. Best-effort. The
// reasoning loop must not touch the context concurrently.
func (k *KernelImpl) persistSuspendState(proc *Process, tag string) {
	k.repairInterruptedToolCalls(proc)
	writeProcessMetaBestEffort(k.ResolveStepBaseDir(proc), proc, tag)

	dir := proc.GetStepsDir()
	if dir == "" || proc.PrimaryDevice == "" || proc.CtxID == 0 || k.ctxMgr == nil {
		return // script-runners have no conversation to save
	}
	ctx, err := k.ctxMgr.GetContext(proc.CtxID)
	if err != nil {
		return
	}
	if used, _, uerr := k.ctxMgr.SlotUsage(proc.CtxID); uerr != nil || used == 0 {
		return
	}
	snap, err := ctx.Serialize()
	if err != nil {
		log.Printf("[%s] pid=%d checkpoint serialize failed: %v", tag, proc.PID, err)
		return
	}
	step := int(proc.LastCompletedStep.Load())
	cp := buildCheckpointData(proc, step, json.RawMessage(snap), 0)
	cp.CoversStep = max(step, int(proc.lastRecordedStep.Load()))
	if err := proc.storeCheckpoint(dir, cp, proc.checkpointSeq.Add(1)); err != nil {
		log.Printf("[%s] pid=%d checkpoint write failed: %v", tag, proc.PID, err)
	}
}

// storeCheckpoint writes cp unless a snapshot taken later is already on disk.
func (p *Process) storeCheckpoint(dir string, cp *CheckpointData, seq int64) error {
	p.checkpointMu.Lock()
	defer p.checkpointMu.Unlock()
	if seq < p.checkpointWrittenSeq {
		return nil
	}
	if err := writeCheckpoint(dir, cp); err != nil {
		return err
	}
	p.checkpointWrittenSeq = seq
	return nil
}

// repairInterruptedToolCalls answers the tool calls a suspend left without a
// result; providers reject a history that contains such calls. The call waiting
// for pendingChild stays open: settlePendingChild answers it with the real result.
func (k *KernelImpl) repairInterruptedToolCalls(proc *Process) {
	if k.ctxMgr == nil || proc.CtxID == 0 {
		return
	}
	open, err := k.ctxMgr.UnansweredToolCalls(proc.CtxID)
	if err != nil {
		return
	}
	proc.mu.Lock()
	pending := proc.pendingChild
	proc.mu.Unlock()
	pendingOpen := false
	for _, tc := range open {
		if pending != nil && tc.ID == pending.ToolCallID {
			pendingOpen = true
			continue
		}
		if err := k.ctxMgr.AppendToolResult(proc.CtxID, tc.ID, interruptedToolResult); err != nil {
			log.Printf("[resume] pid=%d: cannot close interrupted tool call %s: %v", proc.PID, tc.Name, err)
		}
	}
	if pending != nil && !pendingOpen {
		proc.mu.Lock()
		proc.pendingChild = nil
		proc.mu.Unlock()
	}
}

// settlePendingChild finishes the wait a suspend interrupted: it waits for the
// same child (or picks up the result of one that finished meanwhile) and answers
// the open tool call. Returns false when the caller must leave the loop.
func (k *KernelImpl) settlePendingChild(proc *Process, step int) bool {
	proc.mu.Lock()
	pending := proc.pendingChild
	proc.mu.Unlock()
	if pending == nil {
		return true
	}
	if pending.IntentID != "" {
		return k.settlePendingIntent(proc, step, pending)
	}
	start := time.Now()
	result, exit, found := "", ExitStatus{}, false
	if child, ok := k.GetProcessByUUID(pending.ChildUUID); ok {
		final, childExit, cancelled := k.waitChild(proc, child)
		if cancelled {
			if !proc.IsSuspendRequested() {
				k.finishProcess(proc, ExitStatus{Code: 1, Reason: "cancelled while waiting on child", Err: proc.ctx.Err()})
			}
			return false // still pending; the next resume waits again
		}
		result, exit, found = childResultText(final, childExit), childExit, true
	} else {
		result, exit, found = k.finishedChildFromDisk(pending.ChildUUID)
	}
	if !found {
		result = lostChildResult
	}
	if exit.Code != ExitOK {
		proc.MarkFailedChild()
	}
	k.answerPendingChild(proc, step, pending, result)
	k.emitEvent(proc, "ReasonStep", map[string]any{
		"step": step, "action": "spawn", "child_uuid": pending.ChildUUID, "resumed_wait": true, "result_found": found,
	}, result, nil, time.Since(start))
	return true
}

// settlePendingIntent continues the intent a suspend interrupted and answers the
// open tool call with its outcome. Returns false when the caller must leave the loop.
func (k *KernelImpl) settlePendingIntent(proc *Process, step int, pending *vfs.PendingChild) bool {
	start := time.Now()
	result, err := k.executeVFSTool(proc, llmToolCall{
		ID: pending.ToolCallID, Name: pending.ToolName,
		Input: map[string]any{"intent_id": pending.IntentID, "resume_intent_id": pending.IntentID},
	}, toolMapping{Type: "vfs", VFSPath: pending.Path})
	if err != nil {
		if proc.ctx.Err() != nil {
			if !proc.IsSuspendRequested() {
				k.finishProcess(proc, ExitStatus{Code: 1, Reason: cancelledInIntent, Err: proc.ctx.Err()})
			}
			return false // still pending; the next resume continues again
		}
		// Whatever went wrong, the intent did not complete.
		proc.MarkFailedChild()
		result = fmt.Sprintf("Tool error (%s): %v", pending.ToolName, err)
	}
	k.answerPendingChild(proc, step, pending, result)
	k.emitEvent(proc, "ReasonStep", map[string]any{
		"step": step, "action": "native_tool_call", "tool": pending.ToolName, "intent_id": pending.IntentID, "resumed_wait": true,
	}, nil, err, time.Since(start))
	return true
}

// answerPendingChild closes the open call and releases held-back input.
func (k *KernelImpl) answerPendingChild(proc *Process, step int, pending *vfs.PendingChild, result string) {
	_ = k.appendToolResult(proc, step, pending.ToolCallID, pending.ToolName, result)
	proc.mu.Lock()
	proc.pendingChild = nil
	input := proc.pendingInput
	proc.pendingInput = ""
	proc.mu.Unlock()
	if input != "" {
		if err := k.ctxMgr.AppendMessage(proc.CtxID, rnixctx.RoleUser, input); err != nil {
			log.Printf("[resume] pid=%d: append new input failed: %v", proc.PID, err)
		}
	}
}

// childResultText is what a parent sees as the result of a spawn call.
func childResultText(child *Process, exit ExitStatus) string {
	child.mu.Lock()
	result := child.Result
	child.mu.Unlock()
	if result == "" {
		result = fmt.Sprintf("child PID %d exited: %s (code %d)", child.PID, exit.Reason, exit.Code)
	}
	return result
}

// finishedChildFromDisk looks up a child that already left the process table.
func (k *KernelImpl) finishedChildFromDisk(uuid string) (string, ExitStatus, bool) {
	baseDir := FindBaseDirByUUID(k.dataDir, uuid)
	if baseDir == "" {
		return "", ExitStatus{}, false
	}
	info, err := readProcInfo(filepath.Join(baseDir, "steps", uuid))
	if err != nil || (info.State != types.StateDead && info.State != types.StateZombie) || !info.ExitCodeSet {
		return "", ExitStatus{}, false
	}
	exit := ExitStatus{Code: info.ExitCode, Reason: info.ExitReason}
	if info.Result != "" {
		return info.Result, exit, true
	}
	return fmt.Sprintf("child %s exited: %s (code %d)", uuid, exit.Reason, exit.Code), exit, true
}

// readProcInfo loads <stepsDir>/proc-info.json. The error satisfies
// os.IsNotExist when the file is absent.
func readProcInfo(stepsDir string) (vfs.ProcInfo, error) {
	data, err := os.ReadFile(filepath.Join(stepsDir, procInfoFilename))
	if err != nil {
		return vfs.ProcInfo{}, err
	}
	var d procInfoDisk
	if err := json.Unmarshal(data, &d); err != nil {
		return vfs.ProcInfo{}, fmt.Errorf("parse proc-info.json: %w", err)
	}
	return procInfoFromDisk(d), nil
}

// compactForContextFull compacts a process that stopped, or is about to stop,
// because its context is full. With lastResort a failed compaction falls back to
// mechanical reclamation. Returns whether the process can continue.
func (k *KernelImpl) compactForContextFull(proc *Process, step int, trigger string, lastResort bool) bool {
	if proc.usesCLIDriver() {
		return lastResort // the history is never sent; there is nothing to shrink
	}
	start := time.Now()
	proc.compactMu.Lock()
	result, err := k.ctxMgr.Compact(proc.CtxID, rnixctx.CompactOpts{
		LLMCall:       k.BuildCompactLLMCall(proc),
		Trigger:       trigger,
		ReadFileState: k.SnapshotReadFileState(proc),
		ActiveSkills:  k.BuildActiveSkills(proc),
		ActivePlan:    k.extractActivePlan(proc.CtxID),
	})
	proc.compactMu.Unlock()
	if err == nil {
		k.emitEvent(proc, "Compact", map[string]any{
			"step":           step,
			"trigger":        trigger,
			"pre_tokens":     result.PreTokens,
			"post_tokens":    result.PostTokens,
			"restored_items": result.ItemsRestored,
			"duration_ms":    float64(result.Duration.Microseconds()) / 1000.0,
		}, nil, nil, result.Duration)
		k.ClearReadFileState(proc)
		return true
	}

	args := map[string]any{
		"step":         step,
		"trigger":      trigger,
		"error":        err.Error(),
		"failure_kind": classifyCompactFailure(err), // Story 71.4 AC2
	}
	ok := false
	if lastResort {
		// Story 69.3 F1: only a context that cannot be reclaimed at all ends
		// the process.
		var fallback mechanicalFallbackResult
		fallback, ok = k.reclaimForResume(proc)
		postSlotUsed, _, _ := k.ctxMgr.SlotUsage(proc.CtxID)
		args["post_slots"] = postSlotUsed
		addFallbackArgs(args, fallback)
	}
	k.emitEvent(proc, "Compact", args, nil, err, time.Since(start))
	log.Printf("[kernel] pid=%d %s compact failed: %v (can continue: %v)", proc.PID, trigger, err, ok)
	return ok
}

// resumeFromContextFull makes room before a process suspended with a full
// context runs again. Returns false after finishing a process it could not help.
func (k *KernelImpl) resumeFromContextFull(proc *Process, step int) bool {
	if k.compactForContextFull(proc, step, "context_full_resume", true) {
		return true
	}
	if proc.IsSuspendRequested() {
		notifySuspendDone(proc)
		return false
	}
	k.finishProcess(proc, ExitStatus{Code: ExitContextFull, Reason: "context_full: resume compact failed"})
	return false
}

func (p *Process) driverType() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.DriverType
}

func (p *Process) getFallbackDriverType() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.fallbackDriverType
}

func (p *Process) usesCLIDriver() bool { return llm.IsCLIDriver(p.driverType()) }

// intentFor returns the request intent for a provider of the given driver type.
// CLI providers never see the message history, so a continued task has to say so
// and carry the inputs given at resume time.
func (p *Process) intentFor(driverType string, continued bool) string {
	if !llm.IsCLIDriver(driverType) {
		return p.Intent
	}
	p.mu.Lock()
	followUp, resumed := p.cliFollowUp, p.resumed
	p.mu.Unlock()
	if !resumed && !continued && followUp == "" {
		return p.Intent
	}
	return p.Intent + "\n\n" + cliResumeNote + followUp
}

// addCLIFollowUp records a resume-time input, with the answer it responds to.
func (p *Process) addCLIFollowUp(previousResult, input string) {
	var b strings.Builder
	if previousResult != "" {
		b.WriteString("\n\n[Previous result]\n")
		b.WriteString(previousResult)
	}
	b.WriteString("\n\n[New input]\n")
	b.WriteString(input)
	p.mu.Lock()
	p.cliFollowUp += b.String()
	if p.cliNewInput != "" {
		p.cliNewInput += "\n\n"
	}
	p.cliNewInput += input
	p.mu.Unlock()
}

// warnCLIRestart reports that a resumed task on a CLI provider starts over
// because there is no session to continue. Returns "" when it does not.
func (k *KernelImpl) warnCLIRestart(proc *Process) string {
	proc.mu.Lock()
	hasSession := proc.cliSession != nil
	proc.mu.Unlock()
	if hasSession || !proc.usesCLIDriver() {
		return ""
	}
	return k.emitCLIRestart(proc, "has no earlier session to continue")
}

func (k *KernelImpl) emitCLIRestart(proc *Process, why string) string {
	msg := fmt.Sprintf("the CLI of provider %q %s: "+
		"the task starts over from its original intent, and steps already done may be repeated", proc.Provider, why)
	k.emitEvent(proc, "ResumeWarning", map[string]any{"provider": proc.Provider, "message": msg}, nil, nil, 0)
	log.Printf("[resume] pid=%d uuid=%s: %s", proc.PID, proc.UUID, msg)
	return msg
}
