package kernel

import (
	"fmt"
	"log"
	"slices"
	"sync"
	"time"

	gocontext "context"

	"github.com/rnixai/rnix/agents"
	"github.com/rnixai/rnix/internal/types"
)

// RestartStrategy defines how a Supervisor responds to child failures.
type RestartStrategy string

const (
	OneForOne  RestartStrategy = "one_for_one"
	OneForAll  RestartStrategy = "one_for_all"
	RestForOne RestartStrategy = "rest_for_one"
)

// ChildRestart defines the restart policy for individual children.
type ChildRestart string

const (
	RestartPermanent ChildRestart = "permanent"
	RestartTransient ChildRestart = "transient"
	RestartTemporary ChildRestart = "temporary"
)

// ChildSpec describes a child process to be supervised.
type ChildSpec struct {
	Name          string
	Intent        string
	Agent         *agents.AgentInfo
	Model         string
	Provider      string
	ContextBudget int
	Restart       ChildRestart
}

// SupervisorSpec configures a Supervisor's behavior.
type SupervisorSpec struct {
	Strategy    RestartStrategy
	MaxRestarts int
	MaxWindow   time.Duration
	Children    []ChildSpec
	GracePeriod time.Duration // 0 = use DefaultGracePeriod; >0 = custom grace period for stopChild
}

// childExit carries information about a child process exiting.
type childExit struct {
	index int
	pid   types.PID // identifies which generation of child sent this event
	now   types.PID // its PID when it exited; differs if it was resumed as a new instance
	exit  ExitStatus
}

// supervisedChild tracks a running child within the Supervisor.
type supervisedChild struct {
	spec  ChildSpec
	pid   types.PID
	uuid  string // UUID of the child process, for IPC message recovery on restart
	index int
	alive bool
}

// Supervisor manages a set of child processes with automatic restart.
type Supervisor struct {
	proc         *Process
	spec         SupervisorSpec
	kernel       *KernelImpl
	children     []*supervisedChild
	exitCh       chan childExit
	restartTimes []time.Time
	mu           sync.Mutex

	// pendingRestart is the index of the child whose restart is waiting for its
	// backoff, or -1. It outlives a pause of the supervisor.
	pendingRestart int

	// Story 22.4: capability migration on restart exhaustion
	immuneDaemon *ImmuneDaemon
}

// newSupervisor creates a new Supervisor instance.
func newSupervisor(proc *Process, spec SupervisorSpec, k *KernelImpl) *Supervisor {
	return &Supervisor{
		proc:     proc,
		spec:     spec,
		kernel:   k,
		children: make([]*supervisedChild, len(spec.Children)),
		exitCh:   make(chan childExit, len(spec.Children)),

		pendingRestart: -1,
	}
}

// SupervisorManager defines the interface for spawning Supervisor processes.
type SupervisorManager interface {
	SpawnSupervisor(spec SupervisorSpec) (types.PID, error)
}

// Compile-time interface compliance check.
var _ SupervisorManager = (*KernelImpl)(nil)

