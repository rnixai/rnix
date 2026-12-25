package kernel

import (
	gocontext "context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rnixai/rnix/agents"
	rnixctx "github.com/rnixai/rnix/context"
	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/skills"
	"github.com/rnixai/rnix/vfs"
)

// These tests stop a process, bring it back (in place, with `rnix resume`, or
// after a daemon restart) and check that it continues where it was.

// fidelityLLM records every request. answer returns the response, or nil to hold
// the request until it is cancelled or release is called.
type fidelityLLM struct {
	mu         sync.Mutex
	reqs       []llmRequest
	answer     func(n int, r llmRequest) []byte
	parked     chan int
	driverType string
}

func newFidelityLLM(answer func(n int, r llmRequest) []byte) *fidelityLLM {
	return &fidelityLLM{answer: answer, parked: make(chan int, 32)}
}

func (l *fidelityLLM) request(t *testing.T, n int) llmRequest {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if n > len(l.reqs) {
		t.Fatalf("request #%d was not sent (have %d)", n, len(l.reqs))
	}
	return l.reqs[n-1]
}

func (l *fidelityLLM) waitParked(t *testing.T) int {
	t.Helper()
	select {
	case n := <-l.parked:
		return n
	case <-time.After(10 * time.Second):
		t.Fatal("no request is being held")
		return 0
	}
}

type fidelityLLMFile struct {
	llm  *fidelityLLM
	mu   sync.Mutex
	resp []byte
}

func (f *fidelityLLMFile) Write(ctx gocontext.Context, data []byte) error {
	var r llmRequest
	if err := json.Unmarshal(data, &r); err != nil {
		return err
	}
	f.llm.mu.Lock()
	f.llm.reqs = append(f.llm.reqs, r)
	n := len(f.llm.reqs)
	f.llm.mu.Unlock()
	resp := f.llm.answer(n, r)
	if resp == nil {
		f.llm.parked <- n
		<-ctx.Done()
		return ctx.Err()
	}
	f.mu.Lock()
	f.resp = resp
	f.mu.Unlock()
	return nil
}

func (f *fidelityLLMFile) Read(int) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.resp, nil
}
func (f *fidelityLLMFile) Close() error { return nil }
func (f *fidelityLLMFile) Stat() (vfs.FileStat, error) {
	return vfs.FileStat{IsDevice: true, Name: "claude", DevicePath: "/dev/llm/claude"}, nil
}
func (f *fidelityLLMFile) SupportsToolCalling() bool { return true }
func (f *fidelityLLMFile) DriverType() string        { return f.llm.driverType }

func (f *fidelityLLMFile) SetStreamHandler(func(map[string]any)) {}

type fidelityEnv struct {
	dataDir, base string
	project       *config.ProjectConfig
	llm           *fidelityLLM
}

func newFidelityEnv(t *testing.T, answer func(n int, r llmRequest) []byte) *fidelityEnv {
	t.Helper()
	proj, data := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(proj, "AGENTS.md"), []byte("PROJECT-RULES"), 0o644); err != nil {
		t.Fatal(err)
	}
	return &fidelityEnv{
		dataDir: data,
		base:    config.ProjectDataDir(data, proj),
		project: &config.ProjectConfig{ProjectDir: proj},
		llm:     newFidelityLLM(answer),
	}
}

func fidelityAgent() *agents.AgentInfo {
	noPlanning := false
	return &agents.AgentInfo{
		Manifest: agents.AgentManifest{
			Name: "auditor", Planning: &noPlanning, StepTimeout: "17m", MaxCost: 3.5,
			LoopThreshold: 7, CoarseLoopThreshold: -1,
			Models: agents.AgentModels{Fallback: "backup-model", FallbackProvider: "backup"},
		},
		Instructions: "AGENT-INSTRUCTIONS",
		Skills: []*skills.SkillInfo{{
			Manifest: skills.SkillManifest{Name: "audit-skill", Description: "d"},
			Body:     "SKILL-BODY",
		}},
	}
}

