package kernel

import (
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

func setRestartBackoff(t *testing.T, base time.Duration) {
	t.Helper()
	prev := restartBackoffBase
	restartBackoffBase = base
	t.Cleanup(func() { restartBackoffBase = prev })
}

func TestSupervisor_RestartDelay(t *testing.T) {
	delays := func(maxRestarts int, window time.Duration, n int) (out []time.Duration) {
		s := &Supervisor{spec: SupervisorSpec{MaxRestarts: maxRestarts, MaxWindow: window}}
		for range n {
			s.recordRestart()
			out = append(out, s.restartDelay())
		}
		return out
	}
	s := time.Second
	if got, want := delays(10, time.Hour, 8), []time.Duration{0, s, 2 * s, 4 * s, 8 * s, 16 * s, 30 * s, 30 * s}; !slices.Equal(got, want) {
		t.Errorf("delays = %v, want %v", got, want)
	}
	// Waiting must not empty the window, or MaxRestarts is never reached.
	if got, want := delays(5, 10*s, 5), []time.Duration{0, s, s, s, s}; !slices.Equal(got, want) {
		t.Errorf("delays in a short window = %v, want %v", got, want)
	}
}

func crashingChildren(t *testing.T) (*KernelImpl, *atomic.Int32) {
	t.Helper()
	var starts atomic.Int32
	return newPerOpenTestKernel(t, func() vfs.VFSFile {
		starts.Add(1)
		return &alwaysCrashFile{}
	}), &starts
}

func TestSupervisor_BacksOffAndAllowsMaxRestarts(t *testing.T) {
	setRestartBackoff(t, 50*time.Millisecond)
	k, starts := crashingChildren(t)
	begin := time.Now()
	pid, err := k.SpawnSupervisor(SupervisorSpec{
		Strategy: OneForOne, MaxRestarts: 3, MaxWindow: time.Minute,
		Children: []ChildSpec{{Name: "c", Intent: "c", Restart: RestartPermanent}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if exit := waitSupervisor(k, pid); exit.Reason != "max_restarts_exceeded" {
		t.Fatalf("exit = %+v", exit)
	}
	if n := starts.Load(); n != 4 {
		t.Errorf("child was started %d times, want 1 start and 3 restarts", n)
	}
	if took := time.Since(begin); took < 150*time.Millisecond {
		t.Errorf("took %v, want pauses of 50ms and 100ms", took)
	}
}

func TestSupervisor_PauseDuringBackoffKeepsTheRestart(t *testing.T) {
	setRestartBackoff(t, 300*time.Millisecond)
	k, starts := crashingChildren(t)
	pid, err := k.SpawnSupervisor(SupervisorSpec{
		Strategy: OneForOne, MaxRestarts: 2, MaxWindow: time.Minute,
		Children: []ChildSpec{{Name: "c", Intent: "c", Restart: RestartPermanent}},
	})
	if err != nil {
		t.Fatal(err)
	}
	sup, _ := k.GetProcess(pid)
	pollUntil(t, "the first restart", func() bool { return starts.Load() == 2 })
	time.Sleep(50 * time.Millisecond) // its crash is handled; the next restart waits
	if _, err := k.SignalTree(pid, types.SIGPAUSE); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if n := starts.Load(); n != 2 {
		t.Fatalf("a paused supervisor restarted its child (%d starts)", n)
	}
	if st := sup.GetState(); st != types.StateSuspended {
		t.Fatalf("supervisor state = %v, want suspended", st)
	}
	if _, err := k.SignalTree(pid, types.SIGRESUME); err != nil {
		t.Fatal(err)
	}
	if exit := waitSupervisor(k, pid); exit.Reason != "max_restarts_exceeded" || starts.Load() != 3 {
		t.Errorf("exit = %+v after %d starts, want the pending restart to be made up for", exit, starts.Load())
	}
}

func TestSupervisor_KillDuringBackoffEndsAtOnce(t *testing.T) {
	setRestartBackoff(t, 20*time.Second)
	k, starts := crashingChildren(t)
	pid, err := k.SpawnSupervisor(SupervisorSpec{
		Strategy: OneForOne, MaxRestarts: 2, MaxWindow: time.Hour,
		Children: []ChildSpec{{Name: "c", Intent: "c", Restart: RestartPermanent}},
	})
	if err != nil {
		t.Fatal(err)
	}
	pollUntil(t, "the first restart", func() bool { return starts.Load() == 2 })
	time.Sleep(50 * time.Millisecond)
	if err := k.Kill(pid, types.SIGTERM); err != nil {
		t.Fatal(err)
	}
	sup, _ := k.GetProcess(pid)
	select {
	case <-sup.TerminatedCh():
	case <-time.After(5 * time.Second):
		t.Fatal("supervisor still waits for its backoff")
	}
}