// SpawnSupervisor creates a Supervisor process that manages child processes.
func (k *KernelImpl) SpawnSupervisor(spec SupervisorSpec) (types.PID, error) {
	start := time.Now()

	if len(spec.Children) == 0 {
		return 0, NewSyscallError("SpawnSupervisor", 0, "",
			fmt.Errorf("supervisor must have at least one child spec"), types.ErrInvalid)
	}
	switch spec.Strategy {
	case "":
		spec.Strategy = OneForOne
	case OneForOne, OneForAll, RestForOne:
	default:
		return 0, NewSyscallError("SpawnSupervisor", 0, "",
			fmt.Errorf("unknown strategy %q (valid: %s, %s, %s)", spec.Strategy, OneForOne, OneForAll, RestForOne), types.ErrInvalid)
	}
	if spec.MaxRestarts <= 0 {
		spec.MaxRestarts = 3
	}
	if spec.MaxWindow <= 0 {
		spec.MaxWindow = 60 * time.Second
	}
	for i, cs := range spec.Children {
		if cs.Restart == "" {
			spec.Children[i].Restart = RestartPermanent
		}
	}

	proc := NewProcess(0, "supervisor:"+string(spec.Strategy), nil)
	ctx, cancel := gocontext.WithCancel(gocontext.Background())
	ctx = ContextWithPID(ctx, proc.PID)
	proc.cancel = cancel
	proc.ctx = ctx

	k.AddProcess(proc)
	k.msgQueues.Store(proc.PID, newMessageQueue())

	sup := newSupervisor(proc, spec, k)
	sup.immuneDaemon = k.immuneDaemon

	k.emitEvent(proc, "SpawnSupervisor", map[string]any{
		"strategy":     string(spec.Strategy),
		"max_restarts": spec.MaxRestarts,
		"max_window":   spec.MaxWindow.String(),
		"children":     len(spec.Children),
	}, proc.PID, nil, time.Since(start))

	proc.supervisor = sup
	proc.wg.Go(func() {
		_ = proc.Start()
		sup.run()
	})

	if k.callbacks != nil {
		k.callbacks.OnSpawn(proc.PID, proc.Intent, "", "", proc.UUID)
	}

	return proc.PID, nil
}

// run is the Supervisor's main loop: starts children, then monitors.
func (s *Supervisor) run() {
	// Phase 1: Start all children in order
	for i, childSpec := range s.spec.Children {
		pid, err := s.startChild(i, childSpec)
		if err != nil {
			s.shutdownStarted(i)
			s.kernel.finishProcess(s.proc, ExitStatus{
				Code:   1,
				Reason: fmt.Sprintf("child %q start failed: %v", childSpec.Name, err),
				Err:    err,
			})
			return
		}
		s.children[i] = &supervisedChild{
			spec:  childSpec,
			pid:   pid,
			uuid:  s.childUUID(pid),
			index: i,
			alive: true,
		}
	}

	s.monitor()
}

// monitor reacts to exits of the children until the supervisor ends or is
// paused. Resuming the supervisor calls it again; exits in the meantime wait in
// exitCh.
func (s *Supervisor) monitor() {
	if s.pendingRestart >= 0 && !s.restartPending() {
		return
	}
	for {
		select {
		case ce := <-s.exitCh:
			if s.proc.GetState() != types.StateRunning {
				return
			}
			if c := s.children[ce.index]; c != nil && c.alive && c.pid == ce.pid {
				c.pid = ce.now
			}
			s.handleChildExit(ce.index, ce.now, ce.exit)
			if s.proc.GetState() != types.StateRunning || s.pendingRestart >= 0 {
				return // ended, or paused during a restart backoff
			}
			if s.allDone() {
				s.kernel.finishProcess(s.proc, ExitStatus{
					Code: 0, Reason: "all children completed",
				})
				return
			}
		case <-s.proc.ctx.Done():
			if s.proc.IsSuspendRequested() {
				return // paused; the children are paused with it
			}
			s.shutdownAll()
			s.kernel.finishProcess(s.proc, ExitStatus{
				Code: 0, Reason: "supervisor cancelled",
			})
			return
		}
	}
}

// startChild spawns a single child process and starts a monitor goroutine.
func (s *Supervisor) startChild(idx int, spec ChildSpec) (types.PID, error) {
	opts := SpawnOpts{
		ParentPID:     s.proc.PID,
		Model:         spec.Model,
		Provider:      spec.Provider,
		ContextBudget: spec.ContextBudget,
	}
	pid, err := s.kernel.Spawn(spec.Intent, spec.Agent, opts)
	if err != nil {
		return 0, err
	}

	// Enable IPC persistence for permanent children
	if spec.Restart == RestartPermanent {
		childProc, ok := s.kernel.GetProcess(pid)
		if ok {
			childProc.IPCPersist = true
			baseDir := s.kernel.resolveBaseDir(childProc)
			if baseDir != "" {
				queue, qok := s.kernel.msgQueues.Load(pid)
				if qok {
					_ = enablePersistence(queue, baseDir, childProc.UUID)
				}
			}
		}
	}

	s.kernel.emitEvent(s.proc, "SupervisorStartChild", map[string]any{
		"child_name":  spec.Name,
		"child_pid":   pid,
		"child_index": idx,
	}, pid, nil, 0)

	childProc, _ := s.kernel.GetProcess(pid)
	s.watch(idx, childProc)

	return pid, nil
}

