//go:build linux

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// These tests drive the real binary with isolated directories and a local fake
// LLM. Starting, stopping and interrupting cannot be observed in-process.

var buildRnix = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp("", "rnix-bin")
	if err != nil {
		return "", err
	}
	builtBinDir = dir // removed by TestMain
	bin := filepath.Join(dir, "rnix")
	out, err := exec.Command("go", "build", "-buildvcs=false", "-o", bin, ".").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("go build: %w: %s", err, out)
	}
	return bin, nil
})

// fakeLLM holds every request open until the client goes away, except that a
// prompt containing "finish-now" is answered at once.
type fakeLLM struct {
	*httptest.Server
	mu       sync.Mutex
	requests []fakeRequest
}

type fakeRequest struct {
	body  string
	tools int
}

func newFakeLLM(t *testing.T) *fakeLLM {
	f := &fakeLLM{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r.Body)
		if r.Method != http.MethodPost {
			return
		}
		var req struct {
			Tools    []json.RawMessage `json:"tools"`
			Messages []json.RawMessage `json:"messages"`
		}
		_ = json.Unmarshal(buf.Bytes(), &req)
		f.mu.Lock()
		f.requests = append(f.requests, fakeRequest{body: buf.String(), tools: len(req.Tools)})
		f.mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		var last string
		if n := len(req.Messages); n > 0 {
			last = string(req.Messages[n-1])
		}
		if !strings.Contains(last, "finish-now") {
			<-r.Context().Done()
			return
		}
		fmt.Fprint(w, `data: {"id":"1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"all done"},"finish_reason":null}]}`+"\n\n")
		fmt.Fprint(w, `data: {"id":"1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(func() { f.CloseClientConnections(); f.Close() })
	return f
}

// matching returns the requests whose body contains s.
func (f *fakeLLM) matching(s string) []fakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeRequest
	for _, r := range f.requests {
		if strings.Contains(r.body, s) {
			out = append(out, r)
		}
	}
	return out
}

type daemonEnv struct {
	t       *testing.T
	bin     string
	project string
	dataDir string
	llm     *fakeLLM
	env     []string
}

func newDaemonEnv(t *testing.T) *daemonEnv {
	t.Helper()
	if testing.Short() {
		t.Skip("starts real daemons")
	}
	bin, err := buildRnix()
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.MkdirTemp("", "rx") // short: socket paths are limited to 108 bytes
	if err != nil {
		t.Fatal(err)
	}
	e := &daemonEnv{t: t, bin: bin, llm: newFakeLLM(t),
		project: filepath.Join(root, "proj"), dataDir: filepath.Join(root, "data")}
	for _, d := range []string{"run", "home", "cfg/rnix", "proj/.rnix"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	providers := fmt.Sprintf("default_provider: fake\nproviders:\n  - name: fake\n    driver: openai\n    base_url: %s/v1\n    default_model: m\n", e.llm.URL)
	if err := os.WriteFile(filepath.Join(root, "cfg/rnix/providers.yaml"), []byte(providers), 0o600); err != nil {
		t.Fatal(err)
	}
	e.env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + filepath.Join(root, "home"),
		"XDG_RUNTIME_DIR=" + filepath.Join(root, "run"), "XDG_CONFIG_HOME=" + filepath.Join(root, "cfg"),
		"RNIX_DATA_DIR=" + e.dataDir, "RNIX_ASCII=1",
	}
	t.Cleanup(func() {
		if t.Failed() {
			log, _ := os.ReadFile(filepath.Join(root, "run/rnix/daemon-stderr.log"))
			t.Logf("daemon log:\n%s", log)
		}
		for _, pid := range e.daemons() {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		_ = os.RemoveAll(root)
	})
	return e
}

func (e *daemonEnv) command(args ...string) *exec.Cmd {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	e.t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, e.bin, args...)
	cmd.Dir, cmd.Env = e.project, e.env
	return cmd
}

func (e *daemonEnv) run(args ...string) (string, error) {
	out, err := e.command(args...).CombinedOutput()
	return string(out), err
}

func (e *daemonEnv) mustRun(args ...string) string {
	e.t.Helper()
	out, err := e.run(args...)
	if err != nil {
		e.t.Fatalf("rnix %v: %v\n%s", args, err, out)
	}
	return out
}

// start runs a command in the background and returns its output and exit code.
func (e *daemonEnv) start(args ...string) (*exec.Cmd, *bytes.Buffer, <-chan int) {
	e.t.Helper()
	cmd := e.command(args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	done, ended := make(chan int, 1), make(chan struct{})
	go func() { _ = cmd.Wait(); done <- cmd.ProcessState.ExitCode(); close(ended) }()
	e.t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-ended
		if e.t.Failed() {
			e.t.Logf("rnix %v: %v\n%s", args, cmd.ProcessState, &out)
		}
	})
	return cmd, &out, done
}

// daemons returns the PIDs of the live daemons that use this environment.
func (e *daemonEnv) daemons() []int {
	var pids []int
	dirs, _ := filepath.Glob("/proc/[0-9]*")
	for _, d := range dirs {
		cmdline, _ := os.ReadFile(d + "/cmdline")
		environ, _ := os.ReadFile(d + "/environ")
		if bytes.Contains(cmdline, []byte("--internal")) && bytes.Contains(environ, []byte("RNIX_DATA_DIR="+e.dataDir+"\x00")) {
			pid, _ := strconv.Atoi(filepath.Base(d))
			pids = append(pids, pid)
		}
	}
	return pids
}

// states returns the saved state of every process, sorted.
func (e *daemonEnv) states() []string {
	var out []string
	files, _ := filepath.Glob(filepath.Join(e.dataDir, "*/*/steps/*/proc-info.json"))
	more, _ := filepath.Glob(filepath.Join(e.dataDir, "*/steps/*/proc-info.json"))
	for _, f := range append(files, more...) {
		data, _ := os.ReadFile(f)
		var info struct {
			State string `json:"state"`
		}
		if err := json.Unmarshal(data, &info); err != nil {
			out = append(out, "corrupt")
			continue
		}
		out = append(out, info.State)
	}
	slices.Sort(out)
	return out
}

func eventually(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestDaemon_StopThenStartKeepsTasksRunning(t *testing.T) {
	e := newDaemonEnv(t)
	e.start("-i", "long-task")
	eventually(t, 30*time.Second, "the first request", func() bool { return len(e.llm.matching("long-task")) == 1 })
	tools := e.llm.matching("long-task")[0].tools

	for round := 2; round <= 6; round++ {
		e.mustRun("daemon", "stop")
		if d := e.daemons(); len(d) != 0 {
			t.Fatalf("round %d: daemon still running after stop: %v", round, d)
		}
		if out := e.mustRun("daemon", "start"); strings.Contains(out, "already running") {
			t.Fatalf("round %d: start found the stopped daemon:\n%s", round, out)
		}
		eventually(t, 10*time.Second, fmt.Sprintf("the task to resume in round %d (states %v)", round, e.states()),
			func() bool { return len(e.llm.matching("long-task")) == round })
	}
	reqs := e.llm.matching("long-task")
	if got := reqs[len(reqs)-1].tools; got != tools {
		t.Errorf("resumed task has %d tools, had %d before the restart", got, tools)
	}
	if s := e.states(); len(s) != 1 || (s[0] != "created" && s[0] != "running") {
		t.Errorf("saved states = %v, want one live process", s)
	}
}

func TestDaemon_ConcurrentStartsResumeOnce(t *testing.T) {
	e := newDaemonEnv(t)
	e.start("-i", "long-task")
	eventually(t, 30*time.Second, "the first request", func() bool { return len(e.llm.matching("long-task")) == 1 })

	for round := 2; round <= 4; round++ {
		e.mustRun("daemon", "stop")
		eventually(t, 15*time.Second, "the daemon to exit", func() bool { return len(e.daemons()) == 0 })
		var wg sync.WaitGroup
		for range 5 {
			wg.Go(func() {
				if out, err := e.run("daemon", "start"); err != nil {
					t.Errorf("daemon start: %v\n%s", err, out)
				}
			})
		}
		wg.Wait()
		eventually(t, 10*time.Second, "the surplus daemons to exit", func() bool { return len(e.daemons()) == 1 })
		time.Sleep(300 * time.Millisecond)
		if n := len(e.llm.matching("long-task")); n != round {
			t.Fatalf("round %d: task was sent to the LLM %d times in total, want %d", round, n, round)
		}
	}
}

func TestDaemon_SIGTERMAlwaysStops(t *testing.T) {
	e := newDaemonEnv(t)
	for i := range 10 {
		e.mustRun("daemon", "start")
		pids := e.daemons()
		if len(pids) != 1 {
			t.Fatalf("daemons = %v", pids)
		}
		_ = syscall.Kill(pids[0], syscall.SIGTERM)
		eventually(t, 10*time.Second, fmt.Sprintf("the daemon to obey SIGTERM (attempt %d)", i+1), func() bool { return len(e.daemons()) == 0 })
	}
}

func TestDaemon_DoesNotInheritSessionMarker(t *testing.T) {
	e := newDaemonEnv(t)
	e.env = append(e.env, "RNIX_PROC_UUID=someone-else", "RNIX_PARENT_PID=7")
	e.mustRun("daemon", "start")
	environ, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", e.daemons()[0]))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(environ, []byte("RNIX_PROC_UUID=")) || bytes.Contains(environ, []byte("RNIX_PARENT_PID=")) {
		t.Error("the daemon carries the marker of the session that started it")
	}
}

func TestCtrlC_StopsAgents(t *testing.T) {
	composeFile := "version: \"1.0\"\nintent: test\nagents:\n  first:\n    intent: long-first\n  second:\n    intent: long-second\n    depends_on:\n      first: completed\n"
	for name, args := range map[string][]string{
		"spawn":    {"-i", "long-first"},
		"pipeline": {"-i", `spawn "long-first" | spawn "long-second"`},
		"compose":  {"compose", "up", "-f", "c.yaml"},
		"apply":    {"apply", "long-first"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newDaemonEnv(t)
			if err := os.WriteFile(filepath.Join(e.project, "c.yaml"), []byte(composeFile), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd, out, done := e.start(args...)
			eventually(t, 30*time.Second, "the first request", func() bool { return len(e.llm.matching("long-first")) > 0 })
			_ = cmd.Process.Signal(syscall.SIGINT)
			select {
			case code := <-done:
				if code == 0 {
					t.Errorf("exit code 0 after an interrupt:\n%s", out)
				}
			case <-time.After(15 * time.Second):
				t.Fatalf("still running 15s after Ctrl-C")
			}
			eventually(t, 5*time.Second, "the agent to stop", func() bool {
				for _, s := range e.states() {
					if s != "dead" && s != "zombie" {
						return false
					}
				}
				return true
			})
			if n := len(e.llm.matching("long-second")); n != 0 {
				t.Errorf("the next stage was started after the interrupt")
			}
		})
	}
}

func TestDaemonDeath_IsNotSuccess(t *testing.T) {
	e := newDaemonEnv(t)
	files := map[string]string{
		"c.yaml":    "version: \"1.0\"\nintent: test\nagents:\n  first:\n    intent: long-first\n",
		"case.yaml": "version: \"1.0\"\nname: slow\nintent: long-first\nagent:\n  name: stem\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(e.project, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for i, args := range [][]string{
		{"compose", "up", "-f", "c.yaml"},
		{"agtest", "case.yaml"},
		{"apply", "long-first"},
	} {
		e.mustRun("daemon", "start") // agtest does not start one itself
		_, out, done := e.start(args...)
		eventually(t, 30*time.Second, "the request", func() bool { return len(e.llm.matching("long-first")) > i })
		time.Sleep(100 * time.Millisecond)
		for _, pid := range e.daemons() {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		select {
		case code := <-done:
			if code == 0 {
				t.Errorf("rnix %v exits 0 although the daemon died:\n%s", args, out)
			}
		case <-time.After(45 * time.Second):
			t.Fatalf("rnix %v hangs after the daemon died", args)
		}
	}
}

func TestTrace_FindsWhatTheDaemonWrote(t *testing.T) {
	e := newDaemonEnv(t)
	e.mustRun("-i", "finish-now")
	if out := e.mustRun("trace"); strings.Contains(out, "No traces found") {
		t.Errorf("rnix trace finds nothing after a completed run:\n%s", out)
	}
}

func TestRunScript_PauseResumeKill(t *testing.T) {
	for name, afterResume := range map[string]bool{"while paused": false, "after a resume": true} {
		t.Run(name, func(t *testing.T) { testKillScript(t, afterResume) })
	}
}

func testKillScript(t *testing.T, afterResume bool) {
	e := newDaemonEnv(t)
	ended := func() {
		t.Helper()
		eventually(t, 15*time.Second, "script and agent to end", func() bool {
			for _, s := range e.states() {
				if s != "dead" && s != "zombie" {
					return false
				}
			}
			return true
		})
		time.Sleep(300 * time.Millisecond)
		if n := len(e.llm.matching("long-three")); n != 0 {
			t.Error("the killed script went on to its next statement")
		}
	}
	script := "spawn \"finish-now one\"\nspawn \"long-two\"\nspawn \"long-three\"\n"
	if err := os.WriteFile(filepath.Join(e.project, "s.ash"), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd, out, done := e.start("run", "s.ash")
	eventually(t, 30*time.Second, "the second statement", func() bool { return len(e.llm.matching("long-two")) == 1 })
	_ = cmd.Process.Signal(syscall.SIGINT)
	select {
	case code := <-done:
		if code == 0 {
			t.Error("exit code 0 after an interrupt")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("still running 15s after Ctrl-C")
	}
	m := regexp.MustCompile(`rnix resume (\S+), or end it with: rnix kill (\d+)`).FindStringSubmatch(out.String())
	if m == nil {
		t.Fatalf("no hint how to continue the script:\n%s", out)
	}
	eventually(t, 10*time.Second, "script and agent to be paused", func() bool {
		n := 0
		for _, s := range e.states() {
			if s == "suspended" {
				n++
			}
		}
		return n == 2
	})

	if !afterResume {
		e.mustRun("kill", m[2])
		ended()
		return
	}
	e.mustRun("resume", m[1])
	eventually(t, 10*time.Second, "the agent to continue", func() bool { return len(e.llm.matching("long-two")) == 2 })

	// A kill after the resume must end the script, not just the current agent.
	e.mustRun("kill", m[2])
	ended()
}
