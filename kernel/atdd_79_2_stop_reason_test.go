package kernel

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	rnixctx "github.com/rnixai/rnix/context"
	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

// Story 79.2 — kernel side: stop_reason lands in steps.jsonl, abnormal values
// emit one StopReason event per step, and behaviour is otherwise unchanged.

func TestATDD_79_2_ClassifyStopReason(t *testing.T) {
	cases := map[string]string{
		// normal → no event
		"": "", "end_turn": "", "stop_sequence": "", "tool_use": "", "stop": "",
		"tool_calls": "", "function_call": "", "STOP": "", "FINISH_REASON_UNSPECIFIED": "",
		"max_turns": "",
		// truncated
		"max_tokens": "truncated", "length": "truncated",
		"model_context_window_exceeded": "truncated", "MAX_TOKENS": "truncated",
		// refusal
		"refusal": "refusal", "content_filter": "refusal", "SAFETY": "refusal",
		"RECITATION": "refusal", "BLOCKLIST": "refusal", "PROHIBITED_CONTENT": "refusal",
		"SPII": "refusal", "IMAGE_SAFETY": "refusal", "IMAGE_PROHIBITED_CONTENT": "refusal",
		"IMAGE_RECITATION": "refusal",
		// incomplete
		"insufficient_system_resource": "incomplete", "aborted": "incomplete",
		"pause_turn": "incomplete", "MALFORMED_FUNCTION_CALL": "incomplete",
		"UNEXPECTED_TOOL_CALL": "incomplete",
		// fail-open: anything unseen is surfaced, not swallowed
		"weird_new_reason": "unknown",
	}
	for in, want := range cases {
		if got := classifyStopReason(in); got != want {
			t.Errorf("classifyStopReason(%q) = %q, want %q", in, got, want)
		}
	}
}

func completeWithStopReason(stopReason string) []byte {
	resp := llmResponse{
		TokensUsed: 30,
		StopReason: stopReason,
		ToolCalls: []llmToolCall{{
			ID: "call_complete", Name: "Complete", Input: map[string]any{"result": "partial"},
		}},
	}
	data, _ := json.Marshal(resp)
	return data
}

// runOneStep spawns a process whose single LLM step returns stopReason, waits
// for it, and returns its events and the raw steps.jsonl content.
func runOneStep(t *testing.T, stopReason string) ([]types.SyscallEvent, string) {
	t.Helper()
	reg := vfs.NewDeviceRegistry()
	seq := &sequenceLLMFile{responses: [][]byte{completeWithStopReason(stopReason)}}
	_ = reg.Register("/dev/llm/claude", func(_ string, _ vfs.OpenFlag, _ string) (vfs.VFSFile, error) {
		return seq, nil
	})
	k := NewKernel(vfs.NewVFS(reg), rnixctx.NewManager(), nil)
	defer k.Shutdown()
	_, projBaseDir := TestSetupDataDir(t, k)

	pid, err := k.Spawn("stop reason test", nil, SpawnOpts{
		ProjectConfig: &config.ProjectConfig{ProjectDir: testProjectDir},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	proc, _ := k.GetProcess(pid)
	proc.mu.Lock()
	ch := proc.DebugChan
	proc.mu.Unlock()
	eventsCh := make(chan []types.SyscallEvent, 1)
	go func() { eventsCh <- collectEvents(ch) }()

	exit, err := k.Wait(pid)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	// AC4: behaviour unchanged — a truncated/refused step still completes.
	if exit.Code != 0 {
		t.Fatalf("exit code = %d (%s), want 0 — stop_reason must not change behaviour", exit.Code, exit.Reason)
	}
	var events []types.SyscallEvent
	select {
	case events = <-eventsCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timeout collecting events")
	}
	data, err := os.ReadFile(filepath.Join(projBaseDir, "steps", proc.UUID, "steps.jsonl"))
	if err != nil {
		t.Fatalf("read steps.jsonl: %v", err)
	}
	return events, string(data)
}

func TestATDD_79_2_Truncated_EventAndStepRecord(t *testing.T) {
	events, steps := runOneStep(t, "max_tokens")

	ev := findEvent(events, "StopReason")
	if ev == nil {
		t.Fatal("no StopReason event for max_tokens")
	}
	if ev.Args["stop_reason"] != "max_tokens" || ev.Args["class"] != "truncated" {
		t.Errorf("StopReason event args = %#v, want stop_reason=max_tokens class=truncated", ev.Args)
	}
	if n := len(findEvents(events, "StopReason")); n != 1 {
		t.Errorf("StopReason events = %d, want exactly 1 per step", n)
	}
	if !strings.Contains(steps, `"stop_reason":"max_tokens"`) {
		t.Errorf("steps.jsonl missing stop_reason:\n%s", steps)
	}
}

func TestATDD_79_2_Normal_NoEventButRecorded(t *testing.T) {
	events, steps := runOneStep(t, "end_turn")
	if ev := findEvent(events, "StopReason"); ev != nil {
		t.Errorf("normal end_turn must not emit StopReason: %#v", ev.Args)
	}
	if !strings.Contains(steps, `"stop_reason":"end_turn"`) {
		t.Errorf("steps.jsonl should still record the verbatim value:\n%s", steps)
	}
}

func TestATDD_79_2_Unknown_FailOpen(t *testing.T) {
	events, _ := runOneStep(t, "weird_new_reason")
	ev := findEvent(events, "StopReason")
	if ev == nil || ev.Args["class"] != "unknown" {
		t.Fatalf("unknown stop_reason must surface as class=unknown, got %#v", ev)
	}
}
