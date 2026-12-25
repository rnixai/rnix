//go:build linux

package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rnixai/rnix/ipc"
)

// The daemon asks before it runs a plan, whichever way the orchestrator takes,
// and a refusal is not reported as success.
func TestApply_WaitsForApproval(t *testing.T) {
	for path, autoStart := range intentPaths {
		for _, answer := range []string{"Yes", "No"} {
			t.Run(path+"/"+answer, func(t *testing.T) {
				e := newDaemonEnv(t)
				steps := []string{"IntentDecompose", `{"intent":"[CONFIRM_PLAN] whole-job","auto_start":true}`}
				if !autoStart {
					steps = []string{"IntentDecompose", `{"intent":"whole-job"}`, "IntentConfirm", `{"intent_id":"intent-1"}`, "IntentExecute", `{"intent_id":"intent-1"}`}
				}
				var ran atomic.Int32
				e.useScript(func(r scriptedRequest) (string, string) {
					switch {
					case len(r.Tools) == 0 && r.contains("CONFIRM_PLAN"):
						t.Error("the marker reached the decomposition")
					case len(r.Tools) == 0 && r.contains("whole-job"):
						return "", `[{"id":"a","intent":"task-first","depends_on":[]}]`
					case isOrchestrator(r):
						if n := 2 * len(r.toolResults()); n < len(steps) {
							return steps[n], steps[n+1]
						}
						return "", "report"
					case len(r.Tools) > 0:
						ran.Add(1)
					}
					return "", "done"
				})
				e.mustRun("daemon", "start")
				sock := filepath.Join(filepath.Dir(e.project), "run/rnix/rnix.sock")
				cl, err := ipc.Dial(sock)
				if err != nil {
					t.Fatal(err)
				}
				defer cl.Close()

				asked := 0
				_, final, err := cl.SpawnAndWatch(ipc.SpawnRequest{Intent: "[CONFIRM_PLAN] whole-job", Agent: "orchestrator", ProjectDir: e.project}, func(ev ipc.StreamEvent) {
					if ev.Type != ipc.StreamAskUser {
						return
					}
					asked++
					var q ipc.AskUserEvent
					if err := json.Unmarshal(ev.Payload, &q); err != nil || !strings.Contains(string(q.Questions), "task-first") {
						t.Errorf("question %s, %v", ev.Payload, err)
					}
					if ran.Load() != 0 {
						t.Error("a sub-task ran before the answer")
					}
					if err := ipc.AnswerUser(sock, q.RequestID, []byte(`[{"answer":"`+answer+`"}]`)); err != nil {
						t.Error(err)
					}
				})
				if err != nil || final == nil {
					t.Fatalf("final %v, error %v", final, err)
				}
				// An agent that goes on after a refusal is asked about again.
				if asked == 0 || answer == "Yes" && asked != 1 {
					t.Errorf("asked %d times", asked)
				}
				if yes := answer == "Yes"; (final.ExitCode == 0) != yes || (ran.Load() > 0) != yes {
					t.Errorf("exit %d (%s), %d sub-task requests", final.ExitCode, final.ExitReason, ran.Load())
				}
			})
		}
	}
}
