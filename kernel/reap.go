package kernel

import (
	gocontext "context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rnixai/rnix/debug"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/kernel/memory"
)

// DeadProcessTTL is how long a Dead process stays in the procTable before removal.
const DeadProcessTTL = 60 * time.Second

// reapProcess performs the complete resource release sequence for a zombie process.
// It is idempotent — proc.reapOnce ensures only one caller executes the cleanup,
// even if both Wait and the reaper goroutine try concurrently.
func (k *KernelImpl) reapProcess(proc *Process) {
	proc.reapOnce.Do(func() {
		proc.mu.Lock()
		traceID := proc.TraceID
		exit := proc.Exit
		proc.mu.Unlock()

		if traceID != "" && k.spanRecorder != nil {
			status := debug.SpanOK
			if exit != nil && exit.Err != nil {
				status = debug.SpanERROR
			}
			var se *SyscallError
			var de *types.DriverError
			if exit != nil && exit.Err != nil &&
				((errors.As(exit.Err, &se) && se.Code == types.ErrTimeout) ||
					(errors.As(exit.Err, &de) && de.Code == types.ErrTimeout) ||
					strings.Contains(strings.ToLower(exit.Reason), "timeout")) {
				status = debug.SpanTIMEOUT
			}
			k.spanRecorder.EndSpan(proc.PID, status)
		}

		// Auto-stop recording if active (Story 14.1)
		if k.recordMgr != nil && k.recordMgr.IsRecording(proc.PID) {
			_ = k.recordMgr.StopRecording(proc.PID)
		}

		// Handle orphan children before removing parent from table
		k.handleOrphanChildren(proc)

		// Resource release sequence (strict order per architecture doc):
		// 1. cancel() — ensure context cancelled (idempotent)
		proc.Cancel()

		// 2. wg.Wait() — wait for goroutine to complete (internal defer executes CloseAll)
		proc.wg.Wait()

		// 2.5 Write process-meta.json and close StepWriter + EventWriter (Story 27.1 AC-8)
		proc.mu.Lock()
		sw := proc.stepWriter
		proc.stepWriter = nil
		ew := proc.eventWriter
		proc.eventWriter = nil
		rw := proc.rawWriter
		proc.rawWriter = nil
		proc.mu.Unlock()
		if ew != nil {
			if err := ew.Close(); err != nil {
				log.Printf("[event_writer] close error pid=%d: %v", proc.PID, err)
			}
		}
		if rw != nil {
			if err := rw.Close(); err != nil {
				log.Printf("[raw_writer] close error pid=%d: %v", proc.PID, err)
			}
		}
		// Persist process-meta.json. Epic 44 follow-up: this used to live
		// inline here and only fired on reap, leaving Suspended placeholders
		// without a meta file — daemon restart could not rehydrate them.
		// Both reap and suspendProcess now share writeProcessMeta so the
		// invariant "every UUID with proc-info.json on disk has a sibling
		// process-meta.json" holds.
		writeProcessMetaBestEffort(k.ResolveStepBaseDir(proc), proc, "reap")
		if sw != nil {
			if err := sw.Close(); err != nil {
				log.Printf("[step_writer] close error pid=%d: %v", proc.PID, err)
			}
		}

		// 2.6 Drain checkpoint error channel (Story 30.2)
		// Don't close the channel — a goroutine may still be writing.
		// It uses default-send so it won't block.
		if proc.checkpointErrCh != nil {
			select {
			case <-proc.checkpointErrCh: //nolint:errcheck // draining a stale checkpoint error on teardown
			default:
			}
		}

		// 2.7 Clean up scratchpad directory if it exists and is empty
		proc.mu.Lock()
		scratchDir := proc.scratchDir
		proc.mu.Unlock()
		if scratchDir != "" {
			_ = os.Remove(scratchDir) // only removes if empty; non-empty preserved for user
		}

		// 3. close(DebugChan) — nil out under lock first to prevent races with emitEvent
		proc.mu.Lock()
		ch := proc.DebugChan
		proc.DebugChan = nil
		lch := proc.LogChan
		proc.LogChan = nil
		proc.mu.Unlock()
		if ch != nil {
			close(ch)
		}
		if lch != nil {
			close(lch)
		}

		// 4. msgQueue.close() — close message queue, unblock pending Recv (Story 6.1)
		if queue, ok := k.msgQueues.LoadAndDelete(proc.PID); ok {
			queue.close()
		}

		// 5. IPC persist cleanup — on normal exit, remove persisted messages
		if proc.IPCPersist && exit != nil && exit.Code == 0 {
			baseDir := k.resolveBaseDir(proc)
			if baseDir != "" {
				_ = removePersistedMessages(baseDir, proc.UUID)
			}
		}

		// 6. ClearSignalState — clean up signal handlers/blocked/pending/resume (Story 6.4)
		proc.ClearSignalState()

		// 7. ClearThreads — cancel all threads and wait for completion (Story 6.5)
		proc.ClearThreads()

		// 8. ClearCoroutines — clean up all coroutines (Story 6.5)
		proc.ClearCoroutines()

		// Resolve base directory for persistence (used by steps 8.5 and 12)
		baseDir := k.ResolveStepBaseDir(proc)

		// 8.5 Snapshot context profile before freeing (for dead process heatmap)
		if k.ctxMgr != nil && proc.CtxID > 0 {
			k.saveCtxProfile(proc, baseDir)
		}

		// 9. CtxFree(CtxID) — release context space
		if k.ctxMgr != nil && proc.CtxID > 0 {
			_ = k.ctxMgr.CtxFree(proc.CtxID)
		}

		// 10. Reap() — Zombie → Dead state transition
		_ = proc.Reap()

		// 11. Set DeadAt timestamp (TTL cleanup will remove from procTable later)
		proc.mu.Lock()
		proc.DeadAt = time.Now()
		proc.mu.Unlock()

		// 12. Persist proc-info.json for history recovery after daemon restart
		if info, err := k.GetProcInfo(proc.PID); err == nil {
			if err := SaveProcInfo(baseDir, *info); err != nil {
				log.Printf("[reaper] proc-info.json write error pid=%d: %v", proc.PID, err)
			}
		}

		// 12.5 Make the finished run searchable. steps.jsonl can be hundreds of
		// megabytes, so it is read in the background; Shutdown waits for it.
		if k.recallIndex != nil {
			if stepsDir := k.resolveStepsDir(proc); stepsDir != "" {
				k.reaperWg.Go(func() {
					if err := k.recallIndex.IndexProcess(proc.UUID, stepsDir); err != nil {
						log.Printf("[reaper] recall index update failed uuid=%s: %v", proc.UUID, err)
					}
				})
			}
		}
	})

	// 13. Writeback async knowledge extraction (Story 35.3, Architecture Decision 36)
	// Runs AFTER reapOnce.Do completes — stepsDir and proc-info.json are finalized.
	// Uses writebackOnce to ensure only one invocation per process even if reapProcess
	// is called multiple times (from both Wait and reaper goroutine).
	if k.writebackWorker != nil {
		proc.writebackOnce.Do(func() {
			proc.mu.Lock()
			exit := proc.Exit
			proc.mu.Unlock()
			if exit == nil {
				return
			}
			stepsDir := k.resolveStepsDir(proc)
			if stepsDir == "" {
				return
			}
			if memory.ShouldExtract(k.writebackWorker.Config(), exit.Code, exit.Reason, stepsDir) {
				projectDir := ""
				if proc.ProjectConfig != nil {
					projectDir = proc.ProjectConfig.ProjectDir
				}
				k.writebackWorker.Submit(memory.NewWritebackJob(proc.UUID, stepsDir, projectDir, exit.Code, exit.Reason))
			}
		})
	}
}

