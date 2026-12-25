package ipc

import (
	"context"
	"testing"
	"time"

	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/kernel"
)

// After a pause and a resume the watcher must follow the new context, or a kill
// no longer reaches the script.
func TestCancelWatcher_KillAfterResume(t *testing.T) {
	k, proc := newSkipReasonLoopProcForATDD45_3(t)
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	done := make(chan struct{})
	defer close(done)
	go runCancelWatcher(done, ctx, proc, cancel)

	for range 3 {
		if _, err := k.SuspendSubtree(proc.PID); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
		if _, _, err := k.ResumeSubtree(proc.PID); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
		if ctx.Err() != nil {
			t.Fatal("a pause ended the script")
		}
	}
	proc.Cancel()
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a kill after a resume does not reach the script")
	}
}

func TestSpawnStream_StaysOpenAcrossPause(t *testing.T) {
	driver := newKillableDriver(false)
	sock, kern, _, _ := setupInterruptE2E(t, driver)
	c := dialClient(t, sock)
	type result struct {
		pp  *ProgressPayload
		err error
	}
	ended := make(chan result, 1)
	go func() {
		_, pp, err := c.SpawnAndWatch(SpawnRequest{Intent: "x"}, func(StreamEvent) {})
		ended <- result{pp, err}
	}()
	var proc *kernel.Process
	for deadline := time.Now().Add(10 * time.Second); proc == nil; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("process did not start")
		}
		if ps := kern.ListProcesses(); len(ps) > 0 {
			proc = ps[0]
		}
	}
	if _, err := kern.SuspendSubtree(proc.PID); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-ended:
		t.Fatalf("the client was told the process ended (%+v, %v), but it is only paused", r.pp, r.err)
	case <-time.After(300 * time.Millisecond):
	}
	killAndWait(t, sock, proc.PID)
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the client was not told that the process ended")
	}
}

func TestGdbDisconnect_LetsProcessRunOn(t *testing.T) {
	k, sock := func() (*kernel.KernelImpl, string) {
		sock, kern, _, _ := setupInterruptE2E(t, newKillableDriver(false))
		return kern, sock
	}()
	pid, err := k.Spawn("x", nil, kernel.SpawnOpts{ProjectConfig: kernel.TestProjectConfig()})
	if err != nil {
		t.Fatal(err)
	}
	proc, _ := k.GetProcess(pid)
	for deadline := time.Now().Add(5 * time.Second); proc.GetState() != types.StateRunning; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("process did not start")
		}
	}
	g := dialClient(t, sock)
	if _, err := g.AttachGdb(pid, func(GdbEvent) {}); err != nil {
		t.Fatal(err)
	}
	proc.SetStepMode(kernel.StepReasoning)
	stopped := make(chan struct{})
	go func() { defer close(stopped); proc.GdbPause("test", nil) }()
	for deadline := time.Now().Add(5 * time.Second); !proc.IsGdbPaused(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("not stopped")
		}
	}
	g.Close() // the terminal is gone, without a detach
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the process stays stopped after its debugger went away")
	}
	if proc.GetStepMode() != kernel.StepNone {
		t.Error("the step mode outlived the debugger")
	}
}