// watch reports when a child exits or suspends itself. A pause by the user is
// neither: the watch goes on, also when the child is resumed as a new instance.
func (s *Supervisor) watch(idx int, proc *Process) {
	pid := proc.PID
	go func() {
		for {
			var exit ExitStatus
			select {
			case exit = <-proc.Done:
				if exit.Code == ExitSuspended && isUserPause(exit) {
					continue
				}
			case <-proc.TerminatedCh():
				exit = proc.ExitSnapshot()
			case <-proc.ReplacedCh():
				if !proc.hasEnded() {
					proc = proc.Replacement()
					continue
				}
				exit = proc.ExitSnapshot()
			case <-s.proc.TerminatedCh():
				return
			}
			select {
			case s.exitCh <- childExit{index: idx, pid: pid, now: proc.PID, exit: exit}:
			case <-s.proc.TerminatedCh():
			}
			return
		}
	}()
}

// stopChild performs two-phase shutdown of a single child process.
// Sends SIGTERM first, waits for grace period, then SIGKILL if still alive.
func (s *Supervisor) stopChild(idx int) {
	child := s.children[idx]
	if child == nil || !child.alive {
		return
	}
	child.alive = false

	childProc, ok := s.kernel.GetProcess(child.pid)
	if !ok {
		// Resumed as a new instance after a pause?
		if childProc, ok = s.kernel.GetProcessByUUID(child.uuid); !ok {
			return
		}
		child.pid = childProc.PID
	}

	attr := KillAttribution{Origin: types.KillOriginSupervisor, Requester: "supervisor:" + child.spec.Name}

	state := childProc.GetState()
	if state != types.StateZombie && state != types.StateDead {
		// Phase 1: Send SIGTERM for graceful shutdown
		_ = s.kernel.KillWithOrigin(child.pid, types.SIGTERM, attr)
	}

	// Wait for the process goroutine to finish (with grace period + buffer).
	gracePeriod := s.effectiveGracePeriod()
	done := make(chan struct{})
	go func() {
		childProc.wg.Wait()
		close(done)
	}()

	// Grace period + 2s buffer for cleanup after context cancellation
	timer := time.NewTimer(gracePeriod + 2*time.Second)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		// Grace period expired, force kill
		_ = s.kernel.KillWithOrigin(child.pid, types.SIGKILL, attr)
		// Brief wait for force kill to complete
		forceTimer := time.NewTimer(2 * time.Second)
		defer forceTimer.Stop()
		select {
		case <-done:
		case <-forceTimer.C:
		}
	}

	s.kernel.Reap(child.pid)
}

// effectiveGracePeriod returns the supervisor's grace period or the default.
func (s *Supervisor) effectiveGracePeriod() time.Duration {
	if s.spec.GracePeriod > 0 {
		return s.spec.GracePeriod
	}
	return DefaultGracePeriod
}

// childUUID returns the UUID of a child process by PID.
func (s *Supervisor) childUUID(pid types.PID) string {
	proc, ok := s.kernel.GetProcess(pid)
	if !ok {
		return ""
	}
	return proc.UUID
}

// shutdownAll stops all alive children in reverse startup order.
func (s *Supervisor) shutdownAll() {
	for i := range slices.Backward(s.children) {
		s.stopChild(i)
	}
}

// shutdownStarted rolls back children that were already started during Phase 1.
func (s *Supervisor) shutdownStarted(failedIdx int) {
	for i := failedIdx - 1; i >= 0; i-- {
		s.stopChild(i)
	}
}

// allDone returns true if no children are alive and none need restarting.
func (s *Supervisor) allDone() bool {
	for _, child := range s.children {
		if child != nil && child.alive {
			return false
		}
	}
	return true
}

