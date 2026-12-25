//go:build linux

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/ipc"
	"github.com/rnixai/rnix/vfs"
)

// intentRun is an intent with the sub-tasks a → b, interrupted while b works.
type intentRun struct {
	*daemonEnv
	requests func() []scriptedRequest
	release  func() // lets b go on
	output   interface{ String() string }
	exit     <-chan int
}

type savedIntent struct {
	State     string            `json:"state"`
	Owner     string            `json:"owner_uuid"`
	ProcUUIDs map[string]string `json:"proc_uuids"`
}

func isOrchestrator(r scriptedRequest) bool { return slices.Contains(r.toolNames(), "IntentExecute") }
func isSubtask(r scriptedRequest, task string) bool {
	return len(r.Tools) > 0 && !isOrchestrator(r) && r.contains(task)
}

func startIntent(t *testing.T, autoStart, failB bool) *intentRun {
	t.Helper()
	e := newDaemonEnv(t)
	e.writeConfig("intent:\n  max_steps: 6\n")
	steps := []string{"IntentDecompose", `{"intent":"whole-job","auto_start":true}`}
	if !autoStart {
		steps = []string{"IntentDecompose", `{"intent":"whole-job"}`, "IntentConfirm", `{"intent_id":"intent-1"}`, "IntentExecute", `{"intent_id":"intent-1"}`}
	}
	hold := make(chan struct{})
	release := sync.OnceFunc(func() { close(hold) })
	requests := e.useScript(func(r scriptedRequest) (string, string) {
		switch {
		case len(r.Tools) == 0:
			if r.contains("whole-job") {
				return "", `[{"id":"a","intent":"task-first","depends_on":[]},{"id":"b","intent":"task-second","depends_on":["a"]}]`
			}
		case isOrchestrator(r):
			// Sent by "rnix intent resume" to a process that had ended.
			last := r.Messages[len(r.Messages)-1]
			if text, _ := last.Content.(string); last.Role == "user" && strings.Contains(text, "was interrupted. Continue it now") {
				return "IntentExecute", `{"intent_id":"intent-1"}`
			}
			if n := 2 * len(r.toolResults()); n < len(steps) {
				return steps[n], steps[n+1]
			}
			return "", "report: " + strings.Join(r.toolResults(), "|")
		case r.contains("Current task: task-second"):
			if n := len(r.toolResults()); n == 0 {
				return "Bash", `{"command":"echo b-started"}`
			} else if n == 1 {
				<-hold
			}
			if failB {
				return "Bash", `{"command":"echo again"}` // until it reaches max_steps
			}
			return "", "second-result"
		}
		return "", "first-result"
	})
	t.Cleanup(release)
	_, out, exit := e.start("apply", "--yes", "whole-job")
	run := &intentRun{daemonEnv: e, requests: requests, release: release, output: out, exit: exit}
	eventually(t, 30*time.Second, "b to work", func() bool {
		return slices.ContainsFunc(requests(), func(r scriptedRequest) bool {
			return isSubtask(r, "Current task: task-second") && len(r.toolResults()) == 1
		})
	})
	// The process works as soon as it is spawned; the intent records it after that.
	eventually(t, 10*time.Second, "the process of b to be recorded", func() bool { return run.saved().ProcUUIDs["b"] != "" })
	return run
}

func (r *intentRun) client() *ipc.Client {
	r.t.Helper()
	var cl *ipc.Client
	eventually(r.t, 30*time.Second, "the daemon to answer", func() (ok bool) {
		var err error
		cl, err = ipc.Dial(filepath.Join(filepath.Dir(r.project), "run/rnix/rnix.sock"))
		return err == nil
	})
	r.t.Cleanup(func() { cl.Close() })
	return cl
}

func (r *intentRun) orchestrator() vfs.ProcInfo {
	r.t.Helper()
	procs, err := r.client().ListAllProcs()
	if err != nil {
		r.t.Fatal(err)
	}
	owner := r.saved().Owner
	for _, p := range procs {
		if p.UUID == owner {
			return p
		}
	}
	r.t.Fatalf("no process %q in %+v", owner, procs)
	return vfs.ProcInfo{}
}

func (r *intentRun) saved() savedIntent {
	var s savedIntent
	data, err := os.ReadFile(filepath.Join(r.dataDir, "intents/intent-1.json"))
	if err == nil {
		err = json.Unmarshal(data, &s)
	}
	if err != nil {
		r.t.Fatal(err)
	}
	return s
}

// count returns how many conversations with the sub-task were started.
func (r *intentRun) count(task string) int {
	n := 0
	for _, req := range r.requests() {
		if isSubtask(req, task) && len(req.toolResults()) == 0 {
			n++
		}
	}
	return n
}

func (r *intentRun) decompositions() int {
	n := 0
	for _, req := range r.requests() {
		if len(req.Tools) == 0 && req.contains("whole-job") {
			n++
		}
	}
	return n
}

