package kernel

import (
	gocontext "context"
	"log"
	"time"

	"github.com/rnixai/rnix/internal/types"
)

// UnclaimedZombieTTL is how long a finished process without a waiting parent
// keeps its resources before the reaper releases them.
const UnclaimedZombieTTL = 10 * time.Second

// AwaitExit blocks until proc has finished and written its final state, and
// returns the instance that finished with its exit status. Any number of callers
// can wait for the same process.
//
// A pause by the user is not an exit: the wait goes on, also when `rnix resume`
// continues the process as a new instance. With stopOnSuspend it ends when the
// process suspends itself (budget, quota, full context, loop detection); the
// returned instance is then Suspended and must not be reaped.
func AwaitExit(ctx gocontext.Context, proc *Process, stopOnSuspend bool) (*Process, ExitStatus, error) {
	for {
		// Done has a single slot and also carries suspend notifications. Those
		// matter only to callers that stop on them; the others leave it alone.
		var suspended <-chan ExitStatus
		if stopOnSuspend {
			suspended = proc.Done
		}
		select {
		case <-proc.TerminatedCh():
			proc.AwaitSettled()
			return proc, proc.ExitSnapshot(), nil
		case <-proc.ReplacedCh():
			if !proc.hasEnded() {
				proc = proc.Replacement()
			}
		case exit := <-suspended:
			if proc.hasEnded() {
				continue // TerminatedCh has the final status
			}
			if exit.Code != ExitSuspended {
				return proc, exit, nil
			}
			if !isUserPause(exit) {
				// Leave it for other waiters; a resume clears it.
				select {
				case proc.Done <- exit:
				default:
				}
				return proc, exit, nil
			}
		case <-ctx.Done():
			return proc, ExitStatus{}, ctx.Err()
		}
	}
}

// isUserPause reports whether a suspend notification stems from an external
// pause. notifySuspendDone runs before suspendProcess records the reason, so
// such a notification may carry none.
func isUserPause(exit ExitStatus) bool {
	switch exit.Reason {
	case "suspended", "suspended: user_paused", "suspended: user_suspended":
		return true
	}
	return false
}

// AwaitSettled blocks until the goroutine that ran the process is gone. After
// TerminatedCh is closed that is a short wait, for the last writes to disk.
func (p *Process) AwaitSettled() { p.wg.Wait() }

// hasEnded reports whether the process reached a terminal state.
func (p *Process) hasEnded() bool {
	s := p.GetState()
	return s == types.StateZombie || s == types.StateDead
}

// reapUnclaimed releases processes that finished more than ttl ago and have no
// parent that could still collect them: nobody waits for a process that was
// resumed in place, started by a client that went away, or resumed at startup.
func (k *KernelImpl) reapUnclaimed(ttl time.Duration) {
	var found []*Process
	k.procTable.Range(func(_ types.PID, proc *Process) bool {
		proc.mu.Lock()
		due := proc.State == types.StateZombie && !proc.zombieAt.IsZero() && time.Since(proc.zombieAt) > ttl
		ppid := proc.PPID
		proc.mu.Unlock()
		if !due {
			return true
		}
		if ppid > 0 {
			if parent, ok := k.GetProcess(ppid); ok && !parent.hasEnded() {
				return true
			}
		}
		found = append(found, proc)
		return true
	})
	for _, proc := range found {
		if !proc.reapClaimed.CompareAndSwap(false, true) {
			continue
		}
		// Its own goroutine: a process that is slow to wind down must not hold
		// up the reaper.
		k.reaperWg.Go(func() {
			log.Printf("[reaper] pid=%d uuid=%s: nobody collected it, releasing", proc.PID, proc.UUID)
			k.reapProcess(proc)
		})
	}
}