// handleChildExit processes a child exit event.
// The pid parameter filters stale events from pre-restart monitor goroutines:
// after one_for_all/rest_for_one restart, old monitor goroutines may still send
// exit events with the same index but a different (old) pid.
func (s *Supervisor) handleChildExit(idx int, pid types.PID, exit ExitStatus) {
	child := s.children[idx]
	if child == nil || !child.alive {
		return
	}
	// Filter stale events: if the PID doesn't match the current child at this
	// index, this event came from a pre-restart monitor goroutine — ignore it.
	if child.pid != pid {
		return
	}

	// Story 73.3 / D4 — a quota-suspended child is NOT restarted: the
	// supervisor waits for the quota wake scanner to revive the SAME process
	// instead. Without this gate the monitor's Done receipt (notifySuspendDone
	// writes ExitSuspended) would route through shouldRestart — permanent
	// always, transient via exit.Code != 0 — restarting the child straight
	// into the same spent window: suspend → restart → suspend, burning
	// MaxRestarts until the WHOLE tree is killed (the thundering-herd the
	// epic's combination matrix flagged).
	//
	// The quota determination reads the EXIT EVENT (exit.Code/Reason are
	// stamped by suspendProcess at suspend time — authoritative, TOCTOU-free),
	// then dispatches on the LIVE state. Keying the determination on live
	// state alone is a race: the ExitSuspended event can queue in exitCh while
	// the monitor loop is busy with another child's restart cycle (one_for_all
	// stopChild is ~12s per child), and within that window the scanner or a
	// D12-sanctioned manual resume can wake this child. A live-state-only gate
	// would then miss, fall through to shouldRestart, and spawn a duplicate
	// beside the already-Running original (restartOneForOne's Reap is a no-op
	// on a Running process), whose terminal Done is never delivered (no
	// re-armed monitor) — a permanent Zombie.
	//
	// Live-state dispatch inside the quota branch:
	//   - Suspended (still) → the gate below: wait for the window wake.
	//   - Running → already woken in flight: re-arm the monitor, no restart.
	//   - Dead/Zombie/absent → a kill won the race: normal exit path below
	//     (the event-based determination is what makes this safe —
	//     killSuspendedProcess does NOT reliably clear SuspendReason, so the
	//     live reason alone would mislead).
	//
	// The gate fires on reason == quota_exhausted ONLY — the pre-existing
	// restart behaviour for context_full / budget_exhausted / loop_detected
	// stays verbatim (budget_exhausted restart = token budget reset is the
	// established permanent-worker semantic); zero regression surface.
	// Generalizing "never restart any suspend" would need its own
	// adjudication.
	if exit.Code == ExitSuspended && exit.Reason == "suspended: "+SuspendReasonQuotaExhausted {
		childProc, ok := s.kernel.GetProcess(pid)
		if !ok {
			// A detach-style manual resume (rnix resume <uuid>) replaced the
			// suspended placeholder with a NEW process object under the same
			// UUID. Adopt it instead of restarting a duplicate.
			if newProc, uok := s.kernel.GetProcessByUUID(child.uuid); uok &&
				newProc.GetState() == types.StateRunning {
				log.Printf("[kernel] supervisor pid=%d: child %q (old pid=%d) quota-suspend exit processed after detach-resume — adopting new pid=%d, re-arming monitor instead of restarting",
					s.proc.PID, child.spec.Name, child.pid, newProc.PID)
				child.pid = newProc.PID
				s.watch(idx, newProc)
				return
			}
		} else if state := childProc.GetState(); state == types.StateRunning ||
			state == types.StateSuspended && childProc.GetSuspendReason() != SuspendReasonQuotaExhausted {
			// Woken (scanner or in-place manual resume) while the event was
			// queued, and possibly paused since. Already running again — restarting would duplicate it.
			log.Printf("[kernel] supervisor pid=%d: child %q (pid=%d) quota-suspend exit processed after wake — child already Running, re-arming monitor instead of restarting",
				s.proc.PID, child.spec.Name, child.pid)
			s.watch(idx, childProc)
			return
		}
		if ok && childProc.GetState() == types.StateSuspended &&
			childProc.GetSuspendReason() == SuspendReasonQuotaExhausted {

			resumeAt := childProc.GetResumeAt()
			args := map[string]any{
				"child_name":  child.spec.Name,
				"child_pid":   child.pid,
				"child_index": idx,
			}
			if !resumeAt.IsZero() {
				args["resume_at"] = resumeAt.Format(time.RFC3339)
			}
			s.kernel.emitEvent(s.proc, "SupervisorChildSuspended", args, nil, nil, 0)
			log.Printf("[kernel] supervisor pid=%d: child %q (pid=%d) suspended for quota — waiting for window wake instead of restarting (resume_at=%s)",
				s.proc.PID, child.spec.Name, child.pid, formatResumeAt(resumeAt))

			// Re-arm the one-shot monitor goroutine: notifySuspendDone's Done was
			// consumed by this handleChildExit round and the original goroutine
			// has exited. The wake goes through resumeOneForSubtree (the SAME
			// process object), so the reasonStep restarted there writes its
			// terminal finishProcess Done to the SAME channel — the re-armed
			// goroutine delivers it to a second handleChildExit round, which sees
			// a Zombie/Dead state, fails the gate, and runs the normal
			// shouldRestart path. If the child hits quota again (window not truly
			// recovered) it re-enters this gate — a natural retry loop clocked by
			// the window, one LLM request per turn.
			//
			// alive stays true: allDone() keeps returning false, so the supervisor
			// neither completes nor escalates while the window is spent. No
			// restart, no reap.
			s.watch(idx, childProc)
			return
		}
		// Dead/Zombie/absent: the kill raced ahead of the event — fall
		// through to the normal exit path.
	}

	if exit.Code == ExitSuspended || exit.Code == ExitContextFull {
		if childProc := s.suspendedOrResumed(child); childProc != nil {
			if childProc.GetState() == types.StateRunning || !s.shouldRestart(child.spec, exit) {
				// Resumed while the event was queued, or never to be replaced:
				// it has not ended, so keep following it.
				child.pid = childProc.PID
				s.watch(idx, childProc)
				return
			}
			// A replacement is about to do the same work. Left suspended, the
			// old process could be resumed beside it. Its data stays on disk.
			_ = s.kernel.KillWithOrigin(childProc.PID, types.SIGTERM,
				KillAttribution{Origin: types.KillOriginSupervisor, Requester: "supervisor:" + child.spec.Name})
		}
	}

	child.alive = false

	s.kernel.emitEvent(s.proc, "SupervisorChildExit", map[string]any{
		"child_name":  child.spec.Name,
		"child_pid":   child.pid,
		"child_index": idx,
		"exit_code":   exit.Code,
		"exit_reason": exit.Reason,
	}, nil, exit.Err, 0)

	if !s.shouldRestart(child.spec, exit) {
		s.kernel.Reap(child.pid)
		return
	}

	s.recordRestart()
	if s.exceedsRestartLimit() {
		s.kernel.emitEvent(s.proc, "SupervisorShutdown", map[string]any{
			"reason":       "max_restarts_exceeded",
			"max_restarts": s.spec.MaxRestarts,
			"max_window":   s.spec.MaxWindow.String(),
		}, nil, nil, 0)

		// Story 22.4: attempt capability migration before shutdown
		if s.immuneDaemon != nil && child.spec.Agent != nil {
			agentName := child.spec.Agent.Manifest.Name
			result := s.immuneDaemon.AttemptMigration(child.pid, agentName, child.spec.Intent, nil)
			if result != nil && result.Success {
				// Reap the failed child before returning
				s.kernel.Reap(child.pid)
				s.kernel.emitEvent(s.proc, "SupervisorMigration", map[string]any{
					"original_pid":   child.pid,
					"original_agent": agentName,
					"target_agent":   result.TargetAgent,
					"new_pid":        result.NewPID,
					"similarity":     result.Similarity,
					"duration_ms":    result.DurationMs,
				}, result.NewPID, nil, 0)
				// Migration succeeded — don't shutdown all, the migrated process continues
				return
			}
		}

		s.shutdownAll()
		s.kernel.finishProcess(s.proc, ExitStatus{
			Code:   1,
			Reason: "max_restarts_exceeded",
			Err: fmt.Errorf("supervisor restart limit exceeded: %d restarts in %s",
				s.spec.MaxRestarts, s.spec.MaxWindow),
		})
		return
	}

	s.kernel.emitEvent(s.proc, "SupervisorRestart", map[string]any{
		"strategy":      string(s.spec.Strategy),
		"child_name":    child.spec.Name,
		"child_index":   idx,
		"restart_count": len(s.restartTimes),
		"delay_ms":      s.restartDelay().Milliseconds(),
	}, nil, nil, 0)

	s.pendingRestart = idx
	s.restartPending()
}