// kernel starts a daemon on the environment's data directory. Periodic
// checkpoints are off, so only what a suspend writes is available.
func (e *fidelityEnv) kernel(t *testing.T) *KernelImpl {
	t.Helper()
	reg := vfs.NewDeviceRegistry()
	open := func(string, vfs.OpenFlag, string) (vfs.VFSFile, error) { return &fidelityLLMFile{llm: e.llm}, nil }
	_ = reg.Register("/dev/llm/claude", open)
	_ = reg.Register("/dev/llm/backup", open)
	registerMockTool(reg, "/dev/echo", func(string, vfs.OpenFlag, string) (vfs.VFSFile, error) {
		return &mockToolFile{readData: []byte("echo-ok")}, nil
	})
	k := NewKernel(vfs.NewVFS(reg), rnixctx.NewManager(), nil)
	k.SetDataDir(e.dataDir)
	k.SetSkillLoader(func(string) (*skills.SkillInfo, error) { return fidelityAgent().Skills[0], nil })
	k.SetProjectConfigLoader(func(string) (*config.ProjectConfig, error) { return e.project, nil })
	k.SetCheckpointConfig(CheckpointConfig{IntervalSteps: 1000, IntervalSeconds: 100000})
	t.Cleanup(k.Shutdown)
	return k
}

func (e *fidelityEnv) restart(t *testing.T, old *KernelImpl) *KernelImpl {
	t.Helper()
	old.Shutdown()
	k := e.kernel(t)
	_ = k.LoadHistory()
	if _, err := k.LoadSuspendedFromDisk(); err != nil {
		t.Fatal(err)
	}
	return k
}

func (e *fidelityEnv) spawn(t *testing.T, k *KernelImpl, intent string, agent *agents.AgentInfo, opts SpawnOpts) *Process {
	t.Helper()
	opts.ProjectConfig = e.project
	if opts.MaxTurns == 0 {
		opts.MaxTurns = 50
	}
	pid, err := k.Spawn(intent, agent, opts)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := k.GetProcess(pid)
	return p
}

