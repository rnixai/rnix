//go:build linux

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func (e *daemonEnv) writeFiles(files map[string]string) {
	e.t.Helper()
	for name, content := range files {
		path := filepath.Join(e.project, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			e.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *daemonEnv) allEnded() bool {
	for _, s := range e.states() {
		if s != "dead" && s != "zombie" {
			return false
		}
	}
	return true
}

func TestCompose_SkillsTimeoutAndReport(t *testing.T) {
	e := newDaemonEnv(t)
	release := make(chan struct{})
	requests := e.useScript(func(r scriptedRequest) (string, string) {
		if r.contains("work-slow") {
			<-release
		}
		return "", "RESULT-TEXT"
	})
	t.Cleanup(func() { close(release) })
	e.writeFiles(map[string]string{
		".rnix/skills/extra/SKILL.md": "---\nname: extra\ndescription: d\n---\nEXTRA-SKILL-BODY\n",
		"c.yaml": `version: "1.0"
intent: test
agents:
  good: {intent: work-good, skills: [extra], sla: {max_tokens: 1}}
  slow: {intent: work-slow, timeout_ms: 1500}
  after: {intent: work-after, depends_on: {slow: completed}}
  lost: {intent: work-lost, skills: [no-such-skill]}
`})
	out, err := e.command("compose", "up", "-f", "c.yaml", "--json").Output()
	if err == nil {
		t.Error("compose up succeeded although nodes failed")
	}
	var resp struct {
		OK   bool
		Data struct {
			Agents []struct {
				Name, Status, Error, Output string
				SLA                         *struct{ Passed bool }
			}
		}
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatalf("%v:\n%s", err, out)
	}
	if resp.OK {
		t.Error("ok = true although nodes failed")
	}
	want := map[string][2]string{
		"good":  {"done", ""},
		"slow":  {"failed", "timed out"},
		"after": {"skipped", "slow"},
		"lost":  {"failed", "no-such-skill"},
	}
	if len(resp.Data.Agents) != len(want) {
		t.Fatalf("agents: %s", out)
	}
	for _, a := range resp.Data.Agents {
		if w := want[a.Name]; a.Status != w[0] || !strings.Contains(a.Error, w[1]) {
			t.Errorf("%s: status %q, error %q; want %q", a.Name, a.Status, a.Error, w)
		}
		if a.Name == "good" && (a.Output != "RESULT-TEXT" || a.SLA == nil || a.SLA.Passed) {
			t.Errorf("good: output %q, sla %+v; want an sla that is not met", a.Output, a.SLA)
		}
	}
	for _, r := range requests() {
		if r.contains("work-good") != strings.Contains(r.system(), "EXTRA-SKILL-BODY") {
			t.Error("the skill has to be in the prompt of the node that lists it, and only there")
		}
	}
	eventually(t, 15*time.Second, "the slow node to be stopped", e.allEnded)

	text, _ := e.run("compose", "up", "-f", "c.yaml")
	for _, w := range []string{"timed out", "no-such-skill", "RESULT-TEXT", "sla not met"} {
		if !strings.Contains(text, w) {
			t.Errorf("the summary lacks %q:\n%s", w, text)
		}
	}
}

// A node may finish after `compose up` is gone. What depends on it can still run.
func TestCompose_ResumeAfterLateSuccess(t *testing.T) {
	e := newDaemonEnv(t)
	release := make(chan struct{})
	requests := e.useScript(func(r scriptedRequest) (string, string) {
		if r.contains("work-first") {
			<-release
			return "", "FIRST-RESULT"
		}
		return "", "SECOND"
	})
	e.writeFiles(map[string]string{"c.yaml": "version: \"1.0\"\nintent: test\nagents:\n  first: {intent: work-first}\n  second:\n    intent: work-second\n    depends_on: {first: completed}\n"})
	cmd, _, done := e.start("compose", "up", "-f", "c.yaml")
	eventually(t, 60*time.Second, "the first node", func() bool { return len(requests()) == 1 })
	_ = cmd.Process.Kill()
	<-done
	close(release)
	eventually(t, 15*time.Second, "the first node to end", e.allEnded)

	out := e.mustRun("compose", "resume", "--node", "first", "-f", "c.yaml")
	reqs := requests()
	if last := reqs[len(reqs)-1]; len(reqs) != 2 || !last.contains("work-second") || !strings.Contains(last.system(), "FIRST-RESULT") {
		t.Errorf("%d requests; want the second node to run with the first result:\n%s", len(reqs), out)
	}
	if out := e.mustRun("compose", "resume", "--node", "first", "-f", "c.yaml"); !strings.Contains(out, "Nothing to resume") {
		t.Errorf("a second resume: %s", out)
	}
}

func TestCompose_SuspendedNodeIsReported(t *testing.T) {
	e := newDaemonEnv(t)
	e.useScript(func(r scriptedRequest) (string, string) { return "Bash", `{"command":"true"}` })
	e.writeFiles(map[string]string{"c.yaml": "version: \"1.0\"\nintent: test\nagents:\n  tight: {intent: x, max_tokens: 5}\n"})
	out, _ := e.run("compose", "up", "-f", "c.yaml")
	if !strings.Contains(out, "rnix compose resume --node tight -f c.yaml") {
		t.Errorf("the summary does not say how to go on:\n%s", out)
	}
}

// Nobody waits for the agent of a test case that ran out of time or suspended
// itself, so it must not stay behind.
func TestAgtest_LeavesNoAgentBehind(t *testing.T) {
	for name, tc := range map[string]struct {
		spec      string
		interrupt bool
	}{
		"timeout": {spec: "timeout: 1500\nintent: long-task\nagent: {name: stem}\n"},
		"ctrl-c":  {spec: "intent: long-task\nagent: {name: stem}\n", interrupt: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newDaemonEnv(t)
			e.writeFiles(map[string]string{"case.yml": "version: \"1.0\"\nname: n\n" + tc.spec})
			e.mustRun("daemon", "start")
			cmd, _, done := e.start("agtest", ".")
			eventually(t, 30*time.Second, "the request", func() bool { return len(e.llm.matching("long-task")) > 0 })
			if tc.interrupt {
				_ = cmd.Process.Signal(syscall.SIGINT)
			}
			select {
			case code := <-done:
				if code == 0 {
					t.Error("agtest succeeded")
				}
			case <-time.After(20 * time.Second):
				t.Fatal("agtest did not end")
			}
			eventually(t, 3*time.Second, "the agent to stop", e.allEnded)
		})
	}
}

func TestAgtest_SkillsAndJudge(t *testing.T) {
	e := newDaemonEnv(t)
	requests := e.useScript(func(r scriptedRequest) (string, string) {
		if r.contains("Evaluate whether") {
			return "", `{"passed": true, "score": 1, "reason": "ok"}`
		}
		return "", "done"
	})
	e.writeFiles(map[string]string{
		".rnix/skills/extra/SKILL.md": "---\nname: extra\ndescription: d\n---\nEXTRA-SKILL-BODY\n",
		"case.yaml":                   "version: \"1.0\"\nname: n\nintent: the-task\nagent: {provider: fake, skills: [extra]}\nassert: {quality: {criteria: good}}\n",
	})
	e.mustRun("daemon", "start")
	e.mustRun("agtest", "case.yaml")
	reqs := requests()
	if len(reqs) != 2 {
		t.Fatalf("%d requests, want task and judge", len(reqs))
	}
	if !strings.Contains(reqs[0].system(), "EXTRA-SKILL-BODY") {
		t.Error("the skill of the test case was not loaded")
	}
	if reqs[1].Model != "m" {
		t.Errorf("the judge used model %q, want the default of the provider", reqs[1].Model)
	}
}
