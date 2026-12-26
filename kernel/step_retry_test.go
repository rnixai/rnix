package kernel

import (
	gocontext "context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/rnixai/rnix/agents"
	"github.com/rnixai/rnix/drivers/llm"
	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

// scriptedLLM answers each request with what answer returns for it.
type scriptedLLM struct {
	mu       sync.Mutex
	requests []llmRequest
	answer   func(n int, req llmRequest) ([]byte, error)
	resp     []byte
	capture  *vfs.RawCapture
}

func (f *scriptedLLM) Write(_ gocontext.Context, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	var req llmRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return err
	}
	f.requests = append(f.requests, req)
	var err error
	f.resp, err = f.answer(len(f.requests), req)
	return err
}

func (f *scriptedLLM) Read(int) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.resp, nil
}

func (f *scriptedLLM) Close() error { return nil }
func (f *scriptedLLM) Stat() (vfs.FileStat, error) {
	return vfs.FileStat{IsDevice: true, Name: "/dev/llm/claude"}, nil
}
func (f *scriptedLLM) SupportsToolCalling() bool       { return true }
func (f *scriptedLLM) LastRawCapture() *vfs.RawCapture { return f.capture }

// runScripted runs one process against answer and returns it with its exit
// status, step records and events.
func runScripted(t *testing.T, opts SpawnOpts, answer func(n int, req llmRequest) ([]byte, error)) (*Process, ExitStatus, []types.StepRecord, []SyscallEventDisk) {
	t.Helper()
	k, dir := newFailureRawKernel(t, &scriptedLLM{answer: answer}, nil, "claude", "")
	return runOn(t, k, dir, opts)
}

func runOn(t *testing.T, k *KernelImpl, dir string, opts SpawnOpts) (*Process, ExitStatus, []types.StepRecord, []SyscallEventDisk) {
	t.Helper()
	dir = config.GlobalDataDir(dir)
	var agent *agents.AgentInfo
	if opts.FallbackProvider != "" {
		agent = fallbackAgentInfo("claude", "sonnet", "haiku", opts.FallbackProvider)
	}
	pid, err := k.Spawn("do the task", agent, opts)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	proc, _ := k.GetProcess(pid)
	exit := waitDone(t, proc)
	steps, _, err := ReadAllSteps(filepath.Join(dir, "steps", proc.UUID, "steps.jsonl"), 0)
	if err != nil {
		t.Fatalf("read steps: %v", err)
	}
	return proc, exit, steps, readEventsForUUID566(t, dir, proc.UUID)
}

func reasonActions(events []SyscallEventDisk, action string) []SyscallEventDisk {
	var out []SyscallEventDisk
	for _, ev := range events {
		if ev.Syscall == "ReasonStep" && ev.Args["action"] == action {
			out = append(out, ev)
		}
	}
	return out
}

func TestReasonStep_RetryKeepsStepNumber(t *testing.T) {
	_, exit, steps, _ := runScripted(t, SpawnOpts{MaxTurns: 1}, func(n int, _ llmRequest) ([]byte, error) {
		if n <= 2 {
			return nil, errors.New("connection reset by peer")
		}
		return makeCompleteResponse("done", 5), nil
	})
	if exit.Code != 0 {
		t.Fatalf("exit = %+v, want the only step to survive two retries", exit)
	}
	if len(steps) != 1 || steps[0].Step != 1 {
		t.Errorf("steps = %+v, want one step with number 1", steps)
	}
}

func TestReasonStep_MaxTurnsIsAccounted(t *testing.T) {
	resp, _ := json.Marshal(llmResponse{Content: "half of the work", TokensUsed: 70, InputTokens: 50, OutputTokens: 20, CostUSD: 0.5, StopReason: "max_turns"})
	proc, exit, _, _ := runScripted(t, SpawnOpts{MaxCost: 100}, func(int, llmRequest) ([]byte, error) { return resp, nil })
	if exit.Reason != "max_turns_reached" {
		t.Fatalf("exit = %+v", exit)
	}
	if exit.Result != "half of the work" {
		t.Errorf("result = %q, want what the CLI had answered", exit.Result)
	}
	proc.mu.Lock()
	defer proc.mu.Unlock()
	if proc.TokensUsed != 70 || proc.CumInputTokens != 50 || proc.CumOutputTokens != 20 || proc.Budget.UsedCost != 0.5 {
		t.Errorf("tokens=%d in=%d out=%d cost=%v, want 70/50/20/0.5", proc.TokensUsed, proc.CumInputTokens, proc.CumOutputTokens, proc.Budget.UsedCost)
	}
}