// restartBackoffBase and restartBackoffMax bound the pause before a restart.
var (
	restartBackoffBase = time.Second
	restartBackoffMax  = 30 * time.Second
)

// restartDelay is how long to wait before the restart that was recorded last:
// nothing for the first one in the window, then doubling. All the waits of a
// window together take at most half of it, so that a child that keeps failing
// still reaches MaxRestarts.
func (s *Supervisor) restartDelay() time.Duration {
	n := len(s.restartTimes)
	if n <= 1 {
		return 0
	}
	limit := min(restartBackoffMax, s.spec.MaxWindow/time.Duration(2*s.spec.MaxRestarts))
	delay := restartBackoffBase
	for range n - 2 {
		if delay >= limit {
			break
		}
		delay *= 2
	}
	return min(delay, limit)
}

// restartPending waits for the backoff and restarts the child pendingRestart
// points to. It returns false if the supervisor ended or was paused meanwhile;
// after a pause the restart is still pending, and monitor picks it up.
func (s *Supervisor) restartPending() bool {
	if delay := s.restartDelay(); delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-s.proc.ctx.Done():
		}
	}
	if s.proc.ctx.Err() != nil {
		if s.proc.IsSuspendRequested() {
			return false
		}
		s.pendingRestart = -1
		s.shutdownAll()
		s.kernel.finishProcess(s.proc, ExitStatus{Code: 0, Reason: "supervisor cancelled"})
		return false
	}
	idx := s.pendingRestart
	s.pendingRestart = -1

	var err error
	switch s.spec.Strategy {
	case OneForOne:
		err = s.restartOneForOne(idx)
	case OneForAll:
		err = s.restartOneForAll(idx)
	case RestForOne:
		err = s.restartRestForOne(idx)
	}

	if err != nil {
		// Nobody would watch the other children once the supervisor is gone.
		s.shutdownAll()
		s.kernel.finishProcess(s.proc, ExitStatus{
			Code:   1,
			Reason: fmt.Sprintf("restart failed: %v", err),
			Err:    err,
		})
		return false
	}
	return true
}

