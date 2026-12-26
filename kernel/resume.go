package kernel

import (
	gocontext "context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	rnixctx "github.com/rnixai/rnix/context"
	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/internal/jsonl"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

// ResumeResult holds the output of a successful Resume call.
type ResumeResult struct {
	PID             types.PID
	UUID            string
	ResumedFromStep int
	Warning         string // non-empty when the resume cannot continue the earlier session
}

// ResumeOpts holds options for the extended Resume call.
type ResumeOpts struct {
	Fork bool // true = new UUID + origin_uuid tracking; false = inherit original UUID

	// FromStep — Story 42.3 stub: truncates history replay to the first FromStep
	// records, then continues reasoning from step FromStep+1. 0 = no truncation.
	// Negative values are rejected at the resume entry. With a checkpoint on disk
	// only a fork can rewind (it replays steps.jsonl into a new UUID).
	FromStep int

	// ProjectConfig — Epic 42 fix: per-resume project snapshot mirroring SpawnOpts.
	// When non-nil, resume paths use ProjectConfig.LLMFileOpener instead of falling
	// back to the global VFS driver, so resumed processes inherit project-level
	// .env / providers.yaml / agent dirs. Required for full-state resume semantics
	// per cc-src loadConversationForResume. nil = global mode (back-compat).
	ProjectConfig *config.ProjectConfig

	// NewInput — apex 10-11 B-route continuation: appended as the next user turn
	// after the historical context is restored and before reasonStep starts, so a
	// resume continues the conversation with the user's newest input. Covers both
	// the checkpoint and the history path. On the history path a non-empty
	// NewInput also restores the previous round's final assistant output from
	// proc-info.json (anti-replay — parseStepsJSONL only carries the last step's
	// INPUT messages, so without the restored output the resumed LLM believes its
	// last turn never happened and replays it). Empty = pure resume, zero
	// behavior change.
	NewInput string

	// LaunchReady — apex 10-11 started-semantics fix: when non-nil, the resumed
	// process's reasoning goroutine blocks on this channel before it starts, so
	// the caller (the resume_watch IPC handler) can write its initial OK response
	// FIRST — the client's "started" signal then reflects a launched process
	// instead of racing the LLM round, and a pre-OK read failure can't leave a
	// running fork behind (double-run). The handler closes it right after writing
	// OK (and via a defer safety-net so the goroutine can never leak). nil (CLI /
	// dashboard / auto-resume / one-shot handleResume) = launch immediately, zero
	// behavior change.
	LaunchReady <-chan struct{}
}

// snapshotEndsWithAssistant reports whether the checkpoint context snapshot's
// last message is an assistant turn carrying finalOutput — i.e. the snapshot
// already contains the previous round's final output and the anti-replay
// restoration must not duplicate it.
func snapshotEndsWithAssistant(contextSnapshot json.RawMessage, finalOutput string) bool {
	var snap struct {
		Messages []rnixctx.Message `json:"messages"`
	}
	if json.Unmarshal(contextSnapshot, &snap) != nil || len(snap.Messages) == 0 {
		return false
	}
	last := snap.Messages[len(snap.Messages)-1]
	return last.Role == rnixctx.RoleAssistant &&
		strings.TrimSpace(last.Content) == strings.TrimSpace(finalOutput)
}

// injectResumeNewInput appends the caller's NewInput as the next user turn on a
// freshly-restored resume context, optionally preceded by the previous round's
// final assistant output (finalOutput; empty = skip — the restored context
// already ends with it). Called before the process is registered / reasonStep
// starts; on failure the caller frees the ctx and aborts the resume.
func (k *KernelImpl) injectResumeNewInput(proc *Process, uuid, newInput, finalOutput, path string) error {
	if res := strings.TrimSpace(finalOutput); res != "" {
		if apErr := k.ctxMgr.AppendMessage(proc.CtxID, rnixctx.RoleAssistant, res); apErr != nil {
			return fmt.Errorf("append final assistant output: %w", apErr)
		}
		log.Printf("[resume] uuid=%s: restored final assistant output (%d chars) before NewInput (%s path)",
			uuid, len(res), path)
	}
	if apErr := k.ctxMgr.AppendMessage(proc.CtxID, rnixctx.RoleUser, newInput); apErr != nil {
		return fmt.Errorf("append new input: %w", apErr)
	}
	log.Printf("[resume] uuid=%s: appended NewInput (%d chars) as next user turn (%s path)",
		uuid, len(newInput), path)
	return nil
}

// resolveResumeProjectConfig determines the effective ProjectConfig for a resume,
// mirroring the Spawn path's project-level provider escape hatch (spawn.go:588).
//
// The resumed process's OWN project is authoritative. Callers (CLI resume,
// dashboard r/fork, compose-resume) derive opts.ProjectConfig from the operator's
// cwd, which is the WRONG project whenever the operator runs from somewhere other
// than the project the process belongs to — that wrong config resolves the wrong
// (or no) project-level provider and fails the resume. So when the process's own
// project_dir is known (history: diskInfo.ProjectDir; checkpoint: persisted
// cp.ProjectDir; or oldProc.ProjectConfig.ProjectDir) AND differs from the
// caller-supplied opts.ProjectConfig's project, rebuild from the process's own
// project_dir and prefer it.
//
// Otherwise priority is unchanged (preserving spec-resume-project-provider-fix):
//  1. opts.ProjectConfig — caller-supplied. apply's reconnect-resume runs from the
//     process's own project, so opts == own (no mismatch, this branch is used).
//  2. oldProc.ProjectConfig — placeholder rebuilt by LoadSuspendedFromDisk.
//     AutoResumeDaemonShutdown resumes with an empty ResumeOpts{}, so for
//     daemon-self-start auto-resume of a project-level provider this is the
//     only in-memory source.
//  3. projectConfigLoader(projectDir) — last-resort rebuild from the on-disk
//     project_dir.
//
// Returns nil when none yields a config — callers then fall through to the
// global resolveLLMDevice validation, preserving back-compat for global
// providers and fail-fast for genuinely unknown ones.
func (k *KernelImpl) resolveResumeProjectConfig(opts ResumeOpts, oldProc *Process, projectDir string) *config.ProjectConfig {
	// The process's own authoritative project dir: prefer the explicit projectDir
	// (history diskInfo.ProjectDir / checkpoint cp.ProjectDir), fall back to the
	// rebuilt placeholder's project dir.
	ownDir := projectDir
	if ownDir == "" && oldProc != nil && oldProc.ProjectConfig != nil {
		ownDir = oldProc.ProjectConfig.ProjectDir
	}
	// Caller-supplied config is for a DIFFERENT project than the process's own
	// (operator resumed from another project's cwd) — honor the process's own.
	if ownDir != "" && opts.ProjectConfig != nil && opts.ProjectConfig.ProjectDir != ownDir && k.projectConfigLoader != nil {
		pc, err := k.projectConfigLoader(ownDir)
		switch {
		case err != nil:
			log.Printf("[resume] projectConfigLoader(%q) failed: %v; falling back to existing priority chain", ownDir, err)
		case pc != nil:
			log.Printf("[resume] caller projectDir %q != process projectDir %q; honoring process's own project",
				opts.ProjectConfig.ProjectDir, ownDir)
			return pc
		}
		// (nil, nil) — ownDir resolved to global/no-project (e.g. its .rnix was
		// removed). Do NOT short-circuit to nil: fall through to opts/oldProc so
		// the existing fallbacks still apply.
	}
	if opts.ProjectConfig != nil {
		return opts.ProjectConfig
	}
	if oldProc != nil && oldProc.ProjectConfig != nil {
		return oldProc.ProjectConfig
	}
	if projectDir != "" && k.projectConfigLoader != nil {
		pc, err := k.projectConfigLoader(projectDir)
		if err != nil {
			log.Printf("[resume] projectConfigLoader(%q) failed: %v; falling back to global provider validation", projectDir, err)
			return nil
		}
		return pc
	}
	return nil
}

// resolveResumeLLMDevice mirrors the Spawn path's branch at spawn.go:588 — when
// the effective ProjectConfig carries an LLMFileOpener, the provider may exist
// only at project level (e.g. opencodego defined solely in .rnix/providers.yaml),
// so we skip the global DriverRegistry validation and build the device path
// directly. openLLMDeviceForResume then opens it through the project opener.
// Without a project opener we fall through to the global resolveLLMDevice check,
// keeping the original error semantics for global / unknown providers.
func (k *KernelImpl) resolveResumeLLMDevice(effPC *config.ProjectConfig, provider string) (string, error) {
	if effPC != nil && effPC.LLMFileOpener != nil {
		return "/dev/llm/" + provider, nil
	}
	dev, _, err := k.resolveLLMDevice(nil, provider)
	return dev, err
}

// openLLMDeviceForResume mirrors spawn.go:528-545 — prefers proc.ProjectConfig
// .LLMFileOpener when the resumed process has a ProjectConfig, falling back to
// the global VFS driver otherwise. This is the single fix point for the Dashboard
// `r` 401 bug: before this helper, both resume paths called k.vfs.Open directly
// and silently dropped project-level API keys.
//
// Returns the registered FD on success. On failure returns an error suitable
// for wrapping in a SyscallError with the caller's op string.
func (k *KernelImpl) openLLMDeviceForResume(proc *Process, llmDevice string) (types.FD, error) {
	if proc.ProjectConfig != nil && proc.ProjectConfig.LLMFileOpener != nil {
		providerName := strings.TrimPrefix(llmDevice, "/dev/llm/")
		file, openErr := proc.ProjectConfig.LLMFileOpener(providerName, int(vfs.O_RDWR))
		if openErr == nil {
			if vfsFile, ok := file.(vfs.VFSFile); ok {
				return k.vfs.RegisterFD(proc.PID, vfsFile), nil
			}
			log.Printf("[resume] warning: LLMFileOpener returned non-VFSFile type %T for provider %q, falling back to global VFS", file, providerName)
		} else {
			log.Printf("[resume] LLMFileOpener for provider %q failed: %v; falling back to global VFS", providerName, openErr)
		}
	}
	return k.vfs.Open(proc.PID, llmDevice, vfs.O_RDWR)
}

// restoreParentLinkage restores the parent-child linkage for a resumed process.
// Resume creates a new in-memory Process; without this helper its PPID would
// stay 0 and the parent's Children slice would not include the new PID, so the
// Dashboard tree (BuildProcessTree) would render the resumed process as a
// top-level root next to its original parent — the "脱离了进程树" bug.
//
// Behavior:
//   - ParentUUID == "" → no-op (true root processes).
//   - Parent still alive in procTable → set proc.PPID and call parent.AddChild.
//   - Parent already dead (only on disk / procHistory) → leave PPID = 0 but
//     proc.ParentUUID is still set, so BuildProcessTree's UUID-keyed lookup
//     can attach the resumed node to its (dead) parent.
//
// In all cases proc.ParentUUID is set so the on-disk proc-info.json snapshot
// preserves lineage for the next daemon restart.
//
// Story 44.1 — the previous "walk up and Unsuspend cli_disconnected ancestors"
// branch (`reactivateCliDisconnectedAncestors`) was removed. Subtree resume is
// now the user's explicit choice via SIGRESUME / `rnix resume <ancestor-uuid>`
// / dashboard `R` on the ancestor row, not an implicit side effect of resuming
// any descendant. The dashboard-`r` regression that motivated Epic 44 is gone
// because the "child resume silently fails to wake the script runner ancestor"
// path no longer exists — the user is in control.
func (k *KernelImpl) restoreParentLinkage(proc *Process, parentUUID string) {
	if parentUUID == "" {
		return
	}
	proc.ParentUUID = parentUUID
	if parent, ok := k.GetProcessByUUID(parentUUID); ok {
		proc.PPID = parent.PID
		parent.AddChild(proc.PID)
	}
}

// SuspendReasonCLIDisconnected is the canonical SuspendReason value set when a
// script-runner process is suspended because its CLI client disconnected. It
// is the single source of truth shared between the kernel resume logic
// (kernel/resume.go) and the IPC handler that sets the reason
// (ipc/server_pipeline.go), so both agree on spelling at compile time.
//
// Story 44.1 — this constant is intentionally retained even though
// reactivateCliDisconnectedAncestors was removed. Story 44.2 (script-runner
// suspend redesign) still emits this reason string when the CLI disconnects,
// but the new contract is: the user manually `rnix resume <uuid>` or hits
// dashboard `R` on the ancestor to wake the subtree. No automatic ancestor
// wakeup happens on descendant resume anymore.
const SuspendReasonCLIDisconnected = "cli_disconnected"

// cleanupOldProcessAndHistory removes the old in-memory Process and procHistory
// entry that share the resume UUID. It is a no-op when fork=true (preserving
// the original lineage for the forked branch). Called by resumeFromDisk after all
// new-process allocations succeed.
//
// Story 48.1 code-review P4 — also releases the old process's MCP mount
// references. Without this, a non-fork resume of a Suspended process left
// oldProc's mounts (Status=Connected, refCount=1) live in the registry; the
// new proc's reattachMCPMounts then took an Acquire on each path, so when
// the new proc exited its Unmount only dropped refCount to 1 and the
// transport leaked until daemon shutdown.
func (k *KernelImpl) cleanupOldProcessAndHistory(oldProc *Process, uuid string, fork bool) {
	if fork {
		log.Printf("[resume-trace] cleanupOldProcessAndHistory skipped (fork=true) uuid=%s", uuid)
		return
	}
	if oldProc != nil {
		snap := oldProc.GetDetailSnapshot()
		log.Printf("[resume-trace] cleanupOldProcessAndHistory delete uuid=%s pid=%d state=%s tokens=%d ctx_id=%d",
			uuid, snap.PID, snap.State, snap.TokensUsed, snap.CtxID)
		if oldProc.CtxID > 0 {
			_ = k.ctxMgr.CtxFree(oldProc.CtxID)
		}
		// Release oldProc's MCP mount references before we drop the
		// process record. Mounts that aren't reused by the resumer drop to
		// refCount 0 and are torn down; mounts the resumer will Acquire
		// stay live with their refcount carried forward.
		if k.mountMgr != nil && len(oldProc.MCPMounts) > 0 {
			for _, path := range oldProc.MCPMounts {
				if err := k.mountMgr.Unmount(path); err != nil {
					log.Printf("[resume-trace] cleanupOldProcessAndHistory unmount uuid=%s path=%s: %v",
						uuid, path, err)
				}
			}
		}
		oldProc.mu.Lock()
		ppid := oldProc.PPID
		sw, ew, rw := oldProc.stepWriter, oldProc.eventWriter, oldProc.rawWriter
		oldProc.stepWriter, oldProc.eventWriter, oldProc.rawWriter = nil, nil, nil
		oldProc.mu.Unlock()
		if parent, ok := k.GetProcess(ppid); ok {
			parent.RemoveChild(oldProc.PID)
		}
		if sw != nil {
			_ = sw.Close()
		}
		if ew != nil {
			_ = ew.Close()
		}
		if rw != nil {
			_ = rw.Close()
		}
		k.procTable.Delete(oldProc.PID)
		if queue, ok := k.msgQueues.LoadAndDelete(oldProc.PID); ok {
			queue.close()
		}
	} else {
		log.Printf("[resume-trace] cleanupOldProcessAndHistory no-oldProc uuid=%s (procHistory.RemoveByUUID only)", uuid)
	}
	k.procHistory.RemoveByUUID(uuid)
}

// checkpointExists reports whether a checkpoint.json file is present on disk
// for the given UUID. Used by ResumeWithOpts to apply the spec L114-117
// checkpoint > history preference uniformly across all routing branches.
func checkpointExists(baseDir, uuid string) bool {
	if baseDir == "" || uuid == "" {
		return false
	}
	cpPath := filepath.Join(baseDir, "steps", uuid, "checkpoint.json")
	_, err := os.Stat(cpPath)
	return err == nil
}

// isValidUUIDFormat validates that a UUID string contains only safe characters
// (alphanumeric and dashes) to prevent path traversal attacks.
func isValidUUIDFormat(uuid string) bool {
	if len(uuid) < 1 || len(uuid) > 64 {
		return false
	}
	for _, c := range uuid {
		isAlnum := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		if !isAlnum && c != '-' {
			return false
		}
	}
	return true
}

// Resume restores a previously suspended or interrupted process from its checkpoint.
// It reads the checkpoint from disk, creates a new Process with a new PID,
// restores all state, and resumes the reasoning loop from the next step.
// The original UUID is preserved; the PID is newly allocated.
//
// Resume is a thin wrapper over ResumeWithOpts(uuid, ResumeOpts{}) — kept for
// backward compatibility with existing callers (30-4 tests, IPC client). All new
// code paths should call ResumeWithOpts directly. The previous standalone
// implementation has been removed; ResumeWithOpts → resumeFromDisk is the single
// source of truth.
func (k *KernelImpl) Resume(uuid string) (*ResumeResult, error) {
	return k.ResumeWithOpts(uuid, ResumeOpts{})
}

// compareEnvSnapshot compares checkpoint env snapshot with current environment
// and emits warning events for any differences.
func (k *KernelImpl) compareEnvSnapshot(proc *Process, snapshot map[string]string) {
	var diffs []string
	for key, oldVal := range snapshot {
		newVal := os.Getenv(key)
		if newVal != oldVal {
			if newVal == "" {
				diffs = append(diffs, fmt.Sprintf("%s: removed (was set)", key))
			} else {
				diffs = append(diffs, fmt.Sprintf("%s: changed", key))
			}
		}
	}
	if len(diffs) > 0 {
		k.emitEvent(proc, "ResumeEnvDrift", map[string]any{
			"changed_vars": diffs,
			"count":        len(diffs),
		}, nil, nil, 0)
		log.Printf("[kernel] resume uuid=%s env drift: %d vars changed", proc.UUID, len(diffs))
	}
}

// ResumeWithOpts is the extended Resume that supports fork mode and history-based resume.
// Suspended, zombie and dead processes, in memory or only on disk, are revived by
// resumeFromDisk; running ones are rejected.
func (k *KernelImpl) ResumeWithOpts(uuid string, opts ResumeOpts) (*ResumeResult, error) {
	start := time.Now()

	if uuid == "" {
		return nil, NewSyscallError("Resume", 0, "", fmt.Errorf("empty UUID"), types.ErrInvalid)
	}
	if !isValidUUIDFormat(uuid) {
		return nil, NewSyscallError("Resume", 0, "", fmt.Errorf("invalid UUID format: %s", uuid), types.ErrInvalid)
	}

	// Story 56.6: synthetic CLI-subagent observation nodes are not real rnix
	// processes — they have no spawnable state. Reject resume early (Epic 42
	// treats Dead as resumable, so this must be explicit) before any disk /
	// checkpoint routing tries to spawn a virtual node.
	if k.procHistory != nil {
		if info := k.procHistory.FindByUUID(uuid); info != nil && info.Synthetic {
			return nil, NewSyscallError("Resume", 0, "",
				fmt.Errorf("UUID %s is a synthetic CLI-subagent observation node and is not resumable", uuid),
				types.ErrInvalid)
		}
	}

	if proc, ok := k.GetProcessByUUID(uuid); ok && (proc.scriptRunner || proc.supervisor != nil) {
		return k.resumeInPlace(proc, opts)
	}

	k.resumeMu.Lock()
	defer k.resumeMu.Unlock()

	log.Printf("[resume-trace] ResumeWithOpts enter uuid=%s fork=%v from_step=%d", uuid, opts.Fork, opts.FromStep)
	defer func() {
		log.Printf("[resume-trace] ResumeWithOpts exit uuid=%s elapsed=%s", uuid, time.Since(start))
	}()

	baseDir := FindBaseDirByUUID(k.dataDir, uuid)
	if baseDir == "" {
		// Story 42.5 AC#6 — distinguish "garbage collected" from
		// "never spawned" using procHistory.HasEverSeen.
		if k.procHistory != nil && k.procHistory.HasEverSeen(uuid) {
			return nil, NewSyscallError("Resume", 0, "",
				fmt.Errorf("process data has been garbage collected (UUID %s)", uuid),
				types.ErrNotFound)
		}
		return nil, NewSyscallError("Resume", 0, "",
			fmt.Errorf("no data found for UUID %s: never spawned or never persisted", uuid),
			types.ErrNotFound)
	}

	// Route based on process state in procTable
	if found, ok := k.GetProcessByUUID(uuid); ok {
		snap := found.GetDetailSnapshot()
		state := snap.State
		log.Printf("[resume-trace] live proc found uuid=%s pid=%d state=%s tokens=%d ctx_id=%d",
			uuid, snap.PID, state, snap.TokensUsed, snap.CtxID)
		switch state {
		case types.StateRunning:
			return nil, NewSyscallError("Resume", found.PID, "",
				fmt.Errorf("process with UUID %s is in Running state, cannot resume", uuid), types.ErrInvalid)
		case types.StateSuspended, types.StateDead, types.StateZombie:
			if state == types.StateSuspended {
				waitSuspendSettled(found) // its files are the input of the resume
			}
			return k.resumeFromDisk(uuid, opts, start)
		default:
			return nil, NewSyscallError("Resume", found.PID, "",
				fmt.Errorf("process with UUID %s is in %s state", uuid, state), types.ErrInvalid)
		}
	}

	// Not in procTable — check disk
	stepsDir := filepath.Join(baseDir, "steps", uuid)
	if _, err := os.Stat(stepsDir); err != nil {
		if os.IsNotExist(err) {
			// Story 42.5 AC#6 — distinguish "garbage collected" from
			// "never spawned" using procHistory.HasEverSeen (true when the
			// UUID was Add'd then RemoveByUUID'd, the path gc takes).
			if k.procHistory != nil && k.procHistory.HasEverSeen(uuid) {
				return nil, NewSyscallError("Resume", 0, "",
					fmt.Errorf("process data has been garbage collected (UUID %s)", uuid),
					types.ErrNotFound)
			}
			return nil, NewSyscallError("Resume", 0, "",
				fmt.Errorf("no data found for UUID %s: never spawned or never persisted", uuid),
				types.ErrNotFound)
		}
		return nil, NewSyscallError("Resume", 0, "",
			fmt.Errorf("stat steps dir: %w", err), types.ErrInternal)
	}

	return k.resumeFromDisk(uuid, opts, start)
}

// resumeInPlace continues a paused script or supervisor, together with the agents
// that were paused with it. Its position exists only in memory, so it cannot be
// forked or continued after it has ended.
func (k *KernelImpl) resumeInPlace(proc *Process, opts ResumeOpts) (*ResumeResult, error) {
	kind := "script"
	if proc.supervisor != nil {
		kind = "supervisor"
	}
	if state := proc.GetState(); state != types.StateSuspended {
		return nil, NewSyscallError("Resume", proc.PID, "",
			fmt.Errorf("%s %s is %s, only a paused %s can be resumed", kind, proc.UUID, state, kind), types.ErrInvalid)
	}
	if opts.Fork || opts.FromStep != 0 || opts.NewInput != "" {
		return nil, NewSyscallError("Resume", proc.PID, "",
			fmt.Errorf("a %s can only continue where it was paused, without fork, from-step or new input", kind), types.ErrInvalid)
	}
	if _, _, err := k.ResumeSubtree(proc.PID); err != nil {
		return nil, err
	}
	return &ResumeResult{PID: proc.PID, UUID: proc.UUID}, nil
}

// resumeFromDisk revives a process from its step directory. Identity, limits and
// permissions come from proc-info.json, the system prompt from process-meta.json,
// and the conversation from checkpoint.json or steps.jsonl, whichever is newer
// (see loadConversation). A checkpoint alone is enough when the other files are
// missing.
func (k *KernelImpl) resumeFromDisk(uuid string, opts ResumeOpts, start time.Time) (*ResumeResult, error) {
	fail := func(pid types.PID, dev string, code types.ErrCode, err error) (*ResumeResult, error) {
		return nil, NewSyscallError("Resume", pid, dev, err, code)
	}
	baseDir := FindBaseDirByUUID(k.dataDir, uuid)
	if baseDir == "" {
		return fail(0, "", types.ErrNotFound, fmt.Errorf("no on-disk data for UUID %s", uuid))
	}
	stepsDir := filepath.Join(baseDir, "steps", uuid)

	// Story 42.3 — zero means "no truncation"; the upper bound is checked once
	// steps.jsonl has been read.
	if opts.FromStep < 0 {
		return nil, NewCompactSyscallError("Resume", types.ErrInvalid,
			fmt.Errorf("ErrInvalid: from_step %d invalid (must be >= 0)", opts.FromStep))
	}

	info, infoErr := readProcInfo(stepsDir)
	haveInfo := infoErr == nil
	if infoErr != nil && !os.IsNotExist(infoErr) {
		return fail(0, "", types.ErrInternal, fmt.Errorf("read proc-info.json: %w", infoErr))
	}
	// Story 56.6: disk-level guard; the in-memory one in ResumeWithOpts misses
	// synthetic nodes evicted from procHistory.
	if info.Synthetic {
		return fail(0, "", types.ErrInvalid,
			fmt.Errorf("UUID %s is a synthetic CLI-subagent observation node and is not resumable", uuid))
	}

	var cp *CheckpointData
	if checkpointExists(baseDir, uuid) {
		data, err := readCheckpoint(stepsDir)
		if err == nil && data.UUID != uuid {
			err = fmt.Errorf("checkpoint UUID mismatch: got %s, want %s", data.UUID, uuid)
		}
		_, _, stepsErr := jsonl.Stat(filepath.Join(stepsDir, "steps.jsonl"))
		switch {
		case err == nil:
			cp = data
		case haveInfo && stepsErr == nil:
			log.Printf("[resume] uuid=%s: ignoring unusable checkpoint, using steps.jsonl: %v", uuid, err)
		default:
			return fail(0, "", types.ErrInvalid, fmt.Errorf("checkpoint corrupted: %w", err))
		}
	}
	if !haveInfo && cp == nil {
		// Story 42.5 AC#6 — tell "garbage collected" from "never spawned".
		if k.procHistory != nil && k.procHistory.HasEverSeen(uuid) {
			return fail(0, "", types.ErrNotFound, fmt.Errorf("process data has been garbage collected (UUID %s)", uuid))
		}
		return fail(0, "", types.ErrNotFound, fmt.Errorf("no data found for UUID %s: never spawned or never persisted", uuid))
	}

	// Story 42.3 — a checkpoint is one snapshot and cannot be rewound. A fork can
	// replay steps.jsonl instead; a non-fork resume keeps both files in place, so
	// rewinding it would leave a checkpoint from the abandoned future behind.
	if cp != nil && opts.FromStep > 0 && opts.FromStep != cp.LastStep {
		_, _, stepsErr := jsonl.Stat(filepath.Join(stepsDir, "steps.jsonl"))
		if !opts.Fork || !haveInfo || stepsErr != nil {
			return nil, NewCompactSyscallError("Resume", types.ErrInvalid,
				fmt.Errorf("ErrInvalid: from_step %d requires history path; checkpoint at step %d (full snapshot, no partial replay); use --fork",
					opts.FromStep, cp.LastStep))
		}
	}
	// FromStep equal to the checkpoint's step is what the checkpoint holds.
	replayTo := opts.FromStep
	if cp != nil && opts.FromStep == cp.LastStep {
		replayTo = 0
	}

	if cp != nil {
		fillProcInfoFromCheckpoint(&info, &cp.ProcState)
	}
	contextFull := info.SuspendReason == "context_full" ||
		strings.Contains(strings.ToLower(info.ExitReason), "context_full") ||
		// Snapshots from before exit_reason existed carry it in result.
		(info.ExitReason == "" && strings.Contains(strings.ToLower(info.Result), "context_full")) ||
		(!haveInfo && cp.ProcState.SuspendReason == "context_full")

	if info.Provider == "" {
		// No default: another provider would silently change behavior and cost.
		return fail(0, "", types.ErrInvalid, fmt.Errorf(
			"provider missing in proc-info.json for UUID %s: scripts and supervisors cannot be resumed once they have ended, start them again", uuid))
	}

	// The old instance is removed only after every allocation below succeeded,
	// and not at all when forking.
	var oldProc *Process
	if found, ok := k.GetProcessByUUID(uuid); ok {
		oldProc = found
	}

	// Resolved before the LLM-device check so providers defined only in the
	// project's .rnix/providers.yaml are found.
	effPC := k.resolveResumeProjectConfig(opts, oldProc, info.ProjectDir)
	llmDevice, resolveErr := k.resolveResumeLLMDevice(effPC, info.Provider)
	if resolveErr != nil {
		return fail(0, "", types.ErrDriver, fmt.Errorf("LLM provider %q not available: %w", info.Provider, resolveErr))
	}

	proc := NewProcess(0, info.Intent, info.Skills)
	added := false
	defer func() {
		if !added {
			_ = k.vfs.CloseAll(proc.PID) // also drops its working directory
		}
	}()
	proc.ProjectConfig = effPC
	if effPC != nil && effPC.ProjectDir != "" {
		k.vfs.SetWorkDir(proc.PID, effPC.ProjectDir)
	}
	if opts.Fork {
		if proc.UUID == "" || proc.UUID == uuid {
			return fail(proc.PID, "", types.ErrInternal,
				fmt.Errorf("fork: new UUID generation produced empty or duplicate UUID %q", proc.UUID))
		}
		proc.OriginUUID = uuid
	} else {
		proc.UUID = uuid
		proc.OriginUUID = info.OriginUUID
	}
	proc.PrimaryDevice = llmDevice
	k.restoreProcState(proc, info)

	src, rehydrateErr := k.rehydrate(proc, stepsDir, cp, 0, replayTo)
	if rehydrateErr != nil {
		// Report the caller's operation, not the helper's.
		if se, ok := rehydrateErr.(*SyscallError); ok {
			se.Syscall = "Resume"
		}
		return nil, rehydrateErr
	}
	abort := func() {
		_ = k.ctxMgr.CtxFree(proc.CtxID)
		proc.CtxID = 0
	}
	if replayTo > 0 && replayTo > src.totalSteps {
		abort()
		return nil, NewCompactSyscallError("Resume", types.ErrInvalid,
			fmt.Errorf("ErrInvalid: from_step %d exceeds total steps (actual: %d)", replayTo, src.totalSteps))
	}
	startStep := src.lastStep + 1
	if replayTo > 0 {
		startStep = replayTo + 1
	}
	// A CLI session counts its own turns (see reasonStep).
	if src.fromCheckpoint && proc.cliSession == nil && proc.MaxSteps > 0 && startStep > proc.MaxSteps {
		abort()
		return fail(0, "", types.ErrInvalid,
			fmt.Errorf("checkpoint at max step %d/%d — nothing to resume", src.lastStep, proc.MaxSteps))
	}
	proc.ResumedFromStep = startStep

	if opts.Fork {
		// The child belongs to the original; a fork never waits for it.
		proc.mu.Lock()
		pending := proc.pendingChild
		proc.mu.Unlock()
		if pending != nil {
			result, _, found := k.finishedChildFromDisk(pending.ChildUUID)
			if pending.IntentID != "" {
				result = fmt.Sprintf("[interrupted] The execution of %s was cut off. It belongs to the process this one was forked from.", pending.IntentID)
			} else if !found {
				result = lostChildResult
			}
			k.answerPendingChild(proc, startStep, pending, result)
		}
	}

	if input := opts.NewInput; strings.TrimSpace(input) != "" {
		// The restored messages usually stop before the last round's final answer.
		// Put it back first, or the model repeats that round (apex 10-11).
		finalOutput := strings.TrimSpace(info.Result)
		proc.addCLIFollowUp(finalOutput, input)
		if snapshotEndsWithAssistant(src.snapshot, finalOutput) {
			finalOutput = ""
		}
		proc.mu.Lock()
		waiting := proc.pendingChild != nil
		if waiting {
			proc.pendingInput = input // must follow the open call's result
		}
		proc.mu.Unlock()
		if !waiting {
			if err := k.injectResumeNewInput(proc, uuid, input, finalOutput, src.name()); err != nil {
				abort()
				return fail(proc.PID, "", types.ErrInternal, err)
			}
		}
	}

	if cp != nil && len(cp.ProcState.EnvSnapshot) > 0 {
		k.compareEnvSnapshot(proc, cp.ProcState.EnvSnapshot)
	}

	llmFD, openErr := k.openLLMDeviceForResume(proc, llmDevice)
	if openErr != nil {
		abort()
		return fail(proc.PID, llmDevice, types.ErrDriver, fmt.Errorf("LLM device open failed: %w", openErr))
	}
	proc.FDTable[llmFD] = nil
	k.setupDriverStreamHandler(proc, llmFD)
	proc.prepareCLISession(opts.Fork, replayTo > 0 && replayTo < src.totalSteps)

	log.Printf("[resume-trace] resumeFromDisk pre-cleanup uuid=%s newPID=%d oldProc=%v source=%s",
		uuid, proc.PID, oldProc != nil, src.name())
	k.cleanupOldProcessAndHistory(oldProc, uuid, opts.Fork)
	// Linked only now: an earlier failure must not leave a phantom child behind.
	k.restoreParentLinkage(proc, info.ParentUUID)

	if proc.cancel != nil {
		proc.cancel() // release the ctx created by NewProcess
	}
	gctx, cancel := gocontext.WithCancel(gocontext.Background())
	gctx = ContextWithPID(gctx, proc.PID)
	proc.cancel = cancel
	proc.ctx = gctx

	added = true
	k.AddProcess(proc)
	k.msgQueues.Store(proc.PID, newMessageQueue())
	replacedPID := types.PID(0)
	if oldProc != nil && !opts.Fork {
		replacedPID = oldProc.PID
	}
	k.immuneDaemon.OnProcessResume(replacedPID, proc.PID, proc.AgentTemplate, projectIDFor(proc.ProjectConfig, "global"))
	if oldProc != nil && !opts.Fork {
		oldProc.replaceWith(proc) // anyone waiting on the old instance follows
	}
	// Writers must exist before the events below (Story 48.1 code-review P1).
	k.attachStepObservation(proc)
	log.Printf("[resume-trace] resumeFromDisk post-AddProcess uuid=%s newPID=%d state=%s tokens=%d ctx_id=%d",
		uuid, proc.PID, proc.GetState(), proc.TokensUsed, proc.CtxID)

	// Story 42.3 — make origin_uuid / resumed_from_step visible on disk right away.
	if procInfo, piErr := k.GetProcInfo(proc.PID); piErr == nil && procInfo != nil {
		if saveErr := SaveProcInfo(baseDir, *procInfo); saveErr != nil {
			log.Printf("[resume] SaveProcInfo(new uuid=%s) failed: %v", proc.UUID, saveErr)
		}
	}

	event, args := "ResumeFromHistory", map[string]any{
		"uuid":          uuid,
		"from_step":     startStep,
		"provider":      proc.Provider,
		"model":         proc.Model,
		"fork":          opts.Fork,
		"new_input_len": len(opts.NewInput),
	}
	if src.fromCheckpoint {
		event = "Resume"
		args["checkpoint"] = src.lastStep
	} else {
		args["last_step"] = src.lastStep
	}
	k.emitEvent(proc, event, args, proc.PID, nil, time.Since(start))
	warning := k.warnCLIRestart(proc)

	// Story 48.1 — after the resume event so events.jsonl keeps that order. A
	// server that fails to come up is dropped, not fatal.
	k.reattachMCPMounts(proc, info)

	spawnOpts := SpawnOpts{Model: proc.Model, StartStep: startStep}
	proc.wg.Go(func() {
		defer k.recoverProcessPanic(proc) // covers the pre-loop compact too
		defer func() { _ = k.vfs.CloseAll(proc.PID) }()
		// apex 10-11: hold the first round until the IPC handler has sent its OK.
		if opts.LaunchReady != nil {
			select {
			case <-opts.LaunchReady:
			case <-gctx.Done():
				return
			}
		}
		_ = proc.Start()
		if contextFull && !k.resumeFromContextFull(proc, startStep) {
			return
		}
		k.reasonStep(proc, llmFD, spawnOpts)
	})

	// Story 44.3 AC#4 — bring the suspended subtree back together with its root.
	// resumeMu is already held, hence the Locked variant.
	if !opts.Fork {
		k.procTable.Range(func(_ types.PID, candidate *Process) bool {
			if candidate.PID == proc.PID || candidate.ParentUUID != proc.UUID {
				return true
			}
			if st := candidate.GetState(); st != types.StateSuspended && st != types.StateRunning {
				return true
			}
			if !slices.Contains(proc.GetChildren(), candidate.PID) {
				proc.AddChild(candidate.PID)
			}
			candidate.mu.Lock()
			candidate.PPID = proc.PID
			candidate.mu.Unlock()
			return true
		})
		if _, _, subErr := k.resumeSubtreeLocked(proc); subErr != nil {
			log.Printf("[resume] subtree wakeup uuid=%s failed: %v", uuid, subErr)
		}
	}

	if k.callbacks != nil {
		k.callbacks.OnSpawn(proc.PID, proc.Intent, proc.Provider, proc.Model, proc.UUID)
	}
	log.Printf("[kernel] resume(%s) uuid=%s new_pid=%d from_step=%d fork=%v (took %v)",
		src.name(), uuid, proc.PID, startStep, opts.Fork, time.Since(start))

	return &ResumeResult{
		PID:             proc.PID,
		UUID:            proc.UUID,
		ResumedFromStep: startStep,
		Warning:         warning,
	}, nil
}

// conversation is the restored message history and where it came from.
type conversation struct {
	messages       []rnixctx.Message
	snapshot       json.RawMessage // checkpoint context snapshot; nil for steps.jsonl
	basePrompt     string          // agent instructions stored in the checkpoint
	lastStep       int
	totalSteps     int // highest step in steps.jsonl, ignoring truncation
	fromCheckpoint bool
}

func (c conversation) name() string {
	if c.fromCheckpoint {
		return "checkpoint"
	}
	return "history"
}

// loadConversation picks the newest record of the conversation. A checkpoint
// contains the results of its step. steps.jsonl wins when it has steps the
// checkpoint does not cover (daemon crash between two periodic checkpoints), or
// when maxStep asks for an earlier point.
func (k *KernelImpl) loadConversation(stepsDir string, cp *CheckpointData, maxStep int) (conversation, error) {
	lastStep, messages, totalSteps, err := k.parseStepsJSONL(filepath.Join(stepsDir, "steps.jsonl"), maxStep)
	fromSteps := conversation{messages: messages, lastStep: lastStep, totalSteps: totalSteps}
	if cp == nil || maxStep > 0 {
		return fromSteps, err
	}
	if err != nil {
		if se, ok := errors.AsType[*SyscallError](err); !ok || se.Code != types.ErrNotFound {
			log.Printf("[resume] %s: steps.jsonl unreadable, using checkpoint: %v", stepsDir, err)
		}
	} else if totalSteps > max(cp.LastStep, cp.CoversStep) && len(messages) > 0 {
		return fromSteps, nil
	}
	var snap struct {
		SystemPrompt string            `json:"system_prompt"`
		Messages     []rnixctx.Message `json:"messages"`
	}
	if uerr := json.Unmarshal(cp.ContextSnapshot, &snap); uerr != nil {
		return conversation{}, NewSyscallError("Resume", 0, "",
			fmt.Errorf("context deserialize: %w", uerr), types.ErrInternal)
	}
	return conversation{
		messages:       snap.Messages,
		snapshot:       cp.ContextSnapshot,
		basePrompt:     snap.SystemPrompt,
		lastStep:       cp.LastStep,
		totalSteps:     totalSteps,
		fromCheckpoint: true,
	}, nil
}

// parseStepsJSONL reads steps.jsonl and extracts the last step number and messages.
// Messages semantics: each StepRecord.Messages field already contains the cumulative
// message history at the time of that LLM call (see observe.go writeStepRecord).
// Therefore we use the LAST record's messages, NOT the concatenation of all records
// (which would yield O(N^2) duplicates).
//
// Story 42.3 — maxStep parameter:
//   - maxStep == 0  → no truncation (legacy behavior preserved)
//   - maxStep  > 0  → only records with `step <= maxStep` are considered when
//     building the resumed-from-step boundary; the returned `lastStep` is capped
//     at `maxStep` and `messages` is sourced from the highest step <= maxStep.
//
// Returns (lastStep, messages, totalSteps, err) where totalSteps is the highest
// step number observed across the entire file (independent of maxStep) — callers
// use it for out-of-range validation in ResumeWithOpts.
func (k *KernelImpl) parseStepsJSONL(path string, maxStep int) (int, []rnixctx.Message, int, error) {
	f, err := jsonl.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil, 0, NewSyscallError("Resume", 0, "",
				fmt.Errorf("steps.jsonl not found"), types.ErrNotFound)
		}
		return 0, nil, 0, NewSyscallError("Resume", 0, "",
			fmt.Errorf("open steps.jsonl: %w", err), types.ErrInternal)
	}
	defer f.Close()

	var lastStep int   // highest step considered for messages (bounded by maxStep)
	var totalSteps int // highest step across the entire file (for range validation)
	var lastMessagesRaw json.RawMessage
	var lastCount int
	var seenInWindow bool // true once we encountered any record within [0..maxStep]

	// Story 72.1: unbounded line reads. The former 1 MB scanner limit made any
	// process with an oversized step permanently un-resumable (ErrInternal).
	// The hard-fail-on-malformed-line semantic below is deliberate and retained:
	// resuming with a wrong context is worse than not resuming, so fn returns
	// the error and jsonl.Scan propagates it verbatim.
	scanErr := jsonl.Scan(f, path, func(line []byte) error {
		var record stepRecordPartial
		if err := json.Unmarshal(line, &record); err != nil {
			return NewSyscallError("Resume", 0, "",
				fmt.Errorf("parse steps.jsonl line: %w", err), types.ErrInternal)
		}
		if record.Step > totalSteps {
			totalSteps = record.Step
		}
		// Apply maxStep truncation. maxStep == 0 means "no truncation".
		if maxStep > 0 && record.Step > maxStep {
			return nil
		}
		// Track the highest record within the [0..maxStep] window. A step can be
		// recorded more than once (a spawn plus the closing record, or a step run
		// again after a resume): keep the one with the longer conversation, so a
		// record without messages never replaces one that has them.
		if !seenInWindow || record.Step > lastStep {
			seenInWindow = true
			lastStep = record.Step
			if len(record.Messages) > 0 {
				lastMessagesRaw = append(lastMessagesRaw[:0], record.Messages...)
				lastCount = record.MessageCount
			}
		} else if record.Step == lastStep && record.MessageCount > lastCount && len(record.Messages) > 0 {
			lastMessagesRaw = append(lastMessagesRaw[:0], record.Messages...)
			lastCount = record.MessageCount
		}
		return nil
	})
	if scanErr != nil {
		// A parse failure is already a fully-formed SyscallError; only wrap
		// genuine I/O errors.
		if _, ok := errors.AsType[*SyscallError](scanErr); ok {
			return 0, nil, 0, scanErr
		}
		return 0, nil, 0, NewSyscallError("Resume", 0, "",
			fmt.Errorf("scan steps.jsonl: %w", scanErr), types.ErrInternal)
	}

	var messages []rnixctx.Message
	if len(lastMessagesRaw) > 0 {
		if err := json.Unmarshal(lastMessagesRaw, &messages); err != nil {
			// Legacy/corrupt schema: log loud, return empty messages so caller can decide.
			// Don't fail the resume — system_prompt + most recent steps may be enough.
			log.Printf("[resume] parseStepsJSONL: messages unmarshal failed at step %d: %v", lastStep, err)
		}
	}
	return lastStep, messages, totalSteps, nil
}

// stepRecordPartial is a minimal struct for parsing steps.jsonl during resume.
type stepRecordPartial struct {
	Step         int             `json:"step"`
	Messages     json.RawMessage `json:"messages"`
	MessageCount int             `json:"message_count"`
}
