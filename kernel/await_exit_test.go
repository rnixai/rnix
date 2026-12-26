package kernel

import (
	gocontext "context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

type exitResult struct {
	proc *Process
	exit ExitStatus
}

func awaitAsync(p *Process, stopOnSuspend bool) <-chan exitResult {
	ch := make(chan exitResult, 1)
	go func() {
		proc, exit, _ := AwaitExit(gocontext.Background(), p, stopOnSuspend)
		ch <- exitResult{proc, exit}
	}()
	return ch
}

func receive(t *testing.T, ch <-chan exitResult) exitResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("waiter was not woken")
		return exitResult{}
	}
}

func eventuallyTrue(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
	}
}

func TestAwaitExit_AllWaitersSurviveAPause(t *testing.T) {
	for _, how := range []string{"in place", "rnix resume"} {
		t.Run(how, func(t *testing.T) {
			e := newFidelityEnv(t, func(n int, _ llmRequest) []byte {
				if n == 1 {
					return nil
				}
				return makeLLMResponse("done", 1)
			})
			k := e.kernel(t)
			p := e.spawn(t, k, "work", nil, SpawnOpts{})
			e.llm.waitParked(t)

			waiters := []<-chan exitResult{awaitAsync(p, true), awaitAsync(p, true), awaitAsync(p, false)}
			if _, err := k.SuspendSubtree(p.PID); err != nil {
				t.Fatal(err)
			}
			time.Sleep(100 * time.Millisecond)
			for i, w := range waiters {
				select {
				case r := <-w:
					t.Fatalf("waiter %d returned %+v while the process was only paused", i, r.exit)
				default:
				}
			}
			if how == "in place" {
				if _, _, err := k.ResumeSubtree(p.PID); err != nil {
					t.Fatal(err)
				}
			} else if _, err := k.ResumeWithOpts(p.UUID, ResumeOpts{}); err != nil {
				t.Fatal(err)
			}
			for i, w := range waiters {
				if r := receive(t, w); r.exit.Code != 0 || r.exit.Result != "done" || r.proc.UUID != p.UUID {
					t.Errorf("waiter %d got %+v", i, r.exit)
				}
			}
		})
	}
}