func waitEnded(t *testing.T, p *Process) ExitStatus {
	t.Helper()
	select {
	case <-p.TerminatedCh():
	case <-time.After(10 * time.Second):
		t.Fatalf("pid %d did not end (state %s)", p.PID, p.GetState())
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return *p.Exit
}

func echoCall(n int) []byte { return makeToolCallResponse("/dev/echo", map[string]any{"n": n}, 1) }

// toolResults returns the tool messages and fails on unanswered tool calls,
// which providers reject.
func toolResults(t *testing.T, r llmRequest) []string {
	t.Helper()
	var out []string
	open := map[string]bool{}
	for _, m := range r.Messages {
		if m.Role == rnixctx.RoleTool {
			delete(open, m.ToolCallID)
			out = append(out, m.Content)
			continue
		}
		if len(open) > 0 {
			t.Fatalf("unanswered tool calls before a %s message: %v", m.Role, open)
		}
		for _, tc := range m.ToolCalls {
			open[tc.ID] = true
		}
	}
	if len(open) > 0 {
		t.Fatalf("request ends with unanswered tool calls: %v", open)
	}
	return out
}

func TestResumeFidelity_SameRequestAfterEveryKindOfResume(t *testing.T) {
	const held = 8
	for _, mode := range []string{"in-place", "rnix resume", "shutdown and restart", "suspend and restart"} {
		t.Run(mode, func(t *testing.T) {
			e := newFidelityEnv(t, func(n int, _ llmRequest) []byte {
				switch {
				case n == held:
					return nil
				case n > held:
					return makeLLMResponse("done", 1)
				}
				return echoCall(n)
			})
			k := e.kernel(t)
			p := e.spawn(t, k, "do the audit", fidelityAgent(), SpawnOpts{})
			e.llm.waitParked(t)

			resumed := p
			switch mode {
			case "in-place":
				if _, err := k.SuspendSubtree(p.PID); err != nil {
					t.Fatal(err)
				}
				if _, _, err := k.ResumeSubtree(p.PID); err != nil {
					t.Fatal(err)
				}
			default:
				if mode != "shutdown and restart" {
					if _, err := k.SuspendSubtree(p.PID); err != nil {
						t.Fatal(err)
					}
				}
				if mode != "rnix resume" {
					k = e.restart(t, k)
				}
				res, err := k.ResumeWithOpts(p.UUID, ResumeOpts{})
				if err != nil {
					t.Fatal(err)
				}
				if res.ResumedFromStep != held {
					t.Errorf("resumed from step %d, want %d", res.ResumedFromStep, held)
				}
				resumed, _ = k.GetProcess(res.PID)
			}
			waitEnded(t, resumed)

			before, after := e.llm.request(t, held), e.llm.request(t, held+1)
			if before.SystemPrompt != after.SystemPrompt {
				t.Errorf("system prompt changed: %d bytes before, %d after", len(before.SystemPrompt), len(after.SystemPrompt))
			}
			for _, want := range []string{"AGENT-INSTRUCTIONS", "PROJECT-RULES"} {
				if !strings.Contains(after.SystemPrompt, want) {
					t.Errorf("system prompt lost %q", want)
				}
			}
			mb, _ := json.Marshal(before.Messages)
			ma, _ := json.Marshal(after.Messages)
			if string(mb) != string(ma) {
				t.Errorf("messages changed:\nbefore %s\nafter  %s", mb, ma)
			}
			tb, _ := json.Marshal(before.Tools)
			ta, _ := json.Marshal(after.Tools)
			if len(before.Tools) != len(after.Tools) || len(tb) != len(ta) {
				t.Errorf("tools changed: %d before, %d after", len(before.Tools), len(after.Tools))
			}
			if len(after.Skills) != 1 || after.Skills[0].Body != "SKILL-BODY" {
				t.Errorf("skill bodies lost: %+v", after.Skills)
			}
			meta, err := os.ReadFile(filepath.Join(e.base, "steps", p.UUID, "process-meta.json"))
			if err != nil || !strings.Contains(string(meta), "AGENT-INSTRUCTIONS") {
				t.Errorf("process-meta.json lost the prompt (err %v)", err)
			}
		})
	}
}

func TestResumeFidelity_LaunchSettingsSurvive(t *testing.T) {
	for _, restart := range []bool{false, true} {
		e := newFidelityEnv(t, func(int, llmRequest) []byte { return nil })
		k := e.kernel(t)
		p := e.spawn(t, k, "work", fidelityAgent(), SpawnOpts{
			MaxTokens: 123456, CompactThreshold: 61, GracePeriod: 42 * time.Second,
		})
		e.llm.waitParked(t)
		if _, err := k.SuspendSubtree(p.PID); err != nil {
			t.Fatal(err)
		}
		if restart {
			k = e.restart(t, k)
		}
		res, err := k.ResumeWithOpts(p.UUID, ResumeOpts{})
		if err != nil {
			t.Fatal(err)
		}
		e.llm.waitParked(t)
		r, _ := k.GetProcess(res.PID)
		r.mu.Lock()
		if r.StepTimeout != 17*time.Minute {
			t.Errorf("StepTimeout = %v", r.StepTimeout)
		}
		if r.Budget.MaxTokens != 123456 || r.Budget.MaxCost != 3.5 {
			t.Errorf("Budget = %+v", r.Budget)
		}
		if r.LoopThreshold != 7 || r.CoarseLoopThreshold != -1 {
			t.Errorf("loop thresholds = %d/%d", r.LoopThreshold, r.CoarseLoopThreshold)
		}
		if r.CompactThreshold != 61 || r.GracePeriod != 42*time.Second {
			t.Errorf("CompactThreshold = %v GracePeriod = %v", r.CompactThreshold, r.GracePeriod)
		}
		if r.PlanningEnabled || r.FeatureFlags.Planning {
			t.Error("planning: false was lost")
		}
		if r.FallbackModel != "backup-model" || r.FallbackDevice != "/dev/llm/backup" {
			t.Errorf("fallback = %q via %q", r.FallbackModel, r.FallbackDevice)
		}
		if r.AgentTemplate != p.AgentTemplate || r.AgentTemplate == "" {
			t.Errorf("AgentTemplate = %q, want %q", r.AgentTemplate, p.AgentTemplate)
		}
		r.mu.Unlock()
	}
}

func TestResumeFidelity_InPlaceResumeDoesNotRepeatSteps(t *testing.T) {
	e := newFidelityEnv(t, func(n int, _ llmRequest) []byte {
		if n == 3 || n == 8 {
			return nil
		}
		if n >= 10 {
			return makeLLMResponse("done", 1)
		}
		return echoCall(n)
	})
	k := e.kernel(t)
	p := e.spawn(t, k, "work", nil, SpawnOpts{})
	e.llm.waitParked(t)
	_, _ = k.SuspendSubtree(p.PID)
	res, err := k.ResumeWithOpts(p.UUID, ResumeOpts{}) // sets ResumedFromStep
	if err != nil {
		t.Fatal(err)
	}
	e.llm.waitParked(t)
	r, _ := k.GetProcess(res.PID)
	done := r.LastCompletedStep.Load()
	r.mu.Lock()
	r.ResumedFromStep = 3 // whatever a pause path leaves here
	r.mu.Unlock()
	if err := k.Suspend(r.PID); err != nil {
		t.Fatal(err)
	}
	if err := k.resumeOneForSubtreeMode(r, false); err != nil {
		t.Fatal(err)
	}
	waitEnded(t, r)
	recs, _, err := ReadAllSteps(filepath.Join(e.base, "steps", p.UUID, "steps.jsonl"), 0)
	if err != nil {
		t.Fatal(err)
	}
	// Ten requests, two of them held and asked again: eight steps. Fewer means
	// the loop restarted at an old number and overwrote records.
	if len(recs) != 8 || recs[len(recs)-1].Step != 8 {
		t.Fatalf("%d steps recorded, want 8 (completed before pause: %d)", len(recs), done)
	}
}

// parentChild scripts a parent that spawns one child; the child's first request
// is held.
func parentChild(t *testing.T) (*fidelityEnv, *KernelImpl, *Process, *Process) {
	t.Helper()
	var mu sync.Mutex
	childAsked := 0
	e := newFidelityEnv(t, func(_ int, r llmRequest) []byte {
		if r.Intent == "child work" {
			mu.Lock()
			defer mu.Unlock()
			if childAsked++; childAsked == 1 {
				return nil
			}
			return makeLLMResponse("CHILD-RESULT", 1)
		}
		if len(r.Messages) > 1 {
			return makeLLMResponse("parent done", 1)
		}
		return makeToolCallResponse("Agent", map[string]any{"intent": "child work"}, 1)
	})
	k := e.kernel(t)
	parent := e.spawn(t, k, "parent work", nil, SpawnOpts{})
	e.llm.waitParked(t)
	child, ok := k.GetProcess(parent.GetChildren()[0])
	if !ok {
		t.Fatal("no child")
	}
	return e, k, parent, child
}

func (e *fidelityEnv) checkParentGotResult(t *testing.T) {
	t.Helper()
	e.llm.mu.Lock()
	last := e.llm.reqs[len(e.llm.reqs)-1]
	spawns := 0
	for _, r := range e.llm.reqs {
		if r.Intent == "child work" {
			spawns++
		}
	}
	e.llm.mu.Unlock()
	if last.Intent != "parent work" {
		t.Fatalf("last request is %q, want the parent's", last.Intent)
	}
	if res := toolResults(t, last); len(res) != 1 || !strings.Contains(res[0], "CHILD-RESULT") {
		t.Errorf("parent's tool results = %q, want the child's result", res)
	}
	if spawns != 2 {
		t.Errorf("child asked %d times, want 2 (held, then resumed): it was spawned again", spawns)
	}
}

func TestResumeFidelity_ParentKeepsWaitingForItsChild(t *testing.T) {
	t.Run("in-place", func(t *testing.T) {
		e, k, parent, _ := parentChild(t)
		if _, err := k.SuspendSubtree(parent.PID); err != nil {
			t.Fatal(err)
		}
		if _, _, err := k.ResumeSubtree(parent.PID); err != nil {
			t.Fatal(err)
		}
		if exit := waitEnded(t, parent); exit.Code != 0 {
			t.Fatalf("parent exit = %+v", exit)
		}
		e.checkParentGotResult(t)
	})
	t.Run("rnix resume of the parent", func(t *testing.T) {
		e, k, parent, _ := parentChild(t)
		if _, err := k.SuspendSubtree(parent.PID); err != nil {
			t.Fatal(err)
		}
		res, err := k.ResumeWithOpts(parent.UUID, ResumeOpts{})
		if err != nil {
			t.Fatal(err)
		}
		np, _ := k.GetProcess(res.PID)
		waitEnded(t, np)
		e.checkParentGotResult(t)
	})
	t.Run("rnix resume of the child", func(t *testing.T) {
		e, k, parent, child := parentChild(t)
		if _, err := k.SuspendSubtree(child.PID); err != nil {
			t.Fatal(err)
		}
		res, err := k.ResumeWithOpts(child.UUID, ResumeOpts{})
		if err != nil {
			t.Fatal(err)
		}
		if np, ok := k.GetProcess(res.PID); ok {
			go func() { <-np.Done; k.Reap(np.PID) }() // as the IPC handler does
		}
		waitEnded(t, parent)
		e.checkParentGotResult(t)
	})
	t.Run("daemon restart", func(t *testing.T) {
		e, k, parent, _ := parentChild(t)
		k = e.restart(t, k)
		if n := k.AutoResumeDaemonShutdown(); n != 2 {
			t.Errorf("auto-resumed %d processes, want 2", n)
		}
		np, ok := k.GetProcessByUUID(parent.UUID)
		if !ok {
			t.Fatal("parent not loaded")
		}
		waitEnded(t, np)
		e.checkParentGotResult(t)
	})
	t.Run("fork does not adopt the child", func(t *testing.T) {
		e, k, parent, _ := parentChild(t)
		if _, err := k.SuspendSubtree(parent.PID); err != nil {
			t.Fatal(err)
		}
		res, err := k.ResumeWithOpts(parent.UUID, ResumeOpts{Fork: true})
		if err != nil {
			t.Fatal(err)
		}
		np, _ := k.GetProcess(res.PID)
		waitEnded(t, np)
		e.llm.mu.Lock()
		last := e.llm.reqs[len(e.llm.reqs)-1]
		e.llm.mu.Unlock()
		if got := toolResults(t, last); len(got) != 1 || !strings.Contains(got[0], "interrupted") {
			t.Errorf("fork's tool results = %q", got)
		}
	})
}

func TestResumeFidelity_SuccessfulSpawnIsRecorded(t *testing.T) {
	e := newFidelityEnv(t, func(_ int, r llmRequest) []byte {
		if r.Intent == "child work" {
			return makeLLMResponse("CHILD-RESULT", 1)
		}
		if len(r.Messages) > 1 {
			return makeLLMResponse("parent done", 1)
		}
		return makeToolCallResponse("Agent", map[string]any{"intent": "child work"}, 1)
	})
	k := e.kernel(t)
	p := e.spawn(t, k, "parent work", nil, SpawnOpts{})
	waitEnded(t, p)
	recs, _, err := ReadAllSteps(filepath.Join(e.base, "steps", p.UUID, "steps.jsonl"), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 || recs[0].Action != "spawn" || !strings.Contains(recs[0].ToolResult, "CHILD-RESULT") ||
		!strings.Contains(string(recs[0].Messages), "CHILD-RESULT") {
		t.Errorf("records = %+v, want the spawn step with its result, then the answer", recs)
	}
}

// A crash leaves the last periodic checkpoint behind newer step records.
func TestResumeFidelity_NewerStepsBeatOlderCheckpoint(t *testing.T) {
	const held = 7
	e := newFidelityEnv(t, func(n int, _ llmRequest) []byte {
		if n == held {
			return nil
		}
		if n > held {
			return makeLLMResponse("done", 1)
		}
		return echoCall(n)
	})
	k := e.kernel(t)
	k.SetCheckpointConfig(CheckpointConfig{IntervalSteps: 4, IntervalSeconds: 100000})
	p := e.spawn(t, k, "work", nil, SpawnOpts{})
	e.llm.waitParked(t)
	dir := filepath.Join(e.base, "steps", p.UUID)
	// Checkpoints are written in the background.
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(dir, "checkpoint.json")); err == nil {
			break
		}
	}
	crash := map[string][]byte{}
	for _, name := range []string{"checkpoint.json", "steps.jsonl", "proc-info.json", "process-meta.json"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("a crash now would leave no %s: %v", name, err)
		}
		crash[name] = data
	}
	k.Shutdown()
	for name, data := range crash {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	k2 := e.kernel(t)
	res, err := k2.ResumeWithOpts(p.UUID, ResumeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	np, _ := k2.GetProcess(res.PID)
	waitEnded(t, np)
	if got, want := len(e.llm.request(t, held+1).Messages), len(e.llm.request(t, held).Messages); got != want {
		t.Errorf("resumed with %d messages, want %d", got, want)
	}
}

func TestResumeFidelity_ForkFromStepWithCheckpoint(t *testing.T) {
	e := newFidelityEnv(t, func(n int, _ llmRequest) []byte {
		if n == 5 {
			return nil
		}
		if n > 5 {
			return makeLLMResponse("done", 1)
		}
		return echoCall(n)
	})
	k := e.kernel(t)
	k.SetCheckpointConfig(CheckpointConfig{IntervalSteps: 3, IntervalSeconds: 100000})
	p := e.spawn(t, k, "work", nil, SpawnOpts{})
	e.llm.waitParked(t)
	_, _ = k.SuspendSubtree(p.PID)
	res, err := k.ResumeWithOpts(p.UUID, ResumeOpts{Fork: true, FromStep: 2})
	if err != nil {
		t.Fatal(err)
	}
	np, _ := k.GetProcess(res.PID)
	waitEnded(t, np)
	if got := toolResults(t, e.llm.request(t, 6)); len(got) != 2 {
		t.Errorf("fork from step 2 carries %d tool results, want 2", len(got))
	}
}

func TestResumeFidelity_CorruptCheckpointFallsBackToSteps(t *testing.T) {
	e := newFidelityEnv(t, func(n int, _ llmRequest) []byte {
		if n == 4 {
			return nil
		}
		if n > 4 {
			return makeLLMResponse("done", 1)
		}
		return echoCall(n)
	})
	k := e.kernel(t)
	p := e.spawn(t, k, "work", nil, SpawnOpts{})
	e.llm.waitParked(t)
	_, _ = k.SuspendSubtree(p.PID)
	if err := os.WriteFile(filepath.Join(e.base, "steps", p.UUID, "checkpoint.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := k.ResumeWithOpts(p.UUID, ResumeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	np, _ := k.GetProcess(res.PID)
	waitEnded(t, np)
	if got := toolResults(t, e.llm.request(t, 5)); len(got) != 3 {
		t.Errorf("%d tool results after resume, want 3", len(got))
	}
}

func TestResumeFidelity_SuspendedBeforeFirstStep(t *testing.T) {
	e := newFidelityEnv(t, func(n int, _ llmRequest) []byte {
		if n == 1 {
			return nil
		}
		return makeLLMResponse("done", 1)
	})
	k := e.kernel(t)
	p := e.spawn(t, k, "the task", nil, SpawnOpts{})
	e.llm.waitParked(t)
	k = e.restart(t, k)
	res, err := k.ResumeWithOpts(p.UUID, ResumeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	np, _ := k.GetProcess(res.PID)
	waitEnded(t, np)
	msgs := e.llm.request(t, 2).Messages
	if len(msgs) != 1 || msgs[0].Content != "the task" {
		t.Errorf("messages = %+v, want just the task", msgs)
	}
}

// overBudget scripts a process whose second request exceeds a 100-token budget.
// Compaction requests carry no tools.
func overBudget(compact func() []byte) func(int, llmRequest) []byte {
	var mu sync.Mutex
	step := 0
	return func(_ int, r llmRequest) []byte {
		if len(r.Tools) == 0 {
			return compact()
		}
		mu.Lock()
		defer mu.Unlock()
		step++
		switch step {
		case 1:
			return echoCall(1)
		case 2:
			return makeToolCallResponseWithInput("/dev/echo", map[string]any{"n": 2}, 1, 500)
		}
		return makeLLMResponse("done", 1)
	}
}

func TestResumeFidelity_ContextFullCompactsAndContinues(t *testing.T) {
	summary := func() []byte { return makeLLMResponse("SUMMARY of the work so far", 1) }
	e := newFidelityEnv(t, overBudget(summary))
	k := e.kernel(t)
	p := e.spawn(t, k, "work", nil, SpawnOpts{ContextBudget: 100})
	if exit := waitEnded(t, p); exit.Code != 0 {
		t.Fatalf("exit = %+v, want the process to compact and finish", exit)
	}
}

func TestResumeFidelity_ContextFullInPlaceResumeCompacts(t *testing.T) {
	var mu sync.Mutex
	fail := true
	e := newFidelityEnv(t, overBudget(func() []byte {
		mu.Lock()
		defer mu.Unlock()
		if fail {
			return makeLLMResponse("", 1) // an empty summary is rejected
		}
		return makeLLMResponse("SUMMARY of the work so far", 1)
	}))
	k := e.kernel(t)
	p := e.spawn(t, k, "work", nil, SpawnOpts{ContextBudget: 100})
	deadline := time.Now().Add(10 * time.Second)
	for p.GetState() != types.StateSuspended {
		if time.Now().After(deadline) {
			t.Fatalf("state = %s, want suspended", p.GetState())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := p.GetSuspendReason(); got != "context_full" {
		t.Fatalf("suspend reason = %q", got)
	}
	mu.Lock()
	fail = false
	mu.Unlock()
	if _, _, err := k.ResumeSubtree(p.PID); err != nil {
		t.Fatal(err)
	}
	waitEnded(t, p)
	e.llm.mu.Lock()
	last := e.llm.reqs[len(e.llm.reqs)-1]
	e.llm.mu.Unlock()
	b, _ := json.Marshal(last.Messages)
	if !strings.Contains(string(b), "SUMMARY of the work so far") {
		t.Errorf("resumed without compacting: %s", b)
	}
}

func TestResumeFidelity_CLIProviderGetsNewInputAndWarning(t *testing.T) {
	e := newFidelityEnv(t, func(n int, _ llmRequest) []byte { return makeLLMResponse("FIRST-ANSWER", 1) })
	e.llm.driverType = "claude-cli"
	k := e.kernel(t)
	p := e.spawn(t, k, "the task", nil, SpawnOpts{})
	waitEnded(t, p)
	k.Reap(p.PID)
	if got := e.llm.request(t, 1).Intent; got != "the task" {
		t.Fatalf("a fresh spawn must send the intent unchanged, got %q", got)
	}
	res, err := k.ResumeWithOpts(p.UUID, ResumeOpts{NewInput: "SECOND-QUESTION"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Warning == "" {
		t.Error("no warning that the CLI session starts over")
	}
	np, _ := k.GetProcess(res.PID)
	waitEnded(t, np)
	got := e.llm.request(t, 2).Intent
	for _, want := range []string{"the task", "FIRST-ANSWER", "SECOND-QUESTION"} {
		if !strings.Contains(got, want) {
			t.Errorf("intent %q lacks %q", got, want)
		}
	}
	if np.Intent != "the task" {
		t.Errorf("stored intent changed to %q", np.Intent)
	}
}

func TestResumeFidelity_OlderCheckpointNeverReplacesNewer(t *testing.T) {
	dir := t.TempDir()
	p := NewProcess(0, "x", nil)
	older, newer := p.checkpointSeq.Add(1), p.checkpointSeq.Add(1)
	mk := func(step int) *CheckpointData {
		return &CheckpointData{Version: CheckpointVersion, UUID: p.UUID, LastStep: step, ContextSnapshot: json.RawMessage("{}")}
	}
	if err := errors.Join(p.storeCheckpoint(dir, mk(9), newer), p.storeCheckpoint(dir, mk(5), older)); err != nil {
		t.Fatal(err)
	}
	cp, err := readCheckpoint(dir)
	if err != nil || cp.LastStep != 9 {
		t.Fatalf("checkpoint step = %v (err %v), want 9", cp, err)
	}
}