// fillingScript makes a few tool calls, so that there is a history to compact, and
// then rejects each regular request as too long until a compaction ran.
func fillingScript(compactAnswer func() ([]byte, error)) (answer func(n int, req llmRequest) ([]byte, error), compactions *int) {
	compactions = new(int)
	return func(n int, req llmRequest) ([]byte, error) {
		switch {
		case req.Intent == "compact":
			*compactions++
			return compactAnswer()
		case *compactions > 0:
			return makeCompleteResponse("done", 5), nil
		case n <= 3:
			return makeToolCallResponse("NoSuchTool", map[string]any{"n": n}, 10), nil
		}
		return nil, llm.NewLLMError("claude", 400, fmt.Errorf("prompt is too long: %w", llm.ErrContextLength))
	}, compactions
}

func TestReasonStep_ContextLengthCompactsOnce(t *testing.T) {
	answer, compactions := fillingScript(func() ([]byte, error) {
		data, _ := json.Marshal(llmResponse{Content: "<summary>so far so good</summary>", TokensUsed: 30, InputTokens: 25, OutputTokens: 5})
		return data, nil
	})
	proc, exit, _, _ := runScripted(t, SpawnOpts{}, answer)
	if exit.Code != 0 || *compactions != 1 {
		t.Fatalf("exit = %+v after %d compactions, want success after 1", exit, *compactions)
	}
	proc.mu.Lock()
	defer proc.mu.Unlock()
	if want := 3*10 + 30 + 5; proc.TokensUsed != want {
		t.Errorf("TokensUsed = %d, want %d including the summary", proc.TokensUsed, want)
	}
}

func TestReasonStep_ContextLengthGivesUpAfterOneCompaction(t *testing.T) {
	compactions, rejected := 0, 0
	_, exit, _, _ := runScripted(t, SpawnOpts{}, func(n int, req llmRequest) ([]byte, error) {
		switch {
		case req.Intent == "compact":
			compactions++
			return makeLLMResponse("<summary>s</summary>", 1), nil
		case n <= 3:
			return makeToolCallResponse("NoSuchTool", map[string]any{"n": n}, 10), nil
		}
		rejected++
		return nil, llm.NewLLMError("claude", 400, fmt.Errorf("prompt is too long: %w", llm.ErrContextLength))
	})
	if exit.Code == 0 || compactions != 1 || rejected != 2 {
		t.Errorf("exit=%+v compactions=%d rejected=%d, want a failure after 1 compaction and 2 rejections", exit, compactions, rejected)
	}
}

func TestAttemptFallback_OpenFailureIsReported(t *testing.T) {
	k, dir := newFailureRawKernel(t, &scriptedLLM{answer: func(int, llmRequest) ([]byte, error) {
		return nil, errors.New(nonTransientErrText)
	}}, nil, "claude", "ghost")
	_, exit, _, events := runOn(t, k, dir, SpawnOpts{FallbackProvider: "ghost", FallbackModel: "m"})
	if exit.Code == 0 {
		t.Fatal("want a failure")
	}
	got := reasonActions(events, "fallback_exhausted")
	if len(got) != 1 || got[0].Args["fallback_device"] != "/dev/llm/ghost" {
		t.Errorf("fallback_exhausted events = %+v, want one for /dev/llm/ghost", got)
	}
}

func TestReasonStep_FallbackIsChargedAtItsOwnPrice(t *testing.T) {
	primary := &scriptedLLM{answer: func(int, llmRequest) ([]byte, error) { return nil, errors.New(nonTransientErrText) }}
	fallback := &scriptedLLM{answer: func(int, llmRequest) ([]byte, error) { return makeCompleteResponse("done", 100), nil }}
	k, dir := newFailureRawKernel(t, primary, fallback, "claude", "cheap")
	k.SetCostPerToken(func(provider string) float64 {
		if provider == "cheap" {
			return 0.01
		}
		return 1
	})
	proc, exit, _, _ := runOn(t, k, dir, SpawnOpts{FallbackProvider: "cheap", FallbackModel: "m", MaxCost: 1000})
	if exit.Code != 0 {
		t.Fatalf("exit = %+v", exit)
	}
	proc.mu.Lock()
	defer proc.mu.Unlock()
	if proc.Budget.UsedCost < 0.99 || proc.Budget.UsedCost > 1.01 {
		t.Errorf("cost = %v, want 100 tokens at 0.01", proc.Budget.UsedCost)
	}
}

