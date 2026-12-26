package kernel

import (
	gocontext "context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	rnixctx "github.com/rnixai/rnix/context"
	"github.com/rnixai/rnix/drivers/llm"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

func spawnAndWait(t *testing.T, k *KernelImpl, opts SpawnOpts) (*Process, ExitStatus) {
	t.Helper()
	pid, err := k.Spawn("job", nil, opts)
	if err != nil {
		t.Fatal(err)
	}
	proc, _ := k.GetProcess(pid)
	return proc, <-proc.Done
}

// A tool that is still running when the session breaks off is the step one
// needs most afterwards.
func TestBrokenCLISessionRecordsRunningTool(t *testing.T) {
	k := compatKernel(t, compatClaude(`cat >/dev/null
echo '{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t1","name":"Bash","input":{}}}}'
echo '{"type":"assistant","message":{"id":"m1","role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"make all"}}]}}'
exit 1`))
	proc, exit := spawnAndWait(t, k, SpawnOpts{})
	if exit.Code == 0 {
		t.Fatalf("exit = %+v", exit)
	}
	for _, step := range readStepsForUUID566(t, k.ResolveStepBaseDir(proc), proc.UUID) {
		if step.Action == "Bash" && strings.Contains(step.ToolInput, "make all") {
			return
		}
	}
	t.Error("the running tool call was not recorded")
}

func TestStreamEndSeparatesThinkingBlocks(t *testing.T) {
	h := newSubagent566Harness(t, "/dev/llm/openai")
	for range 3 {
		h.feed(map[string]any{"type": "thinking", "content": "hm"})
		h.feed(map[string]any{"type": "done"})
	}
	n := 0
	for _, ev := range drainEvents(h.tk.proc.DebugChan) {
		if ev.Syscall == "DriverThinking" && ev.Args["subtype"] == "aggregate" {
			n++
		}
		if ev.Syscall == "DriverEvent" {
			t.Errorf("the end of the stream was recorded as an event: %v", ev.Args)
		}
	}
	if n != 3 {
		t.Errorf("%d thinking blocks, want one per answer (3)", n)
	}
}

func TestParallelCallsGetTheirOwnResult(t *testing.T) {
	h := newSubagent566Harness(t, "/dev/llm/cursor")
	call := func(id, phase, result string) {
		h.feed(map[string]any{"type": "tool_call", "content": phase, "subtype": phase, "tool": "shell",
			"call_id": id, "command": "run " + id, "result": result})
	}
	call("a", "started", "")
	call("b", "started", "")
	call("a", "completed", "out a")
	call("unknown", "completed", "out x")
	call("b", "completed", "out b")
	got := map[string]string{}
	for _, step := range h.tk.readSteps(t) {
		got[step.ToolInput] = step.ToolResult
	}
	if len(got) != 2 || got["run a"] != "out a" || got["run b"] != "out b" {
		t.Errorf("results = %v", got)
	}
}

func TestOnlyInitFramesAreDriverInit(t *testing.T) {
	h := newSubagent566Harness(t, "/dev/llm/claude")
	h.feed(map[string]any{"type": "system", "subtype": "init"})
	h.feed(map[string]any{"type": "system", "subtype": "api_retry", "error": "overloaded"})
	var got []string
	for _, ev := range drainEvents(h.tk.proc.DebugChan) {
		if strings.HasPrefix(ev.Syscall, "Driver") {
			sub, _ := ev.Args["subtype"].(string)
			got = append(got, ev.Syscall+" "+sub)
		}
	}
	if !slices.Equal(got, []string{"DriverInit init", "DriverSystem api_retry"}) {
		t.Errorf("events = %q", got)
	}
}

func TestMaxStepsReachesCLIAgents(t *testing.T) {
	var calls [][]string
	k := compatKernel(t, llm.NewClaudeCliDriver(llm.WithCommandBuilder(func(ctx gocontext.Context, _ string, args ...string) *exec.Cmd {
		if slices.Contains(args, "--help") {
			return exec.CommandContext(ctx, "echo", "--permission-mode")
		}
		calls = append(calls, args)
		return exec.CommandContext(ctx, "sh", "-c", `cat >/dev/null; echo '{"type":"result","subtype":"error_max_turns","is_error":true}'`)
	})))
	proc, exit := spawnAndWait(t, k, SpawnOpts{MaxTurns: 3})
	if exit.Code != ExitSuspended || exit.Reason != "max_turns_reached" {
		t.Errorf("exit = %+v", exit)
	}
	if len(calls) != 1 || !strings.Contains(strings.Join(calls[0], " "), "--max-turns 3") {
		t.Errorf("calls = %q, want one with --max-turns 3", calls)
	}
	if slices.Contains(eventNames(drainEvents(proc.DebugChan)), "MaxStepsNotEnforced") {
		t.Error("warned although the limit is enforced")
	}
}

func TestMaxStepsWarningForCLIsWithoutLimit(t *testing.T) {
	for _, max := range []int{0, 3} {
		k := compatKernel(t, llm.NewCodexCliDriver(llm.CodexWithCommandBuilder(func(ctx gocontext.Context, _ string, _ ...string) *exec.Cmd {
			return exec.CommandContext(ctx, "sh", "-c", `cat >/dev/null
echo '{"type":"item.completed","item":{"id":"1","type":"agent_message","text":"ok"}}'
echo '{"type":"turn.completed"}'`)
		})))
		proc, exit := spawnAndWait(t, k, SpawnOpts{MaxTurns: max})
		if exit.Code != 0 {
			t.Errorf("exit = %+v", exit)
		}
		if got := slices.Contains(eventNames(drainEvents(proc.DebugChan)), "MaxStepsNotEnforced"); got != (max > 0) {
			t.Errorf("max steps %d: warning = %v", max, got)
		}
	}
}

func TestCLIPromptLeavesOutDeviceInstructions(t *testing.T) {
	k := compatKernel(t, compatClaude(compatClaudeResult))
	proc, _ := spawnAndWait(t, k, SpawnOpts{SystemPrompt: "MY RULES"})
	prompt := proc.GetFinalSystemPrompt()
	for _, absent := range []string{"/dev/fs", "/dev/shell", "# Spawning Sub-Processes", "# Function Result Clearing", "allowed device list"} {
		if strings.Contains(prompt, absent) {
			t.Errorf("the prompt of a CLI provider mentions %q", absent)
		}
	}
	for _, present := range []string{"MY RULES", "# System", "prompt injection", "# Environment"} {
		if !strings.Contains(prompt, present) {
			t.Errorf("the prompt lacks %q", present)
		}
	}
	api := NewProcess(0, "x", nil)
	api.DriverType = llm.DriverOpenAI
	if p := registerSections(api, k, "").Build(); !strings.Contains(p, "/dev/fs") || !strings.Contains(p, "# Spawning Sub-Processes") {
		t.Error("API providers lost their device instructions")
	}
}

func TestCodexSubagentsAppearWhileRunning(t *testing.T) {
	tk := newObserveTestKernel(t)
	dir := filepath.Join(t.TempDir(), "today")
	tr := newCodexRolloutTracker(tk.k, tk.proc, tk.baseDir, "parent", dir)
	tr.start()
	defer tr.stop()

	lines := codexRolloutLines624("parent")
	lines = lines[:len(lines)-1]
	writeCodexRolloutFixture624(t, dir, "rollout-other.jsonl", codexRolloutLines624("someone else")...)
	writeCodexRolloutFixture624(t, dir, "rollout-sub.jsonl", lines...)
	for deadline := time.Now().Add(10 * time.Second); len(syntheticChildren566(tk.k, tk.proc.UUID)) == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the subagent never appeared")
		}
	}
	tr.stop()
	children := syntheticChildren566(tk.k, tk.proc.UUID)
	if len(children) != 1 || children[0].State != types.StateDead {
		t.Errorf("children = %+v", children)
	}
}