// handleOrphanChildren processes a dying parent's children:
// - Running children are reparented to PID 0 (init/kernel)
// - Zombie children are pushed to reapCh for auto-reap
func (k *KernelImpl) handleOrphanChildren(parent *Process) {
	children := parent.GetChildren()
	for _, childPID := range children {
		child, ok := k.GetProcess(childPID)
		if !ok {
			continue // child already removed
		}

		state := child.GetState()
		switch state {
		case types.StateRunning, types.StateCreated, types.StateSuspended:
			// Reparent to init (PID 0)
			child.mu.Lock()
			child.PPID = 0
			child.mu.Unlock()

			// Emit reparent SyscallEvent
			k.emitEvent(child, "Reparent", map[string]any{
				"child_pid": childPID,
				"old_ppid":  parent.PID,
				"new_ppid":  types.PID(0),
			}, nil, nil, 0)

		case types.StateZombie:
			// Orphan zombie → push to reapCh for auto-reap
			select {
			case k.reapCh <- childPID:
			default:
				// Fallback when reapCh is full or the reaper has already exited.
				// Track via reaperWg so Shutdown waits for this goroutine before
				// returning — otherwise reapProcess may still be writing
				// process-meta.json after t.TempDir() cleanup runs.
				k.reaperWg.Go(func() {
					k.reapProcess(child)
				})
			}
		}
		// StateDead: already cleaned up, ignore
	}
}