// suspendedOrResumed returns the child's live process if it is suspended, or
// running again after a suspension; nil if it has ended.
func (s *Supervisor) suspendedOrResumed(child *supervisedChild) *Process {
	proc, ok := s.kernel.GetProcess(child.pid)
	if !ok {
		if proc, ok = s.kernel.GetProcessByUUID(child.uuid); !ok {
			return nil
		}
	}
	if st := proc.GetState(); st != types.StateRunning && st != types.StateSuspended {
		return nil
	}
	return proc
}

// shouldRestart determines if a child should be restarted based on its restart policy.
func (s *Supervisor) shouldRestart(spec ChildSpec, exit ExitStatus) bool {
	switch spec.Restart {
	case RestartPermanent:
		return true
	case RestartTransient:
		return exit.Code != 0
	case RestartTemporary:
		return false
	default:
		return true
	}
}

// restartOneForOne restarts only the crashed child.
func (s *Supervisor) restartOneForOne(idx int) error {
	child := s.children[idx]
	oldUUID := child.uuid
	s.kernel.Reap(child.pid)

	pid, err := s.startChild(idx, child.spec)
	if err != nil {
		return err
	}
	s.children[idx] = &supervisedChild{
		spec:  child.spec,
		pid:   pid,
		uuid:  s.childUUID(pid),
		index: idx,
		alive: true,
	}

	s.recoverMessages(pid, oldUUID, child.spec)
	return nil
}

