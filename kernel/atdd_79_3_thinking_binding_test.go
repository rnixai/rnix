package kernel

import (
	gocontext "context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	rnixctx "github.com/rnixai/rnix/context"
	"github.com/rnixai/rnix/drivers/llm"
	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

// Story 79.3 — kernel side: latch the process to drop_block on a prefix-check
// 400, resend once, never loop, persist across resume.

// bindingLLMFile fails the first len(writeErrs) writes with the given errors,
// records every request's thinking_binding, and answers reads with Complete.
type bindingLLMFile struct {
	mu        sync.Mutex
	writeErrs []error
	writes    int
	bindings  []string
	dropped   int // ThinkingDropped reported on the successful response
}

func (f *bindingLLMFile) Write(_ gocontext.Context, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	var req llmRequest
	_ = json.Unmarshal(data, &req)
	f.bindings = append(f.bindings, req.ThinkingBinding)
	i := f.writes
	f.writes++
	if i < len(f.writeErrs) && f.writeErrs[i] != nil {
		return f.writeErrs[i]
	}
	return nil
}

func (f *bindingLLMFile) Read(int) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	resp := llmResponse{Content: "summary", TokensUsed: 10, ThinkingDropped: f.dropped, ToolCalls: []llmToolCall{{
		ID: "call_complete", Name: "Complete", Input: map[string]any{"result": "done"},
	}}}
	b, _ := json.Marshal(resp)
	return b, nil
}
func (f *bindingLLMFile) Close() error                { return nil }
func (f *bindingLLMFile) Stat() (vfs.FileStat, error) { return vfs.FileStat{IsDevice: true}, nil }
func (f *bindingLLMFile) SupportsToolCalling() bool   { return true }

func mismatchErr() error {
	return llm.NewLLMError("a", 400, fmt.Errorf("messages.1.content.0: Invalid signature in thinking block. The block is bound to a different conversation.: %w",
		llm.ErrThinkingBindingMismatch))
}