func TestCodexRolloutIsReadIncrementally(t *testing.T) {
	tk := newObserveTestKernel(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout-sub.jsonl")
	tr := newCodexRolloutTracker(tk.k, tk.proc, tk.baseDir, "parent", dir)
	add := func(tr *codexRolloutTracker, text string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(text)
		_ = f.Close()
		_ = tr.scanOnce()
	}
	steps := func() (inputs []string) {
		t.Helper()
		children := syntheticChildren566(tk.k, tk.proc.UUID)
		if len(children) != 1 {
			t.Fatalf("children = %d", len(children))
		}
		for _, s := range readStepsForUUID566(t, tk.baseDir, children[0].UUID) {
			inputs = append(inputs, s.ToolInput+"="+s.ToolResult)
		}
		return inputs
	}
	call := func(id string) string {
		return `{"timestamp":"2026-07-04T03:36:21Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","input":"` + id + `","call_id":"` + id + `"}}
{"timestamp":"2026-07-04T03:36:22Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"` + id + `","output":[{"type":"input_text","text":"out"}]}}
`
	}
	complete := `{"timestamp":"2026-07-04T03:36:23Z","type":"event_msg","payload":{"type":"task_complete","last_agent_message":"report"}}` + "\n"

	// Codex is still writing the first line.
	meta := codexRolloutLines624("parent")[0]
	add(tr, meta[:40])
	add(tr, meta[40:]+"\n")
	add(tr, call("one"))
	add(tr, complete)
	if got := steps(); !slices.Equal(got, []string{"one=out"}) {
		t.Errorf("steps = %q", got)
	}
	if child := syntheticChildren566(tk.k, tk.proc.UUID)[0]; child.State != types.StateDead || child.Result != "report" {
		t.Errorf("child = %+v", child)
	}

	// The parent gives the finished subagent more work.
	add(tr, `{"type":"event_msg","payload":{"type":"token_count"}}`+"\n")
	add(tr, call("two"))
	add(tr, complete)
	if got := steps(); !slices.Equal(got, []string{"one=out", "two=out"}) {
		t.Errorf("steps = %q", got)
	}

	// A continued parent thread must not record the same work twice.
	again := newCodexRolloutTracker(tk.k, tk.proc, tk.baseDir, "parent", dir)
	_ = again.scanOnce()
	add(again, call("three"))
	again.finalizeAll()
	if got := steps(); !slices.Equal(got, []string{"one=out", "two=out", "three=out"}) {
		t.Errorf("steps = %q", got)
	}
}

func TestCodexRolloutFollowsMidnight(t *testing.T) {
	tk := newObserveTestKernel(t)
	before, after := t.TempDir(), t.TempDir()
	tr := newCodexRolloutTracker(tk.k, tk.proc, tk.baseDir, "parent", before)
	tr.dirForNow = func(time.Time) string { return after }
	writeCodexRolloutFixture624(t, after, "rollout-sub.jsonl", codexRolloutLines624("parent")...)
	_ = tr.scanOnce()
	if n := len(syntheticChildren566(tk.k, tk.proc.UUID)); n != 1 {
		t.Errorf("children = %d, want 1", n)
	}
}

func TestLargeIntegersSurviveTheKernel(t *testing.T) {
	const big = `{"id":9007199254740993}`
	var resp llmResponse
	if err := json.Unmarshal([]byte(`{"tool_calls":[{"id":"c","name":"X","input":`+big+`}]}`), &resp); err != nil {
		t.Fatal(err)
	}
	stored, _ := json.Marshal(rnixctx.Message{Role: "assistant", ToolCalls: []rnixctx.ToolCall{{ID: "c", Name: "X", Input: resp.ToolCalls[0].Input}}})
	var msg rnixctx.Message
	if err := json.Unmarshal(stored, &msg); err != nil {
		t.Fatal(err)
	}
	if got, _ := json.Marshal(msg.ToolCalls[0].Input); string(got) != big {
		t.Errorf("input = %s, want %s", got, big)
	}
}

// failingToolLLM asks for an unknown tool and keeps the requests.
type failingToolLLM struct {
	requests []llm.LLMRequest
}

func (f *failingToolLLM) Write(_ gocontext.Context, data []byte) error {
	var req llm.LLMRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return err
	}
	f.requests = append(f.requests, req)
	return nil
}

