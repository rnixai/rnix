package ipc

import (
	"context"

	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/kernel"
	"github.com/rnixai/rnix/shell"
)

// processSuspendController adapts a *kernel.Process to the
// shell.SuspendController interface so ScriptExecutor can park at statement
// boundaries when the script-runner subtree is SIGPAUSE-suspended, without the
// shell package importing kernel (Story 44.2 AC#3).
type processSuspendController struct{ proc *kernel.Process }

func (c processSuspendController) IsSuspendRequested() bool { return c.proc.IsSuspendRequested() }
func (c processSuspendController) ResumedCh() <-chan struct{} { return c.proc.ResumedCh() }

// Compile-time interface satisfaction guard (Story 44.2 AC#3).
var _ shell.SuspendController = processSuspendController{}

// HasEnded reports whether the script's process was killed.
func (c processSuspendController) HasEnded() bool {
	s := c.proc.GetState()
	return s == types.StateZombie || s == types.StateDead
}

// runCancelWatcher implements the CancelledCh watcher of handleExecScript
// (Story 44.2 AC#1.b), extracted so it is unit-testable without a full
// conn/handler pair. It calls scriptCancel when the daemon shuts down (done) or
// the script's process is killed, and returns when scriptCtx ends.
//
// A pause also cancels the process context, but must not end the script: the
// executor parks at the next statement boundary. suspendOneForSubtree sets the
// suspend flag before it cancels, and resumeOneForSubtree installs a new context
// before it clears the flag. So "cancelled without the flag" is a kill only if
// the current context is cancelled too. After a resume the watch starts over
// with the new context.
func runCancelWatcher(done <-chan struct{}, scriptCtx context.Context,
	scriptProc *kernel.Process, scriptCancel context.CancelCauseFunc) {
	for {
		resumed := scriptProc.ResumedCh()
		select {
		case <-done:
			scriptCancel(nil)
			return
		case <-scriptProc.TerminatedCh():
			scriptCancel(nil)
			return
		case <-scriptCtx.Done():
			return
		case <-scriptProc.CancelledCh():
		}

		if !scriptProc.IsSuspendRequested() {
			if scriptProc.IsCancelled() {
				scriptCancel(nil)
				return
			}
			continue // paused and resumed meanwhile
		}
		select {
		case <-done:
			scriptCancel(nil)
			return
		case <-scriptProc.TerminatedCh():
			scriptCancel(nil)
			return
		case <-scriptCtx.Done():
			return
		case <-resumed:
		}
	}
}