func runBinding(t *testing.T, f *bindingLLMFile) (ExitStatus, []types.SyscallEvent, *Process) {
	t.Helper()
	reg := vfs.NewDeviceRegistry()
	_ = reg.Register("/dev/llm/claude", func(string, vfs.OpenFlag, string) (vfs.VFSFile, error) { return f, nil })
	k := NewKernel(vfs.NewVFS(reg), rnixctx.NewManager(), nil)
	t.Cleanup(k.Shutdown)
	TestSetupDataDir(t, k)

	pid, err := k.Spawn("binding test", nil, SpawnOpts{
		ProjectConfig: &config.ProjectConfig{ProjectDir: testProjectDir},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	proc, _ := k.GetProcess(pid)
	proc.mu.Lock()
	ch := proc.DebugChan
	proc.mu.Unlock()
	evCh := make(chan []types.SyscallEvent, 1)
	go func() { evCh <- collectEvents(ch) }()
	exit, err := k.Wait(pid)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	select {
	case evs := <-evCh:
		return exit, evs, proc
	case <-time.After(5 * time.Second):
		t.Fatal("timeout collecting events")
	}
	return exit, nil, proc
}

func TestATDD_79_3_Kernel_LatchAndRetryOnce(t *testing.T) {
	f := &bindingLLMFile{writeErrs: []error{mismatchErr()}}
	exit, evs, proc := runBinding(t, f)
	if exit.Code != 0 {
		t.Fatalf("exit = %d (%s), want recovery to completion", exit.Code, exit.Reason)
	}
	if len(f.bindings) != 2 || f.bindings[0] != "" || f.bindings[1] != llm.ThinkingBindingDropBlock {
		t.Errorf("request bindings = %q, want [\"\" \"drop_block\"]", f.bindings)
	}
	latched := 0
	for _, e := range findEvents(evs, "ThinkingBinding") {
		if e.Args["action"] == "drop_block_latched" {
			latched++
		}
	}
	if latched != 1 {
		t.Errorf("drop_block_latched events = %d, want 1", latched)
	}
	// The binding retry must not consume the transient-retry budget.
	for _, e := range findEvents(evs, "ReasonStep") {
		if e.Args["action"] == "transient_retry" {
			t.Errorf("binding retry must not be counted as transient_retry: %v", e.Args)
		}
	}
	if !proc.GetThinkingBindingDrop() {
		t.Error("latch must stay set")
	}
}

// A second mismatch while latched must end the process, not loop.
func TestATDD_79_3_Kernel_SecondMismatchIsTerminal(t *testing.T) {
	f := &bindingLLMFile{writeErrs: []error{mismatchErr(), mismatchErr(), mismatchErr(), mismatchErr()}}
	exit, _, _ := runBinding(t, f)
	if exit.Code == 0 {
		t.Fatal("process must not complete when drop_block does not clear the mismatch")
	}
	if len(f.bindings) != 2 {
		t.Errorf("requests = %d, want 2 (one latch retry, then terminal)", len(f.bindings))
	}
}

// A latched process builds drop_block requests. (Request wiring is covered
// deterministically by LatchAndRetryOnce's second request; resume restoration
// by the end-to-end resume tests. Setting the latch after Spawn would race the
// first request.)
func TestATDD_79_3_Kernel_ThinkingBindingFor(t *testing.T) {
	p := &Process{}
	if got := thinkingBindingFor(p); got != "" {
		t.Errorf("unlatched = %q, want empty", got)
	}
	p.SetThinkingBindingDrop(true)
	if got := thinkingBindingFor(p); got != llm.ThinkingBindingDropBlock {
		t.Errorf("latched = %q, want drop_block", got)
	}
}

func TestATDD_79_3_Kernel_DroppedEvent(t *testing.T) {
	f := &bindingLLMFile{dropped: 3}
	_, evs, _ := runBinding(t, f)
	var got *types.SyscallEvent
	for _, e := range findEvents(evs, "ThinkingBinding") {
		if e.Args["action"] == "dropped" {
			got = &e
		}
	}
	if got == nil || fmt.Sprint(got.Args["count"]) != "3" {
		t.Errorf("want ThinkingBinding dropped event with count=3, got %#v", got)
	}
}

// Unrelated errors are not handled by the latch.
func TestATDD_79_3_Kernel_OtherErrorsUntouched(t *testing.T) {
	k := &KernelImpl{}
	p := &Process{}
	if k.latchThinkingBindingDrop(p, 1, "reason", errors.New("boom")) || p.GetThinkingBindingDrop() {
		t.Error("non-mismatch error must not latch")
	}
}

// AC6: persisted on purpose through both resume sources (disk + checkpoint).
func TestATDD_79_3_LatchPersistsAcrossResume(t *testing.T) {
	disk := procInfoToDisk(vfs.ProcInfo{ThinkingBindingDrop: true})
	b, _ := json.Marshal(disk)
	var back procInfoDisk
	_ = json.Unmarshal(b, &back)
	if !procInfoFromDisk(back).ThinkingBindingDrop {
		t.Error("procInfoDisk round-trip lost thinking_binding_drop")
	}

	p := &Process{ThinkingBindingDrop: true}
	cp := buildCheckpointData(p, 1, nil, 0)
	b, _ = json.Marshal(cp)
	var cpBack CheckpointData
	_ = json.Unmarshal(b, &cpBack)
	if !cpBack.ProcState.ThinkingBindingDrop {
		t.Error("checkpoint round-trip lost thinking_binding_drop")
	}
}

// Compact sends a different system prompt, so on Claude 5.x every thinking
// block in history fails the prefix check. The compact call must latch and
// resend once with drop_block — not fail (which would trip the 71.4 latch).
func TestATDD_79_3_Compact_LatchAndResend(t *testing.T) {
	f := &bindingLLMFile{writeErrs: []error{mismatchErr()}}
	reg := vfs.NewDeviceRegistry()
	_ = reg.Register("/dev/llm/claude", func(string, vfs.OpenFlag, string) (vfs.VFSFile, error) { return f, nil })
	ctxMgr := rnixctx.NewManager()
	k := NewKernel(vfs.NewVFS(reg), ctxMgr, nil)
	t.Cleanup(k.Shutdown)

	cid, _ := ctxMgr.CtxAlloc(10)
	proc := NewProcess(0, "compact binding", nil)
	proc.CtxID = cid
	proc.PrimaryDevice = "/dev/llm/claude"
	proc.CompactTimeout = 5 * time.Second
	proc.toolMap = map[string]toolMapping{}
	if err := proc.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if _, err := k.BuildCompactLLMCall(proc)("system", nil); err != nil {
		t.Fatalf("compact must recover from a prefix-check mismatch, got %v", err)
	}
	if len(f.bindings) != 2 || f.bindings[0] != "" || f.bindings[1] != llm.ThinkingBindingDropBlock {
		t.Errorf("compact request bindings = %q, want [\"\" \"drop_block\"]", f.bindings)
	}
	if !proc.GetThinkingBindingDrop() {
		t.Error("compact mismatch must latch the process (next reasonStep request uses drop_block)")
	}
	// A latched process sends drop_block on its next compact straight away.
	if _, err := k.BuildCompactLLMCall(proc)("system", nil); err != nil {
		t.Fatal(err)
	}
	if got := f.bindings[len(f.bindings)-1]; got != llm.ThinkingBindingDropBlock {
		t.Errorf("latched compact binding = %q, want drop_block", got)
	}
}

// AC6 end to end (a): a real mismatch writes the latch into proc-info.json
// through the real GetProcInfo → SaveProcInfo path.
func TestATDD_79_3_LatchWrittenToProcInfoJSON(t *testing.T) {
	f := &bindingLLMFile{writeErrs: []error{mismatchErr()}}
	reg := vfs.NewDeviceRegistry()
	_ = reg.Register("/dev/llm/claude", func(string, vfs.OpenFlag, string) (vfs.VFSFile, error) { return f, nil })
	k := NewKernel(vfs.NewVFS(reg), rnixctx.NewManager(), nil)
	t.Cleanup(k.Shutdown)
	_, baseDir := TestSetupDataDir(t, k)

	pid, err := k.Spawn("binding persist", nil, SpawnOpts{
		ProjectConfig: &config.ProjectConfig{ProjectDir: testProjectDir},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	proc, _ := k.GetProcess(pid)
	if exit, err := k.Wait(pid); err != nil || exit.Code != 0 {
		t.Fatalf("Wait: exit=%+v err=%v", exit, err)
	}
	data, err := os.ReadFile(filepath.Join(baseDir, "steps", proc.UUID, "proc-info.json"))
	if err != nil {
		t.Fatalf("read proc-info.json: %v", err)
	}
	if !strings.Contains(string(data), `"thinking_binding_drop": true`) {
		t.Errorf("proc-info.json missing the latch:\n%s", data)
	}
}

// AC6 end to end (b): disk-path resume restores the latch.
func TestATDD_79_3_DiskResumeRestoresLatch(t *testing.T) {
	k, baseDir, park := setupDeniedResumeKernel(t)
	uuid := "binding-disk-aaaa-bbbb-000000000001"
	writeTestStepsAndMeta(t, baseDir, uuid, 3, "")
	overwriteProcInfoFields(t, baseDir, uuid, map[string]any{"thinking_binding_drop": true})

	result, err := k.ResumeWithOpts(uuid, ResumeOpts{Fork: false})
	if err != nil {
		t.Fatalf("Resume (disk path): %v", err)
	}
	proc, ok := k.GetProcess(result.PID)
	if !ok {
		t.Fatalf("resumed PID %d not in procTable", result.PID)
	}
	if !proc.GetThinkingBindingDrop() {
		t.Error("disk resume lost the drop_block latch")
	}
	park.releaseAll()
	cleanupResumedProc(t, k, result.PID)
}

// AC6 end to end (c): checkpoint-path resume restores the latch.
func TestATDD_79_3_CheckpointResumeRestoresLatch(t *testing.T) {
	k, baseDir, park := setupDeniedResumeKernel(t)
	uuid := "binding-ckpt-aaaa-bbbb-000000000001"
	stepsDir := filepath.Join(baseDir, "steps", uuid)
	if err := os.MkdirAll(stepsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cp := &CheckpointData{
		Version:         CheckpointVersion,
		UUID:            uuid,
		LastStep:        3,
		Timestamp:       time.Now(),
		ContextSnapshot: json.RawMessage(`{"system_prompt":"s","messages":[{"role":"user","content":"hi"}],"max_size":64}`),
		ProcState: CheckpointProcState{
			PID:                 types.PID(99),
			Provider:            "claude",
			Model:               "claude-opus-5-5",
			AllowedDevices:      []string{"/dev/fs"},
			Intent:              "checkpoint binding resume",
			EnvSnapshot:         map[string]string{"HOME": os.Getenv("HOME")},
			ThinkingBindingDrop: true,
		},
	}
	if err := writeCheckpoint(stepsDir, cp); err != nil {
		t.Fatalf("writeCheckpoint: %v", err)
	}
	result, err := k.Resume(uuid)
	if err != nil {
		t.Fatalf("Resume (checkpoint path): %v", err)
	}
	proc, ok := k.GetProcess(result.PID)
	if !ok {
		t.Fatalf("resumed PID %d not in procTable", result.PID)
	}
	if !proc.GetThinkingBindingDrop() {
		t.Error("checkpoint resume lost the drop_block latch")
	}
	park.releaseAll()
	cleanupResumedProc(t, k, result.PID)
}

// The mismatch is never transient, even when the (changeable) message text
// happens to contain a keyword the substring fallbacks match.
func TestATDD_79_3_MismatchNeverTransient(t *testing.T) {
	err := llm.NewLLMError("a", 400, fmt.Errorf("The block is bound to a different conversation. The upstream connection timeout changed: %w",
		llm.ErrThinkingBindingMismatch))
	if isTransientLLMError(err) {
		t.Errorf("mismatch must be vetoed as permanent regardless of wording: %v", err)
	}
}