// restartOneForAll stops all children in reverse order, then restarts all.
func (s *Supervisor) restartOneForAll(crashedIdx int) error {
	// Save old UUIDs for message recovery
	oldUUIDs := make([]string, len(s.children))
	for i, child := range s.children {
		oldUUIDs[i] = child.uuid
	}

	// Stop all alive children in reverse order (crashed one is already dead)
	for i := range slices.Backward(s.children) {
		if i != crashedIdx {
			s.stopChild(i)
		}
	}
	// Reap the crashed child
	s.kernel.Reap(s.children[crashedIdx].pid)

	// Restart all children in order
	for i, child := range s.children {
		pid, err := s.startChild(i, child.spec)
		if err != nil {
			s.shutdownStarted(i)
			return err
		}
		s.children[i] = &supervisedChild{
			spec:  child.spec,
			pid:   pid,
			uuid:  s.childUUID(pid),
			index: i,
			alive: true,
		}
		s.recoverMessages(pid, oldUUIDs[i], child.spec)
	}
	return nil
}

// restartRestForOne stops children after the crashed one in reverse order,
// then restarts the crashed one and all subsequent children.
func (s *Supervisor) restartRestForOne(crashedIdx int) error {
	// Save old UUIDs for message recovery
	oldUUIDs := make([]string, len(s.children))
	for i := crashedIdx; i < len(s.children); i++ {
		oldUUIDs[i] = s.children[i].uuid
	}

	// Stop children after crashedIdx in reverse order
	for i := len(s.children) - 1; i > crashedIdx; i-- {
		s.stopChild(i)
	}
	// Reap the crashed child
	s.kernel.Reap(s.children[crashedIdx].pid)

	// Restart crashedIdx and all subsequent children
	for i := crashedIdx; i < len(s.children); i++ {
		child := s.children[i]
		pid, err := s.startChild(i, child.spec)
		if err != nil {
			s.shutdownStarted(i)
			return err
		}
		s.children[i] = &supervisedChild{
			spec:  child.spec,
			pid:   pid,
			uuid:  s.childUUID(pid),
			index: i,
			alive: true,
		}
		s.recoverMessages(pid, oldUUIDs[i], child.spec)
	}
	return nil
}

// recoverMessages loads persisted IPC messages from a previous incarnation of a
// permanent child and injects them into the new child's queue.
func (s *Supervisor) recoverMessages(newPID types.PID, oldUUID string, spec ChildSpec) {
	if spec.Restart != RestartPermanent || oldUUID == "" {
		return
	}
	newProc, ok := s.kernel.GetProcess(newPID)
	if !ok {
		return
	}
	baseDir := s.kernel.resolveBaseDir(newProc)
	if baseDir == "" {
		return
	}

	msgs, err := loadPersistedMessages(baseDir, oldUUID)
	if err != nil || len(msgs) == 0 {
		return
	}

	queue, qok := s.kernel.msgQueues.Load(newPID)
	if !qok {
		return
	}
	for _, m := range msgs {
		m.ToPID = newPID
		_ = queue.enqueue(m)
	}
	_ = removePersistedMessages(baseDir, oldUUID)
}

// recordRestart appends the current time to the restart history.
func (s *Supervisor) recordRestart() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.restartTimes = append(s.restartTimes, time.Now())
}

// exceedsRestartLimit checks if the number of restarts within the sliding window
// exceeds MaxRestarts. Prunes expired entries to prevent unbounded growth.
func (s *Supervisor) exceedsRestartLimit() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	cutoff := time.Now().Add(-s.spec.MaxWindow)
	valid := s.restartTimes[:0]
	for _, t := range s.restartTimes {
		if t.After(cutoff) {
			valid = append(valid, t)
		}
	}
	s.restartTimes = valid
	return len(valid) > s.spec.MaxRestarts
}
