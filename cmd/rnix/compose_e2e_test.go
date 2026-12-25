//go:build linux

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func (r scriptedRequest) system() string {
	for _, m := range r.Messages {
		if m.Role == "system" {
			return fmt.Sprint(m.Content)
		}
	}
	return ""
}

// A node that failed is resumed, and what depends on it runs with its result
// and with that of the other branch.
func TestCompose_ResultsReachDownstream(t *testing.T) {
	e := newDaemonEnv(t)
	var blocked atomic.Bool
	blocked.Store(true)
	release := make(chan struct{})
	requests := e.useScript(func(r scriptedRequest) (string, string) {
		switch {
		case r.contains("work-left"):
			if blocked.Load() {
				<-release
			}
			return "", "LEFT-RESULT"
		case r.contains("work-right"):
			return "", "RIGHT-RESULT"
		}
		return "", "SUMMARY"
	})
	t.Cleanup(func() { close(release) }) // before the server closes, which waits for its requests
	spec := `version: "1.0"
intent: test
agents:
  left: {intent: work-left}
  right: {intent: work-right}
  sum:
    intent: summarize
    depends_on: {left: completed, right: completed}
`
	other := strings.ReplaceAll(spec, "summarize", "unrelated")
	for name, content := range map[string]string{"c.yaml": spec, "other.yaml": other} {
		if err := os.WriteFile(filepath.Join(e.project, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, _, done := e.start("compose", "up", "-f", "c.yaml")
	eventually(t, 60*time.Second, "both branches", func() bool { return len(requests()) == 2 })

	// Same node names and intents, but another file.
	if out := e.mustRun("compose", "down", "-f", "other.yaml"); !strings.Contains(out, "No matching processes") {
		t.Errorf("compose down of another file: %s", out)
	}
	e.mustRun("compose", "down", "-f", "c.yaml")
	select {
	case code := <-done:
		if code == 0 {
			t.Error("compose up succeeded although a node was killed")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("compose up did not end")
	}

	blocked.Store(false)
	out := e.mustRun("compose", "resume", "--node", "left", "-f", "c.yaml")
	reqs := requests()
	last := reqs[len(reqs)-1]
	if !last.contains("summarize") {
		t.Fatalf("the downstream node did not run:\n%s", out)
	}
	for _, want := range []string{"LEFT-RESULT", "RIGHT-RESULT"} {
		if !strings.Contains(last.system(), want) {
			t.Errorf("the downstream node was not given %s", want)
		}
	}
	if out := e.mustRun("compose", "resume", "--node", "left", "-f", "c.yaml"); !strings.Contains(out, "Nothing to resume") {
		t.Errorf("resuming a finished node: %s", out)
	}
}

// A node that is suspended when `compose up` goes away can be continued, too.
func TestCompose_ResumeSuspendedNode(t *testing.T) {
	e := newDaemonEnv(t)
	var blocked atomic.Bool
	blocked.Store(true)
	release := make(chan struct{})
	requests := e.useScript(func(r scriptedRequest) (string, string) {
		if r.contains("work-first") {
			if blocked.Load() {
				<-release
			}
			return "", "FIRST-RESULT"
		}
		return "", "SECOND"
	})
	t.Cleanup(func() { close(release) })
	spec := "version: \"1.0\"\nintent: test\nagents:\n  first: {intent: work-first}\n  second:\n    intent: work-second\n    depends_on: {first: completed}\n"
	if err := os.WriteFile(filepath.Join(e.project, "c.yaml"), []byte(spec), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd, _, done := e.start("compose", "up", "-f", "c.yaml")
	eventually(t, 60*time.Second, "the first node", func() bool { return len(requests()) == 1 })
	e.mustRun("suspend", "1")
	eventually(t, 15*time.Second, "the node to be suspended", func() bool { return slices.Contains(e.states(), "suspended") })
	_ = cmd.Process.Kill()
	<-done

	blocked.Store(false)
	e.mustRun("compose", "resume", "--node", "first", "-f", "c.yaml")
	reqs := requests()
	if last := reqs[len(reqs)-1]; !last.contains("work-second") || !strings.Contains(last.system(), "FIRST-RESULT") {
		t.Error("the second node did not run with the result of the resumed one")
	}
}