func (f *failingToolLLM) Read(int) ([]byte, error) {
	if len(f.requests) == 1 {
		return makeToolCallResponseWithCost("NoSuchTool", map[string]any{}, 10, 0), nil
	}
	return []byte(`{"content":"done","tokens_used":10}`), nil
}

func (f *failingToolLLM) Close() error { return nil }
func (f *failingToolLLM) Stat() (vfs.FileStat, error) {
	return vfs.FileStat{Name: "/dev/llm/claude", IsDevice: true}, nil
}

func TestFailedToolCallIsMarkedInTheRequest(t *testing.T) {
	file := &failingToolLLM{}
	reg := vfs.NewDeviceRegistry()
	_ = reg.Register("/dev/llm/claude", func(string, vfs.OpenFlag, string) (vfs.VFSFile, error) { return file, nil })
	k := NewKernel(vfs.NewVFS(reg), rnixctx.NewManager(), nil)
	defer k.Shutdown()
	spawnAndWait(t, k, SpawnOpts{})
	if len(file.requests) < 2 {
		t.Fatalf("%d requests", len(file.requests))
	}
	for _, m := range file.requests[1].Messages {
		if m.Role == "tool" {
			if !m.IsError {
				t.Errorf("tool message not marked as failed: %+v", m)
			}
			return
		}
	}
	t.Error("no tool message in the second request")
}
