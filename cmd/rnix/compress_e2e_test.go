//go:build linux

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rnixai/rnix/ipc"
)

// The records of a finished process are compressed in the background. Everything
// that reads them works as before, and the process can be continued.
func TestRecords_CompressedThenReadAndResumed(t *testing.T) {
	const rounds = 4
	e := newDaemonEnv(t)
	e.writeConfig("memory:\n  writeback:\n    enabled: false\n")
	requests := e.useScript(func(r scriptedRequest) (string, string) {
		if r.contains("and now more") {
			return "", "second answer"
		}
		if n := len(r.toolResults()); n < rounds {
			return "Bash", fmt.Sprintf(`{"command":"echo round-%d; head -c 20000 /dev/zero | tr '\\0' x"}`, n)
		}
		return "", "first answer"
	})
	e.mustRun("-i", "gather numbers")
	e.mustRun("daemon", "stop")

	files, err := filepath.Glob(filepath.Join(e.dataDir, "projects/*/steps/*/*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(-48 * time.Hour)
	var big []string
	for _, f := range files {
		if err := os.Chtimes(f, when, when); err != nil {
			t.Fatal(err)
		}
		if info, _ := os.Stat(f); info.Size() >= 64<<10 {
			big = append(big, f)
		}
	}
	if len(big) < 2 {
		t.Fatalf("steps.jsonl and raw.jsonl should be large, have %v", big)
	}
	exists := func(path string) bool { _, err := os.Stat(path); return err == nil }

	e.mustRun("daemon", "start")
	eventually(t, 20*time.Second, "compression", func() bool {
		for _, f := range big {
			if exists(f) || !exists(f+".zst") {
				return false
			}
		}
		return true
	})

	steps := filepath.Join(filepath.Dir(big[0]), "steps.jsonl")
	uuid := filepath.Base(filepath.Dir(steps))
	cl, err := ipc.Dial(filepath.Join(filepath.Dir(e.project), "run/rnix/rnix.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	list, err := cl.ListStepsByUUID(uuid, 0)
	if err != nil || len(list.Steps) != rounds+1 {
		t.Fatalf("ListSteps: %+v, %v", list, err)
	}
	last := list.Steps[len(list.Steps)-1].Step
	if _, err := cl.GetStepDetailByUUID(uuid, last); err != nil {
		t.Errorf("GetStepDetail: %v", err)
	}
	if raw, err := cl.GetRawCapture(0, uuid, 0); err != nil || len(raw.Records) != rounds+1 {
		t.Errorf("GetRawCapture: %v", err)
	}
	if out := e.mustRun("record", "list"); !strings.Contains(out, uuid) {
		t.Errorf("record list lacks %s:\n%s", uuid, out)
	}
	if !exists(steps + ".zst") {
		t.Error("reading restored the file")
	}

	// Without the checkpoint, the conversation can only come from steps.jsonl.
	_ = os.Remove(filepath.Join(filepath.Dir(steps), "checkpoint.json"))
	e.mustRun("resume", uuid, "--new-input", "and now more")
	var resumed *scriptedRequest
	eventually(t, 20*time.Second, "the resumed request", func() bool {
		for _, r := range requests() {
			if r.contains("and now more") {
				resumed = &r
				return true
			}
		}
		return false
	})
	if n := len(resumed.toolResults()); n != rounds {
		t.Errorf("resumed with %d tool results, want %d", n, rounds)
	}
	eventually(t, 20*time.Second, "the new step", func() bool {
		list, err := cl.ListStepsByUUID(uuid, 0)
		return err == nil && len(list.Steps) == rounds+2
	})
	if !exists(steps) || exists(steps+".zst") {
		t.Error("steps.jsonl was not restored to continue it")
	}
}
