//go:build linux

package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/ipc"
	"github.com/rnixai/rnix/vfs"
)

// A supervised agent runs exactly once: when it is paused and resumed, when its
// supervisor is, and after a restart of the daemon in either state.
func TestSupervisor_RunsItsChildOnce(t *testing.T) {
	e := newDaemonEnv(t)
	hold := make(chan struct{})
	e.useScript(func(scriptedRequest) (string, string) { <-hold; return "", "done" })
	t.Cleanup(func() { close(hold) }) // after useScript: its server waits for the requests
	root := filepath.Dir(e.project)
	if err := os.WriteFile(filepath.Join(root, "cfg/rnix/init.yaml"), []byte("supervisors:\n  - name: services\n    children:\n      - {name: worker, intent: supervised-work}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	live := func() (sup vfs.ProcInfo, workers []vfs.ProcInfo) {
		cl, err := ipc.Dial(filepath.Join(root, "run/rnix/rnix.sock"))
		if err != nil {
			return
		}
		defer cl.Close()
		procs, err := cl.ListAllProcs()
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range procs {
			if p.State != types.StateRunning && p.State != types.StateSuspended {
				continue
			}
			if p.Intent == "supervised-work" {
				workers = append(workers, p)
			} else {
				sup = p
			}
		}
		return
	}
	expect := func(when string, supState, workerState types.ProcessState) (vfs.ProcInfo, vfs.ProcInfo) {
		t.Helper()
		eventually(t, 20*time.Second, when, func() bool {
			sup, w := live()
			return sup.State == supState && len(w) > 0 && w[len(w)-1].State == workerState
		})
		time.Sleep(500 * time.Millisecond)
		sup, w := live()
		if len(w) != 1 || w[0].State != workerState || sup.State != supState {
			t.Fatalf("%s: supervisor %s, workers %+v", when, sup.State, w)
		}
		return sup, w[0]
	}
	pause := func(pid types.PID) {
		t.Helper()
		cl, err := ipc.Dial(filepath.Join(root, "run/rnix/rnix.sock"))
		if err != nil {
			t.Fatal(err)
		}
		defer cl.Close()
		if _, err := cl.PauseSubtree(pid); err != nil {
			t.Fatal(err)
		}
	}
	const running, suspended = types.StateRunning, types.StateSuspended
	e.mustRun("daemon", "start")
	sup, worker := expect("start", running, running)

	pause(worker.PID)
	expect("child paused", running, suspended)
	e.mustRun("resume", worker.UUID)
	if _, w := expect("child resumed", running, running); w.UUID != worker.UUID {
		t.Errorf("another process does the work after the resume")
	}
	pause(sup.PID)
	expect("supervisor paused", suspended, suspended)
	e.mustRun("resume", sup.UUID)
	expect("supervisor resumed", running, running)

	for _, what := range []string{"nothing", "child", "supervisor"} {
		sup, worker := expect("before the restart", running, running)
		switch what {
		case "child":
			pause(worker.PID)
		case "supervisor":
			pause(sup.PID)
		}
		e.mustRun("daemon", "stop")
		e.mustRun("daemon", "start")
		expect("restart with paused "+what, running, running)
	}
}