func (r *intentRun) waitExit() int {
	r.t.Helper()
	select {
	case code := <-r.exit:
		return code
	case <-time.After(60 * time.Second):
		r.t.Fatalf("rnix apply did not return; states %v, intent %+v", r.states(), r.saved())
		return -1
	}
}

func (r *intentRun) pause() {
	r.t.Helper()
	if _, err := r.client().PauseSubtree(r.orchestrator().PID); err != nil {
		r.t.Fatal(err)
	}
}

var intentPaths = map[string]bool{"auto_start": true, "stepwise": false}

// Interrupted together with its process, an intent goes on where it stopped:
// neither finished nor running sub-tasks start over, and the orchestrator gets
// the real outcome.
func TestIntent_ContinuesAfterInterruption(t *testing.T) {
	interruptions := map[string]func(*intentRun){
		"pause": func(r *intentRun) {
			for range 2 { // more than once
				r.pause()
				if s := r.saved(); s.State != "interrupted" {
					r.t.Errorf("intent is %s while paused, want interrupted", s.State)
				}
				if out := r.mustRun("intent", "list"); !strings.Contains(out, "interrupted") || !strings.Contains(out, "rnix intent resume") {
					r.t.Errorf("intent list:\n%s", out)
				}
				r.mustRun("intent", "resume", "intent-1")
			}
		},
		"restart": func(r *intentRun) {
			r.mustRun("daemon", "stop")
			r.mustRun("daemon", "start")
			if out := r.mustRun("intent", "list"); !strings.Contains(out, "intent-1") {
				r.t.Errorf("intent list after the restart:\n%s", out)
			}
		},
	}
	for path, autoStart := range intentPaths {
		for name, interrupt := range interruptions {
			t.Run(path+"/"+name, func(t *testing.T) {
				r := startIntent(t, autoStart, false)
				before := r.saved().ProcUUIDs["b"]
				interrupt(r)
				time.Sleep(500 * time.Millisecond)
				r.release()

				if code := r.waitExit(); code != 0 {
					t.Errorf("rnix apply exited with %d", code)
				}
				s := r.saved()
				if s.State != "completed" {
					t.Errorf("intent is %s, want completed", s.State)
				}
				if before == "" || s.ProcUUIDs["b"] != before {
					t.Errorf("b was process %q, is %q", before, s.ProcUUIDs["b"])
				}
				if a, b, d := r.count("task-first"), r.count("Current task: task-second"), r.decompositions(); a != 1 || b != 1 || d != 1 {
					t.Errorf("a started %d times, b %d times, %d decompositions", a, b, d)
				}
				want := "second-result"
				if !autoStart {
					want = `{"ok":true}`
				}
				last := r.requests()[len(r.requests())-1]
				if got := last.toolResults(); len(got) == 0 || !strings.Contains(got[len(got)-1], want) {
					t.Errorf("the orchestrator got %q, want %s", got, want)
				}
			})
		}
	}
}

func TestIntent_FailureAfterInterruptionIsReported(t *testing.T) {
	for path, autoStart := range intentPaths {
		t.Run(path, func(t *testing.T) {
			r := startIntent(t, autoStart, true)
			r.pause()
			r.mustRun("resume", r.saved().Owner)
			r.release()
			if code := r.waitExit(); code == 0 {
				t.Error("rnix apply reported success although b failed")
			}
			if s := r.saved(); s.State != "failed" {
				t.Errorf("intent is %s, want failed", s.State)
			}
		})
	}
}

// When its process cannot save where it was, the intent is found again.
func TestIntent_ResumeAfterKill(t *testing.T) {
	kills := map[string]func(*intentRun){
		"daemon": func(r *intentRun) {
			_ = syscall.Kill(r.daemons()[0], syscall.SIGKILL)
		},
		"orchestrator": func(r *intentRun) {
			if err := r.client().Kill(r.orchestrator().PID, types.SIGKILL, types.KillOriginCLI); err != nil {
				r.t.Fatal(err)
			}
		},
	}
	for path, autoStart := range intentPaths {
		for name, kill := range kills {
			t.Run(path+"/"+name, func(t *testing.T) {
				r := startIntent(t, autoStart, false)
				kill(r)
				if code := r.waitExit(); code == 0 {
					t.Error("rnix apply reported success")
				}
				if s := r.states(); name == "orchestrator" && slices.Contains(s, "running") {
					t.Errorf("states after the kill = %v", s)
				}
				r.release()
				r.mustRun("intent", "resume", "intent-1")
				eventually(t, 30*time.Second, "the intent to complete", func() bool { return r.saved().State == "completed" })
				if a, d := r.count("task-first"), r.decompositions(); a != 1 || d != 1 {
					t.Errorf("a started %d times, %d decompositions", a, d)
				}
				if out, err := r.run("intent", "resume", "intent-1"); err == nil {
					t.Errorf("resuming a completed intent succeeded:\n%s", out)
				}
			})
		}
	}
}
