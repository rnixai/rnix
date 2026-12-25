package kernel

import (
	gocontext "context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

// supervised starts a supervisor whose children work until finish is set.
func supervised(t *testing.T, spec SupervisorSpec) (k *KernelImpl, sup *Process, finish *atomic.Bool) {
	t.Helper()
	finish = new(atomic.Bool)
	dir := t.TempDir() // before the kernel, so that it is removed after the shutdown
	k = kernelWithDevices(t, map[string]vfs.VFSFileFactory{
		"/dev/llm/claude": func(string, vfs.OpenFlag, string) (vfs.VFSFile, error) {
			return &funcLLMFile{mockLLMFile: mockLLMFile{readData: makeLLMResponse("done", 1)}, write: func(ctx gocontext.Context, _ []byte) error {
				for !finish.Load() {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(5 * time.Millisecond):
					}
				}
				return nil
			}}, nil
		},
	})
	k.SetDataDir(dir)
	pid, err := k.SpawnSupervisor(spec)
	if err != nil {
		t.Fatal(err)
	}
	sup, _ = k.GetProcess(pid)
	awaitCond(t, "the children to run", func() bool { return len(childrenIn(k, pid, types.StateRunning)) == len(spec.Children) })
	return k, sup, finish
}

func awaitCond(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// childrenIn returns the UUIDs of the supervisor's processes in a state.
func childrenIn(k *KernelImpl, sup types.PID, state types.ProcessState) (uuids []string) {
	k.procTable.Range(func(_ types.PID, p *Process) bool {
		if p.PPID == sup && p.GetState() == state {
			uuids = append(uuids, p.UUID)
		}
		return true
	})
	slices.Sort(uuids)
	return uuids
}

func pidOf(t *testing.T, k *KernelImpl, uuid string) types.PID {
	t.Helper()
	p, ok := k.GetProcessByUUID(uuid)
	if !ok {
		t.Fatalf("process %s is gone", uuid)
	}
	return p.PID
}

// A paused child is neither restarted nor given up, whichever way it is paused
// and resumed, and the supervisor still sees how it ends.
func TestSupervisor_PausedChildIsNotRestarted(t *testing.T) {
	pauses := map[string]func(*KernelImpl, types.PID) error{
		"pause":   func(k *KernelImpl, pid types.PID) error { _, err := k.SuspendSubtree(pid); return err },
		"suspend": func(k *KernelImpl, pid types.PID) error { return k.Suspend(pid) },
	}
	resumes := map[string]func(*KernelImpl, string, types.PID) error{
		"in place":     func(k *KernelImpl, _ string, pid types.PID) error { _, _, err := k.ResumeSubtree(pid); return err },
		"new instance": func(k *KernelImpl, uuid string, _ types.PID) error { _, err := k.Resume(uuid); return err },
	}
	for _, restart := range []ChildRestart{RestartPermanent, RestartTransient, RestartTemporary} {
		for pauseName, pause := range pauses {
			for resumeName, resume := range resumes {
				t.Run(string(restart)+"/"+pauseName+"/"+resumeName, func(t *testing.T) {
					k, sup, finish := supervised(t, SupervisorSpec{Children: []ChildSpec{{Name: "a", Intent: "work", Restart: restart}}})
					uuid := childrenIn(k, sup.PID, types.StateRunning)[0]
					for range 2 {
						if err := pause(k, pidOf(t, k, uuid)); err != nil {
							t.Fatal(err)
						}
						time.Sleep(100 * time.Millisecond)
						if got := childrenIn(k, sup.PID, types.StateRunning); len(got) != 0 {
							t.Fatalf("%d other processes run while the child is paused", len(got))
						}
						if s := sup.GetState(); s != types.StateRunning {
							t.Fatalf("supervisor is %s while the child is paused", s)
						}
						if err := resume(k, uuid, pidOf(t, k, uuid)); err != nil {
							t.Fatal(err)
						}
						awaitCond(t, "the child to run again", func() bool {
							return slices.Equal(childrenIn(k, sup.PID, types.StateRunning), []string{uuid})
						})
					}
					if restart == RestartPermanent { // its end is noticed: a new one starts
						if err := k.Kill(pidOf(t, k, uuid), types.SIGKILL); err != nil {
							t.Fatal(err)
						}
						awaitCond(t, "a restart after the kill", func() bool {
							got := childrenIn(k, sup.PID, types.StateRunning)
							return len(got) == 1 && got[0] != uuid
						})
						return
					}
					finish.Store(true)
					if exit := waitExit(t, k, sup.PID); exit.Reason != "all children completed" {
						t.Errorf("supervisor exit = %+v", exit)
					}
				})
			}
		}
	}
}

// Pausing a supervisor pauses its tree instead of ending it.
func TestSupervisor_PauseAndResume(t *testing.T) {
	resumes := map[string]func(*KernelImpl, *Process) error{
		"subtree": func(k *KernelImpl, sup *Process) error { _, _, err := k.ResumeSubtree(sup.PID); return err },
		"by uuid": func(k *KernelImpl, sup *Process) error { _, err := k.Resume(sup.UUID); return err },
	}
	for name, resume := range resumes {
		t.Run(name, func(t *testing.T) {
			k, sup, _ := supervised(t, SupervisorSpec{Children: []ChildSpec{{Name: "a", Intent: "a"}, {Name: "b", Intent: "b"}}})
			uuids := childrenIn(k, sup.PID, types.StateRunning)
			for range 2 {
				if n, err := k.SuspendSubtree(sup.PID); err != nil || n != 3 {
					t.Fatalf("paused %d processes, %v; want 3", n, err)
				}
				time.Sleep(50 * time.Millisecond)
				if s := sup.GetState(); s != types.StateSuspended {
					t.Fatalf("supervisor is %s, want suspended", s)
				}
				if got := childrenIn(k, sup.PID, types.StateSuspended); !slices.Equal(got, uuids) {
					t.Fatalf("paused children %v, want %v", got, uuids)
				}
				if err := resume(k, sup); err != nil {
					t.Fatal(err)
				}
				awaitCond(t, "the tree to run again", func() bool {
					return sup.GetState() == types.StateRunning && slices.Equal(childrenIn(k, sup.PID, types.StateRunning), uuids)
				})
			}
			// It supervises again.
			if err := k.Kill(pidOf(t, k, uuids[0]), types.SIGKILL); err != nil {
				t.Fatal(err)
			}
			awaitCond(t, "a restart after the kill", func() bool {
				got := childrenIn(k, sup.PID, types.StateRunning)
				return len(got) == 2 && !slices.Contains(got, uuids[0]) && slices.Contains(got, uuids[1])
			})
		})
	}
}

// Killing a paused supervisor, or stopping the daemon, leaves no children that
// would run next to the tree the next daemon starts.
func TestSupervisor_EndsItsChildrenWhilePaused(t *testing.T) {
	for _, paused := range []string{"supervisor", "child", "nothing"} {
		for _, end := range []string{"kill", "shutdown"} {
			t.Run(paused+"/"+end, func(t *testing.T) {
				k, sup, _ := supervised(t, SupervisorSpec{Children: []ChildSpec{{Name: "a", Intent: "a"}, {Name: "b", Intent: "b"}}})
				uuids := childrenIn(k, sup.PID, types.StateRunning)
				var err error
				switch paused {
				case "supervisor":
					_, err = k.SuspendSubtree(sup.PID)
				case "child":
					_, err = k.SuspendSubtree(pidOf(t, k, uuids[0]))
				}
				if err != nil {
					t.Fatal(err)
				}
				start := time.Now()
				if end == "kill" {
					if err := k.Kill(sup.PID, types.SIGTERM); err != nil {
						t.Fatal(err)
					}
				} else {
					k.Shutdown()
				}
				awaitCond(t, "the tree to end", func() bool {
					return sup.hasEnded() && len(childrenIn(k, sup.PID, types.StateRunning))+len(childrenIn(k, sup.PID, types.StateSuspended)) == 0
				})
				if d := time.Since(start); d > 10*time.Second {
					t.Errorf("took %v", d)
				}
				infos, err := loadAllProcInfos(config.GlobalDataDir(k.dataDir))
				if err != nil {
					t.Fatal(err)
				}
				saved := 0
				for _, info := range infos {
					if !slices.Contains(uuids, info.UUID) {
						continue
					}
					saved++
					if info.State == types.StateSuspended || strings.Contains(info.ExitReason, "daemon_shutdown") {
						t.Errorf("child is %s (%s) on disk; the next daemon would resume it", info.State, info.ExitReason)
					}
				}
				if saved != len(uuids) {
					t.Errorf("%d of %d children on disk", saved, len(uuids))
				}
			})
		}
	}
}

// A child that suspended itself is not left beside its replacement, and one
// that is never replaced is waited for.
func TestSupervisor_SelfSuspendedChild(t *testing.T) {
	reasons := map[string]int{"budget_exhausted": ExitSuspended, "loop_detected": ExitSuspended, "context_full": ExitContextFull}
	for reason, code := range reasons {
		for _, restart := range []ChildRestart{RestartPermanent, RestartTransient, RestartTemporary} {
			t.Run(reason+"/"+string(restart), func(t *testing.T) {
				k, sup, finish := supervised(t, SupervisorSpec{Children: []ChildSpec{{Name: "a", Intent: "work", Restart: restart}}})
				uuid := childrenIn(k, sup.PID, types.StateRunning)[0]
				child, _ := k.GetProcessByUUID(uuid)
				if err := k.selfSuspend(child, reason, code); err != nil {
					t.Fatal(err)
				}
				child.cancel() // the real caller is the loop itself, which returns now
				if restart != RestartTemporary {
					awaitCond(t, "a replacement", func() bool {
						got := childrenIn(k, sup.PID, types.StateRunning)
						return len(got) == 1 && got[0] != uuid
					})
					if s := child.GetState(); s != types.StateDead {
						t.Errorf("replaced child is %s, want dead", s)
					}
					return
				}
				time.Sleep(100 * time.Millisecond)
				if s := sup.GetState(); s != types.StateRunning {
					t.Fatalf("supervisor is %s while its child is suspended", s)
				}
				if s := child.GetState(); s != types.StateSuspended {
					t.Fatalf("child is %s, want suspended", s)
				}
				finish.Store(true)
				if _, err := k.Resume(uuid); err != nil {
					t.Fatal(err)
				}
				if exit := waitExit(t, k, sup.PID); exit.Reason != "all children completed" {
					t.Errorf("supervisor exit = %+v", exit)
				}
			})
		}
	}
}