func TestWait_LeavesSelfSuspendedProcessResumable(t *testing.T) {
	e := newFidelityEnv(t, func(n int, _ llmRequest) []byte { return makeToolCallResponse("/dev/echo", map[string]any{"n": n}, 500) })
	k := e.kernel(t)
	p := e.spawn(t, k, "work", nil, SpawnOpts{MaxTokens: 100})

	for i := range 2 { // the notification must not be used up by the first waiter
		ch := make(chan ExitStatus, 1)
		go func() { exit, _ := k.Wait(p.PID); ch <- exit }()
		select {
		case exit := <-ch:
			if exit.Code != ExitSuspended {
				t.Errorf("wait %d: exit = %+v, want code %d", i, exit, ExitSuspended)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("wait %d did not return for a self-suspended process", i)
		}
	}
	waitSuspendSettled(p)
	if s := p.GetState(); s != types.StateSuspended {
		t.Fatalf("state = %s, want suspended", s)
	}
	if _, err := k.ResumeWithOpts(p.UUID, ResumeOpts{}); err != nil {
		t.Errorf("not resumable after Wait: %v", err)
	}
}

func TestReaper_ReleasesUnclaimedProcesses(t *testing.T) {
	k := NewKernel(nil, nil, nil)
	t.Cleanup(k.Shutdown)
	start := func(ppid types.PID) *Process {
		p := NewProcess(ppid, "x", nil)
		if err := p.Start(); err != nil {
			t.Fatal(err)
		}
		k.AddProcess(p)
		return p
	}
	parent := start(0)
	orphan, child := start(0), start(parent.PID)
	_ = orphan.Terminate(ExitStatus{})
	_ = child.Terminate(ExitStatus{})

	k.reapUnclaimed(time.Hour)
	time.Sleep(50 * time.Millisecond)
	if s := orphan.GetState(); s != types.StateZombie {
		t.Fatalf("released before its time: %s", s)
	}
	k.reapUnclaimed(0)
	eventuallyTrue(t, "the unclaimed process to be released", func() bool { return orphan.GetState() == types.StateDead })
	if s := child.GetState(); s != types.StateZombie {
		t.Errorf("child of a live parent was taken from it: %s", s)
	}
	_ = parent.Terminate(ExitStatus{})
	k.reapUnclaimed(0)
	eventuallyTrue(t, "the child to be released with its parent", func() bool { return child.GetState() == types.StateDead })
}

func TestKillSuspended_ReleasesEverything(t *testing.T) {
	e := newFidelityEnv(t, func(int, llmRequest) []byte { return nil })
	k := e.kernel(t)
	transports := map[string]*mockMCPTransport{"srv": {}}
	mgr := vfs.NewMountManager(k.vfs.DeviceRegistry(), newMockTransportFactory(transports))
	k.SetMountManager(mgr)
	const path = "/mnt/mcp/srv"
	if err := mgr.Mount(path, makeMCPConfig("srv", "", "")); err != nil {
		t.Fatal(err)
	}
	p := e.spawn(t, k, "work", nil, SpawnOpts{})
	e.llm.waitParked(t)
	p.mu.Lock()
	p.MCPMounts = []string{path}
	p.mu.Unlock()
	if _, err := k.SuspendSubtree(p.PID); err != nil {
		t.Fatal(err)
	}
	if err := k.Kill(p.PID, types.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if _, _, closed := transports["srv"].snapshot(); !closed {
		t.Error("the MCP server keeps running")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.rawWriter != nil {
		t.Error("raw.jsonl is still open")
	}
	if p.SuspendReason != "" {
		t.Errorf("a dead process has suspend reason %q", p.SuspendReason)
	}
	info, ok := func() (vfs.ProcInfo, bool) {
		h, err := loadProcHistory(e.base, 10)
		if err != nil {
			return vfs.ProcInfo{}, false
		}
		i := h.FindByUUID(p.UUID)
		if i == nil {
			return vfs.ProcInfo{}, false
		}
		return *i, true
	}()
	if !ok || info.State != types.StateDead || info.SuspendReason != "" {
		t.Errorf("saved record = %+v (found %v)", info, ok)
	}
}

// The anomaly is detected on the reasoning goroutine of the very process that
// gets suspended, and a suspension waits for that goroutine.
func TestImmuneEnforce_DoesNotDeadlock(t *testing.T) {
	e := newFidelityEnv(t, func(n int, _ llmRequest) []byte { return echoCall(n) })
	k := e.kernel(t)
	cfg := DefaultImmuneConfig()
	cfg.WarnOnly = false
	d := NewImmuneDaemon(NewImmuneStore(t.TempDir()), cfg)
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Stop() })
	k.SetImmuneDaemon(d)
	d.SetSuspendFunc(func(pid types.PID) error { return k.Kill(pid, types.SIGPAUSE) })
	scope := config.ProjectDataID(e.project.ProjectDir)
	d.mu.Lock()
	d.profiles[immuneScopedKey(scope, "auditor")] = &NormalProfile{
		AgentTemplate: "auditor", SampleCount: 10,
		SyscallMean:   map[string]float64{"ReasonStep": 1, "Open": 1, "Write": 1},
		SyscallStdDev: map[string]float64{},
	}
	d.mu.Unlock()

	p := e.spawn(t, k, "work", fidelityAgent(), SpawnOpts{})
	eventuallyTrue(t, "the process to be suspended", func() bool { return p.GetState() == types.StateSuspended })
	waitImmuneSuspend(d, p.PID)
}

func TestGdbPause_EndsWithKillAndDetach(t *testing.T) {
	newPaused := func(t *testing.T) (*fidelityEnv, *KernelImpl, *Process) {
		var release atomic.Bool
		e := newFidelityEnv(t, func(n int, _ llmRequest) []byte {
			if release.Load() {
				return makeLLMResponse("done", 1)
			}
			time.Sleep(time.Millisecond)
			return echoCall(n)
		})
		k := e.kernel(t)
		p := e.spawn(t, k, "work", nil, SpawnOpts{MaxTurns: 100000})
		p.SetStepMode(StepReasoning)
		eventuallyTrue(t, "the debugger stop", p.IsGdbPaused)
		release.Store(true)
		return e, k, p
	}
	t.Run("kill", func(t *testing.T) {
		_, k, p := newPaused(t)
		if err := k.Kill(p.PID, types.SIGTERM); err != nil {
			t.Fatal(err)
		}
		waitEnded(t, p)
	})
	t.Run("pause", func(t *testing.T) {
		_, k, p := newPaused(t)
		if _, err := k.SuspendSubtree(p.PID); err != nil {
			t.Fatal(err)
		}
		if s := p.GetState(); s != types.StateSuspended {
			t.Errorf("state = %s, want suspended", s)
		}
	})
	t.Run("detach", func(t *testing.T) {
		_, _, p := newPaused(t)
		p.EndGdbSession()
		if exit := waitEnded(t, p); exit.Code != 0 {
			t.Errorf("exit = %+v", exit)
		}
	})
}

func TestSupervisor_Strategy(t *testing.T) {
	e := newFidelityEnv(t, func(int, llmRequest) []byte { return nil })
	k := e.kernel(t)
	children := []ChildSpec{{Name: "a", Intent: "x"}}
	if _, err := k.SpawnSupervisor(SupervisorSpec{Strategy: "one-for-one", Children: children}); err == nil {
		t.Error("an unknown strategy was accepted; failed children would never restart")
	}
	pid, err := k.SpawnSupervisor(SupervisorSpec{Children: children})
	if err != nil {
		t.Fatalf("default strategy: %v", err)
	}
	e.llm.waitParked(t)
	sup, _ := k.GetProcess(pid)
	for _, c := range sup.GetChildren() {
		_ = k.Kill(c, types.SIGKILL)
	}
	e.llm.waitParked(t) // the replacement's first request
}

func TestSpawn_RejectsEndedParent(t *testing.T) {
	e := newFidelityEnv(t, func(int, llmRequest) []byte { return makeLLMResponse("done", 1) })
	k := e.kernel(t)
	p := e.spawn(t, k, "parent", nil, SpawnOpts{})
	waitEnded(t, p)
	if _, err := k.Spawn("child", nil, SpawnOpts{ParentPID: p.PID, ProjectConfig: e.project}); err == nil {
		t.Error("spawned a child under a process that has ended")
	}
}

func TestScriptRunner_ResumeAndRestart(t *testing.T) {
	e := newFidelityEnv(t, func(int, llmRequest) []byte { return nil })
	k := e.kernel(t)
	p := e.spawn(t, k, "run: a.ash", nil, SpawnOpts{SkipReasonLoop: true})
	if _, err := k.SuspendSubtree(p.PID); err != nil {
		t.Fatal(err)
	}
	if _, err := k.ResumeWithOpts(p.UUID, ResumeOpts{Fork: true}); err == nil {
		t.Error("a script cannot be forked")
	}
	res, err := k.ResumeWithOpts(p.UUID, ResumeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if res.PID != p.PID || p.GetState() != types.StateRunning || p.IsCancelled() {
		t.Errorf("resumed as pid %d, state %s, cancelled %v; want pid %d running", res.PID, p.GetState(), p.IsCancelled(), p.PID)
	}

	if _, err := k.SuspendSubtree(p.PID); err != nil {
		t.Fatal(err)
	}
	k = e.restart(t, k)
	if q, ok := k.GetProcessByUUID(p.UUID); ok {
		t.Errorf("a script that cannot continue came back as %s", q.GetState())
	}
	h, err := loadProcHistory(e.base, 10)
	if err != nil {
		t.Fatal(err)
	}
	if i := h.FindByUUID(p.UUID); i == nil || i.State != types.StateDead || i.ExitReason != "interrupted" {
		t.Errorf("history record: found %v, want dead/interrupted", i != nil)
	}
}