// Wait blocks until the target process has finished, then performs the complete
// resource release sequence and returns the ExitStatus. It waits across a pause
// by the user; if the process suspends itself instead (budget, quota, ...), Wait
// returns with ExitSuspended and leaves it Suspended. See AwaitExit.
// Returns *SyscallError with ErrNotFound if the PID does not exist.
func (k *KernelImpl) Wait(pid types.PID) (ExitStatus, error) {
	proc, ok := k.GetProcess(pid)
	if !ok {
		return ExitStatus{}, NewSyscallError("Wait", pid, "", fmt.Errorf("process not found"), types.ErrNotFound)
	}
	_, exit, err := k.waitProcess(gocontext.Background(), proc)
	return exit, err
}

// vanishedGrace is how long WaitUUID looks for a process that is neither in the
// process table nor finished: a resume removes the old instance before it adds
// the new one.
const vanishedGrace = 2 * time.Second

// WaitUUID is Wait for a process that may have been resumed under a new PID or
// have left the process table. The returned process is nil if only its record on
// disk was found. found is false if there is neither, if the record has no exit
// status, or if ctx ended first.
func (k *KernelImpl) WaitUUID(ctx gocontext.Context, uuid string) (proc *Process, exit ExitStatus, found bool) {
	for deadline := time.Now().Add(vanishedGrace); ; {
		if proc, ok := k.GetProcessByUUID(uuid); ok {
			proc, exit, err := k.waitProcess(ctx, proc)
			return proc, exit, err == nil
		}
		if result, exit, ok := k.finishedChildFromDisk(uuid); ok {
			exit.Result = result
			return nil, exit, true
		}
		if time.Now().After(deadline) {
			return nil, ExitStatus{}, false
		}
		select {
		case <-ctx.Done():
			return nil, ExitStatus{}, false
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// waitProcess waits for proc or the instance that replaces it, and reaps it.
func (k *KernelImpl) waitProcess(ctx gocontext.Context, proc *Process) (*Process, ExitStatus, error) {
	start := time.Now()
	pid := proc.PID

	// Emit entry event
	k.emitEvent(proc, "Wait", map[string]any{
		"pid": pid,
	}, nil, nil, 0)

	proc, exit, err := AwaitExit(ctx, proc, true)
	if err != nil {
		return proc, exit, err
	}

	// Emit exit event BEFORE reapProcess closes DebugChan
	k.emitEvent(proc, "Wait", map[string]any{
		"pid":    pid,
		"action": "completed",
	}, exit, nil, time.Since(start))

	// Shared reap logic (idempotent via reapOnce). A process that suspended
	// itself keeps its state, so that it can be resumed or killed.
	if proc.hasEnded() {
		k.reapProcess(proc)
	}

	return proc, exit, nil
}

// WaitChildInReason is the cancellable + heartbeat-aware variant of Wait used
// by the parent's reasonStep when handling ActionSpawn. Unlike Wait it:
//
//   - selects on parent.ctx.Done() so a SuspendSubtree / Kill on the parent can
//     unwind the reasonStep goroutine instead of deadlocking proc.wg.Wait()
//     (which suspendOneForSubtree depends on for state transitions)
//   - periodically calls parent.TouchHeartbeat() so the heartbeat monitor does
//     not flag the parent as STALLED while it is legitimately waiting on a
//     long-running child (the heartbeat monitor's `primaryDevice == ""` skip
//     only covers script-runners, not reasoning parents)
//
// Returns (childExit, cancelled). When cancelled is true the caller MUST
// return from reasonStep without appending tool results — the loop's
// top-of-iteration ctx check then drives the clean suspend/exit path.
//
// On normal child completion this performs the same emit + reapProcess as
// Wait; on cancellation the child is left in its current state for the
// SuspendSubtree walker (or the reaper) to clean up.
func (k *KernelImpl) WaitChildInReason(parent *Process, childPID types.PID) (ExitStatus, bool) {
	child, ok := k.GetProcess(childPID)
	if !ok {
		return ExitStatus{}, false
	}
	_, exit, cancelled := k.waitChild(parent, child)
	return exit, cancelled
}

// waitChild implements WaitChildInReason and also returns the instance that
// finished: `rnix resume <child>` replaces a suspended child by a new instance
// with the same UUID, and the wait moves over to it.
func (k *KernelImpl) waitChild(parent, child *Process) (*Process, ExitStatus, bool) {
	start := time.Now()
	childPID := child.PID

	k.emitEvent(child, "Wait", map[string]any{
		"pid": childPID,
	}, nil, nil, 0)

	// Heartbeat refresh cadence: third of StepTimeout, capped at 30s. The
	// cap matters when StepTimeout is large (10m+) — refresh every 30s is
	// still cheap (single mutex + time.Now) and keeps the LastHeartbeat-vs-
	// StepTimeout gap well below the threshold even under skewed clocks.
	hbInterval := parent.StepTimeout / 3
	if hbInterval <= 0 || hbInterval > 30*time.Second {
		hbInterval = 30 * time.Second
	}
	ticker := time.NewTicker(hbInterval)
	defer ticker.Stop()

	parentCtxDone := parent.CancelledCh()

	for {
		select {
		case exit := <-child.Done:
			// Story 44.5 v2 AC7 对称收尾(spec: spec-fix-pause-child-reaped-as-dead.md):
			// proc.Done 是双载 channel —— 既承载终态退出,也承载 notifySuspendDone
			// (kernel/suspend.go:106-121)写入的 mid-state suspend 信号(Code=
			// ExitSuspended=2)。接收侧必须用 GetState() 判别,否则会把 Suspended
			// child 当成 completed 立即 reap,让父进程拿 Code=2 错误推进
			// (EchoMatrix 现场症状)。本治理与 ipc/server_pipeline.go:160-186
			// SpawnAndWait 完全对称。
			switch child.GetState() {
			case types.StateZombie, types.StateDead:
				k.emitEvent(child, "Wait", map[string]any{
					"pid":    childPID,
					"action": "completed",
				}, exit, nil, time.Since(start))
				k.reapProcess(child)
				return child, exit, false
			default:
				// StateRunning(notifySuspendDone 写 Done 早于 suspendProcess
				// transition Suspended 的过渡窗口)或 StateSuspended:丢弃
				// mid-state Done,继续 select 等真正的 finishProcess 写下一个
				// Done(ResumeSubtree 重启 reasonStep 后)。default 必须覆盖
				// Running 过渡窗口,只 case StateSuspended 会漏判。
				//
				// Step-04 review patch (Blind Hunter #2):emit 一条 discard 事件
				// 让 dashboard timeline 能观察到 mid-state Done 被丢弃,避免
				// silent loop spin 时无迹可循。
				k.emitEvent(child, "Wait", map[string]any{
					"pid":         childPID,
					"action":      "discard_midstate",
					"exit_code":   exit.Code,
					"exit_reason": exit.Reason,
				}, nil, nil, 0)
				continue
			}

		case <-child.TerminatedCh():
			// Broadcast twin of Done, which has a single slot that another
			// consumer (the IPC resume handler) may have emptied.
			exit := child.ExitSnapshot()
			k.emitEvent(child, "Wait", map[string]any{
				"pid":    childPID,
				"action": "completed",
			}, exit, nil, time.Since(start))
			k.reapProcess(child)
			return child, exit, false

		case <-child.ReplacedCh():
			child = child.Replacement()
			childPID = child.PID

		case <-parentCtxDone:
			k.emitEvent(child, "Wait", map[string]any{
				"pid":    childPID,
				"action": "parent_cancelled",
			}, nil, nil, time.Since(start))
			return child, ExitStatus{}, true

		case <-ticker.C:
			parent.TouchHeartbeat()
		}
	}
}

// Reap triggers cleanup of a zombie process by PID.
// Safe to call even if the process has already been reaped (idempotent via reapOnce).
// This is used by the IPC server to reap top-level processes (PPID=0) after
// spawn streaming completes, since no CLI Wait() call exists in daemon mode.
func (k *KernelImpl) Reap(pid types.PID) {
	proc, ok := k.GetProcess(pid)
	if !ok {
		return
	}
	if proc.GetState() == types.StateZombie {
		k.reapProcess(proc)
	}
}

// startReaper launches the background goroutine that auto-reaps orphan zombies
// and periodically cleans up expired Dead processes.
func (k *KernelImpl) startReaper() {
	// Start writeback worker if available (Story 35.3)
	if k.writebackWorker != nil {
		k.writebackWorker.Start()
	}

	k.deadTicker = time.NewTicker(10 * time.Second)
	k.reaperWg.Go(func() {
		for {
			select {
			case pid := <-k.reapCh:
				proc, ok := k.GetProcess(pid)
				if !ok {
					continue // already reaped by Wait
				}
				if proc.GetState() == types.StateZombie {
					k.reapProcess(proc)
				}
			case <-k.deadTicker.C:
				k.reapUnclaimed(UnclaimedZombieTTL)
				k.cleanupExpiredDead(DeadProcessTTL)
			case <-k.stopCh:
				k.deadTicker.Stop()
				// Drain remaining PIDs before exiting
				for {
					select {
					case pid := <-k.reapCh:
						if proc, ok := k.GetProcess(pid); ok && proc.GetState() == types.StateZombie {
							k.reapProcess(proc)
						}
					default:
						return
					}
				}
			}
		}
	})
}

// cleanupExpiredDead removes Dead processes whose DeadAt exceeds the TTL.
func (k *KernelImpl) cleanupExpiredDead(ttl time.Duration) {
	var toRemove []types.PID
	k.procTable.Range(func(pid types.PID, proc *Process) bool {
		proc.mu.Lock()
		state := proc.State
		deadAt := proc.DeadAt
		proc.mu.Unlock()
		if state == types.StateDead && !deadAt.IsZero() && time.Since(deadAt) > ttl {
			toRemove = append(toRemove, pid)
		}
		return true
	})
	for _, pid := range toRemove {
		if info, err := k.GetProcInfo(pid); err == nil {
			// Story 64.2: Upsert (not Add) so a same-UUID entry loaded at startup
			// (LoadHistory) is replaced in place rather than duplicated. info.State
			// is Dead here (DeadAt已 stamp), so the terminal reap snapshot with real
			// exit fields supersedes any stale loaded snapshot — 同 UUID 单快照。
			k.procHistory.Upsert(*info)
			// Best-effort persist (safety net if reapProcess didn't write it)
			if proc, ok := k.GetProcess(pid); ok {
				baseDir := k.ResolveStepBaseDir(proc)
				if err := SaveProcInfo(baseDir, *info); err != nil {
					log.Printf("[reaper] proc-info.json write error pid=%d: %v", pid, err)
				}
			}
		}
		k.RemoveProcess(pid)
	}
}

// resolveStepsDir returns the .rnix/data/steps/<uuid>/ directory for a process.
func (k *KernelImpl) resolveStepsDir(proc *Process) string {
	baseDir := k.ResolveStepBaseDir(proc)
	if baseDir == "" || proc.UUID == "" {
		return ""
	}
	return filepath.Join(baseDir, "steps", proc.UUID)
}

// saveCtxProfile snapshots the context profile to disk before CtxFree.
// Best-effort: errors are logged but do not halt reaping.
func (k *KernelImpl) saveCtxProfile(proc *Process, baseDir string) {
	if baseDir == "" || proc.UUID == "" {
		return
	}
	rawCtx, err := k.ctxMgr.CtxRead(proc.CtxID, 0, 0)
	if err != nil {
		return
	}
	var ctxData debug.ContextData
	if err := json.Unmarshal(rawCtx, &ctxData); err != nil {
		return
	}
	proc.mu.Lock()
	tokensUsed := proc.TokensUsed
	contextBudget := proc.ContextBudget
	proc.mu.Unlock()

	result := debug.AnalyzeContext(&ctxData, proc.PID, proc.CtxID, tokensUsed, contextBudget)
	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return
	}
	dir := filepath.Join(baseDir, "steps", proc.UUID)
	_ = os.MkdirAll(dir, 0o700)
	if err := os.WriteFile(filepath.Join(dir, "ctx-profile.json"), data, 0o600); err != nil {
		log.Printf("[reaper] ctx-profile.json write error pid=%d: %v", proc.PID, err)
	}
}

// Shutdown stops the reaper goroutine, unmounts all MCP servers,
// closes all active recordings, and waits for exit.
// Safe to call multiple times — only the first call closes stopCh.
func (k *KernelImpl) Shutdown() {
	k.shutdownOnce.Do(func() {
		// Stop writeback worker first — drain pending jobs (Story 35.3)
		if k.writebackWorker != nil {
			k.writebackWorker.Stop()
		}
		// Stop heartbeat monitor before reaper (Story 30.6)
		if k.heartbeatMonitor != nil {
			k.heartbeatMonitor.Stop()
		}
		// Close all active recordings before stopping reaper
		if k.recordMgr != nil {
			k.recordMgr.CloseAll()
		}
		// Unmount all MCP servers before stopping reaper
		if k.mountMgr != nil {
			_ = k.mountMgr.UnmountAll()
		}
		if k.deadTicker != nil {
			k.deadTicker.Stop()
		}
		close(k.stopCh)
	})
	k.reaperWg.Wait()

	// Drain all process goroutines (reasoning loops + async checkpoint writers).
	// This prevents file-I/O races when tests use t.TempDir() as the step data
	// directory: without this, a checkpoint goroutine spawned by asyncWriteCheckpoint
	// may still be writing files when Go's TempDir cleanup tries to remove the dir.
	// proc.Cancel() is idempotent — safe to call even if already cancelled.
	//
	// For Running procs: mark suspendRequested BEFORE Cancel so reasonStep's
	// defer routes to notifySuspendDone instead of the "unexpected exit"
	// branch. After the goroutine exits, transition Running → Suspended and
	// stamp the same fields suspendProcess would so SaveProcInfo below writes
	// a resumable snapshot that LoadSuspended can rehydrate on next daemon
	// startup. We deliberately skip suspendProcess here because it emits a
	// "Suspend" syscall event — during teardown of a test fixture with
	// stepMode==StepSyscall set, that emit deadlocks on GdbPause waiting for
	// a resume that will never come (kernel/breakpoint.go:240).
	//
	// Without this rewrite, daemon-shutdown that interrupts a parent waiting
	// on a child (ActionSpawn's WaitChildInReason) left the parent
	// zombie+exit_code=1 — the dashboard's red ✗ marker — even though the
	// user only paused the child. EchoMatrix 2026-05-26 reproduction.
	//
	// All processes are told to stop first and then waited for together, so that
	// one slow process delays the shutdown once and not once per process.
	k.stopSupervisors()
	procs := k.ListProcesses()
	wasRunning := make([]bool, len(procs))
	for i, proc := range procs {
		if wasRunning[i] = proc.GetState() == types.StateRunning; wasRunning[i] {
			proc.suspendRequested.Store(true)
		}
		proc.Cancel()
	}
	var stopping sync.WaitGroup
	for i, proc := range procs {
		stopping.Go(func() { k.finishShutdown(proc, wasRunning[i]) })
	}
	stopping.Wait()

	// Persist all remaining processes that weren't reaped before shutdown.
	// This catches Running/Created processes that were cancelled above but whose
	// reapProcess never ran because the reaper was already stopped.
	k.procTable.Range(func(pid types.PID, proc *Process) bool {
		baseDir := k.ResolveStepBaseDir(proc)
		if baseDir == "" {
			return true
		}
		info, err := k.GetProcInfo(pid)
		if err != nil {
			return true
		}
		// Best-effort persist: SaveProcInfo skips if file already exists and is fresh.
		if err := SaveProcInfo(baseDir, *info); err != nil {
			log.Printf("[shutdown] proc-info.json write error pid=%d: %v", pid, err)
		}
		return true
	})
}

// shutdownWait is how long Shutdown waits for processes to stop. CLI drivers
// give their program 20 seconds to exit before they kill it.
const shutdownWait = 25 * time.Second

// finishShutdown waits until the canceled proc has stopped and, if it was
// running, leaves it suspended for the next daemon to resume.
func (k *KernelImpl) finishShutdown(proc *Process, wasRunning bool) {
	wgDone := make(chan struct{})
	go func() { proc.wg.Wait(); close(wgDone) }()
	select {
	case <-wgDone:
	case <-time.After(shutdownWait):
		log.Printf("[shutdown] pid=%d did not stop within %s — skipping suspend", proc.PID, shutdownWait)
		return
	}
	if !wasRunning || proc.GetState() != types.StateRunning {
		return
	}
	if err := proc.Suspend(); err != nil {
		log.Printf("[shutdown] suspend pid=%d failed: %v", proc.PID, err)
		return
	}
	proc.mu.Lock()
	proc.SuspendReason = "daemon_shutdown"
	proc.Exit = &ExitStatus{Code: ExitSuspended, Reason: "suspended: daemon_shutdown"}
	proc.pausedAt = time.Now()
	proc.mu.Unlock()
	// Without this a restart loses the prompt and every step since the last
	// periodic checkpoint.
	k.persistSuspendState(proc, "shutdown")
}

// stopSupervisors ends all supervisor trees. They are not suspended like other
// processes: the next daemon starts them anew, and would otherwise resume the old
// children next to the new ones. This must not run inside procTable.Range, since
// a supervisor changes the table while it stops its children.
func (k *KernelImpl) stopSupervisors() {
	var wg sync.WaitGroup
	for _, proc := range k.ListProcesses() {
		if proc.supervisor == nil || proc.hasEnded() {
			continue
		}
		wg.Go(func() {
			if proc.GetState() == types.StateSuspended {
				if err := k.killSuspendedProcess(proc, types.SIGTERM, "Kill", time.Now(), KillAttribution{Origin: types.KillOriginSupervisor, Requester: "shutdown"}); err != nil {
					log.Printf("[shutdown] stop supervisor pid=%d: %v", proc.PID, err)
				}
				return
			}
			proc.Cancel()
			select {
			case <-proc.TerminatedCh():
			case <-time.After(shutdownWait):
				log.Printf("[shutdown] supervisor pid=%d did not stop within %s", proc.PID, shutdownWait)
			}
		})
	}
	wg.Wait()
}