func TestReasonStep_KernelToolsAreRecorded(t *testing.T) {
	plan := makePlanResponse([]string{"look", "act"}, "because", 10)
	_, exit, steps, _ := runScripted(t, SpawnOpts{}, func(n int, _ llmRequest) ([]byte, error) {
		if n == 1 {
			return plan, nil
		}
		return makeCompleteResponse("done", 5), nil
	})
	if exit.Code != 0 {
		t.Fatalf("exit = %+v", exit)
	}
	if len(steps) != 2 || steps[0].Action != "plan" || len(steps[0].ToolCalls) != 1 {
		t.Fatalf("steps = %+v, want a plan step with its call, then complete", steps)
	}
	if call := steps[0].ToolCalls[0]; !strings.Contains(call.Input, "look") || call.Result == "" {
		t.Errorf("plan call = %+v, want its input and answer", call)
	}
}

func TestReasonStep_RepeatedKernelToolIsALoop(t *testing.T) {
	calls := 0
	_, exit, _, events := runScripted(t, SpawnOpts{LoopThreshold: 3, CoarseLoopThreshold: -1, MaxTurns: 30}, func(n int, _ llmRequest) ([]byte, error) {
		calls = n
		if n <= 4 { // two other steps in between must not count as the same action
			return makePlanResponse([]string{fmt.Sprint("step ", n)}, "r", 1), nil
		}
		return makePlanResponse([]string{"the same"}, "r", 1), nil
	})
	_ = exit
	var detected bool
	for _, ev := range events {
		detected = detected || ev.Syscall == "LoopDetected"
	}
	if !detected {
		t.Errorf("no LoopDetected event after %d calls", calls)
	}
}

func TestBatchAction(t *testing.T) {
	rec := func(paths ...string) (out []types.ToolCallRecord) {
		for _, p := range paths {
			out = append(out, types.ToolCallRecord{Path: p})
		}
		return out
	}
	tests := []struct {
		calls []types.ToolCallRecord
		want  string
	}{
		{rec("/dev/fs"), "tool_call"},
		{rec("plan"), "plan"},
		{rec("plan", "/dev/fs"), "tool_call"},
		{rec("spawn", "spawn"), "spawn"},
		{rec("discover_skill"), "tool_call"},
		{rec(""), "tool_call"},
	}
	for _, tt := range tests {
		if got := batchAction(tt.calls); got != tt.want {
			t.Errorf("batchAction(%v) = %q, want %q", tt.calls, got, tt.want)
		}
	}
}

func TestBuildCompactLLMCall_RawCaptureAndUsage(t *testing.T) {
	summary, _ := json.Marshal(llmResponse{Content: "", TokensUsed: 30, InputTokens: 25, OutputTokens: 5, CostUSD: 0.25})
	answer, compactions := fillingScript(func() ([]byte, error) { return summary, nil }) // an empty summary is rejected
	k, dir := newFailureRawKernel(t, &scriptedLLM{
		answer:  answer,
		capture: &vfs.RawCapture{Kind: "api", Request: map[string]any{"body": "x"}, Response: map[string]any{"status": 200}},
	}, nil, "claude", "")
	proc, _, _, _ := runOn(t, k, dir, SpawnOpts{MaxCost: 100})
	if *compactions != 1 {
		t.Fatalf("compactions = %d", *compactions)
	}
	var found []vfs.RawCapture
	for _, rec := range rawRecordsFor(t, config.GlobalDataDir(dir), proc.UUID) {
		if rec.Purpose == "compact" {
			found = append(found, rec)
		}
	}
	if len(found) != 1 || found[0].Outcome != "error" || found[0].Step != 4 {
		t.Errorf("compact records = %+v, want one failed record in step 4", found)
	}
	proc.mu.Lock()
	defer proc.mu.Unlock()
	if proc.CumInputTokens != 25 || proc.CumOutputTokens != 5 || proc.Budget.UsedCost != 0.25 {
		t.Errorf("in=%d out=%d cost=%v, want the rejected summary to be charged", proc.CumInputTokens, proc.CumOutputTokens, proc.Budget.UsedCost)
	}
}

func TestReadRawForStep_PrefersTheStepsOwnCall(t *testing.T) {
	path := writeRawLines(t, `{"step":1,"kind":"api"}`+"\n"+`{"step":1,"kind":"api","purpose":"compact"}`+"\n"+`{"step":2,"kind":"api","purpose":"compact"}`+"\n")
	for step, want := range map[int]string{1: "", 2: "compact"} {
		rec, _, err := ReadRawForStepWithErrors(path, step)
		if err != nil || rec == nil || rec.Purpose != want {
			t.Errorf("step %d: rec=%+v err=%v, want purpose %q", step, rec, err, want)
		}
	}
}
