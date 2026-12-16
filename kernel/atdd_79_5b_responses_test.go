package kernel

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	rnixctx "github.com/rnixai/rnix/context"
	"github.com/rnixai/rnix/drivers/llm"
	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

const (
	b5Reasoning = `{"type":"reasoning","id":"rs_b5","summary":[{"type":"summary_text","text":"need the tool"}],"encrypted_content":"ENC_B5_SECRET"}`
	b5Call      = `{"type":"function_call","id":"fc_b5","call_id":"call_b5","name":"/dev/tools/echo","arguments":"{}","status":"completed"}`
)

func b5Usage() string {
	return `"usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":0},"output_tokens":5,"output_tokens_details":{"reasoning_tokens":3},"total_tokens":15}`
}

// b5Server: the first request gets reasoning + function_call, every later one
// a plain-text answer. All request bodies are recorded.
type b5Server struct {
	*httptest.Server
	mu     sync.Mutex
	bodies []string
}

func newB5Server(t *testing.T) *b5Server {
	s := &b5Server{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.bodies = append(s.bodies, string(b))
		n := len(s.bodies)
		s.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		var final string
		if n == 1 {
			final = `{"id":"r1","object":"response","status":"completed","model":"gpt-5.5","output":[` + b5Reasoning + `,` + b5Call + `],` + b5Usage() + `}`
		} else {
			final = `{"id":"r2","object":"response","status":"completed","model":"gpt-5.5","output":[` +
				`{"type":"message","id":"msg_b5","role":"assistant","status":"completed","content":[{"type":"output_text","text":"done","annotations":[]}]}],` + b5Usage() + `}`
			_, _ = io.WriteString(w, `data: {"type":"response.output_text.delta","item_id":"msg_b5","output_index":0,"content_index":0,"delta":"done","sequence_number":1}`+"\n\n")
		}
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"sequence_number\":2,\"response\":%s}\n\n", final)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *b5Server) body(i int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i >= len(s.bodies) {
		return ""
	}
	return s.bodies[i]
}

func (s *b5Server) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.bodies)
}

func newB5Kernel(t *testing.T, srv *b5Server, toolRuns *atomic.Int32) (*KernelImpl, string) {
	drv := llm.NewOpenAIResponsesDriver("oai", llm.WithOpenAIBaseURL(srv.URL), llm.WithOpenAIKey("sk-test"), llm.WithOpenAIModel("gpt-5.5"))
	reg := vfs.NewDeviceRegistry()
	_ = reg.Register("/dev/llm/claude", llm.FileFactory(drv, "/dev/llm/claude", ""))
	registerMockTool(reg, "/dev/tools/echo", func(string, vfs.OpenFlag, string) (vfs.VFSFile, error) {
		toolRuns.Add(1)
		return &mockToolFile{readData: []byte("echo-result")}, nil
	})
	k := NewKernel(vfs.NewVFS(reg), rnixctx.NewManager(), nil)
	t.Cleanup(k.Shutdown)
	_, baseDir := TestSetupDataDir(t, k)
	return k, baseDir
}

func waitExit(t *testing.T, k *KernelImpl, pid types.PID) ExitStatus {
	t.Helper()
	type res struct {
		exit ExitStatus
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		e, err := k.Wait(pid)
		ch <- res{e, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("Wait: %v", r.err)
		}
		return r.exit
	case <-time.After(20 * time.Second):
		t.Fatal("process did not exit")
	}
	return ExitStatus{}
}

// inputItems decodes a request body's input array as raw JSON items.
func inputItems(t *testing.T, body string) []string {
	t.Helper()
	var req struct {
		Input []json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("decode request: %v\n%s", err, body)
	}
	out := make([]string, len(req.Input))
	for i, it := range req.Input {
		out[i] = string(it)
	}
	return out
}

func itemType(t *testing.T, raw string) string {
	var h struct {
		Type string `json:"type"`
		Role string `json:"role"`
	}
	_ = json.Unmarshal([]byte(raw), &h)
	if h.Type == "" && h.Role != "" {
		return "message:" + h.Role
	}
	return h.Type
}

// AC7: a full tool round trip through the real driver, VFS file and
// reasonStep. The second request must echo the reasoning item (with its
// encrypted content) and the function_call verbatim and in order, followed by
// the function_call_output; the tool runs exactly once.
func TestATDD_79_5b_KernelToolRoundTrip(t *testing.T) {
	srv := newB5Server(t)
	var toolRuns atomic.Int32
	k, _ := newB5Kernel(t, srv, &toolRuns)
	pid, err := k.Spawn("use the echo tool", nil, SpawnOpts{ProjectConfig: &config.ProjectConfig{ProjectDir: testProjectDir}, MaxTurns: 5})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	exit := waitExit(t, k, pid)
	if exit.Code != 0 || srv.count() != 2 {
		t.Fatalf("exit=%+v requests=%d", exit, srv.count())
	}
	if n := toolRuns.Load(); n != 1 {
		t.Errorf("tool ran %d times, want 1", n)
	}
	if !strings.Contains(srv.body(0), `"tools":[`) || !strings.Contains(srv.body(0), `"strict":false`) {
		t.Errorf("first request must declare tools with strict:false: %.400s", srv.body(0))
	}
	items := inputItems(t, srv.body(1))
	var types []string
	for _, it := range items {
		types = append(types, itemType(t, it))
	}
	want := []string{"message:user", "reasoning", "function_call", "function_call_output"}
	if strings.Join(types, ",") != strings.Join(want, ",") {
		t.Fatalf("second request item order = %v, want %v", types, want)
	}
	if items[1] != b5Reasoning {
		t.Errorf("reasoning item not echoed verbatim:\n got %s\nwant %s", items[1], b5Reasoning)
	}
	if items[2] != b5Call {
		t.Errorf("function_call item not echoed verbatim:\n got %s\nwant %s", items[2], b5Call)
	}
	if !strings.Contains(items[3], `"call_id":"call_b5"`) || !strings.Contains(items[3], "echo-result") {
		t.Errorf("function_call_output = %s", items[3])
	}
	if !strings.Contains(srv.body(1), `"include":["reasoning.encrypted_content"]`) {
		t.Error("include reasoning.encrypted_content missing")
	}
}

// AC6: the archived items survive resume byte for byte, on both the
// checkpoint path and the disk (proc-info) path.
func TestATDD_79_5b_ResumeReplaysByteIdentical(t *testing.T) {
	for _, path := range []string{"checkpoint", "disk"} {
		t.Run(path, func(t *testing.T) {
			srv := newB5Server(t)
			var toolRuns atomic.Int32
			k, baseDir := newB5Kernel(t, srv, &toolRuns)
			pid, err := k.Spawn("use the echo tool", nil, SpawnOpts{ProjectConfig: &config.ProjectConfig{ProjectDir: testProjectDir}, MaxTurns: 5})
			if err != nil {
				t.Fatalf("Spawn: %v", err)
			}
			proc, _ := k.GetProcess(pid)
			uuid := proc.UUID
			if exit := waitExit(t, k, pid); exit.Code != 0 {
				t.Fatalf("first run exit=%+v", exit)
			}
			before := inputItems(t, srv.body(1))

			stepsDir := filepath.Join(baseDir, "steps", uuid)
			cp := filepath.Join(stepsDir, "checkpoint.json")
			_, cpErr := os.Stat(cp)
			_ = cpErr
			_ = os.Remove(cp) // a completed process leaves none; the checkpoint path is built below
			if path == "checkpoint" {
				writeB5Checkpoint(t, stepsDir, uuid)
			}
			res, err := k.ResumeWithOpts(uuid, ResumeOpts{})
			if err != nil {
				t.Fatalf("Resume: %v", err)
			}
			waitExit(t, k, res.PID)
			if srv.count() < 3 {
				t.Fatalf("resumed process sent no request (count=%d)", srv.count())
			}
			after := inputItems(t, srv.body(2))
			if len(after) < len(before) {
				t.Fatalf("resumed request lost history: %d < %d items", len(after), len(before))
			}
			// Anchor to the fixture, not only to the first run: both runs go
			// through the same pipeline, so before==after alone would pass if
			// that pipeline dropped the archive.
			if len(after) < 3 || after[1] != b5Reasoning || after[2] != b5Call {
				t.Fatalf("resumed request does not replay the archived items verbatim: %v", after)
			}
			for i := 1; i < len(before); i++ { // [0] is the user intent
				if after[i] != before[i] {
					t.Errorf("item %d changed across resume:\n before %s\n after  %s", i, before[i], after[i])
				}
			}
			if n := toolRuns.Load(); n != 1 {
				t.Errorf("resume must not re-run the tool: ran %d times", n)
			}
		})
	}
}

// writeB5Checkpoint writes a checkpoint whose context holds an archived
// Responses turn, so resume goes through checkpoint deserialization (a
// completed process leaves no checkpoint of its own).
func writeB5Checkpoint(t *testing.T, stepsDir, uuid string) {
	t.Helper()
	msgs := []map[string]any{
		{"role": "user", "content": "use the echo tool"},
		{"role": "assistant", "content": "", "tool_calls": []map[string]any{{"id": "call_b5", "name": "/dev/tools/echo", "input": map[string]any{}}},
			"reasoning_blocks": []map[string]any{
				{"type": "openai_item", "thinking": "need the tool", "data": b5Reasoning},
				{"type": "openai_item", "data": b5Call},
			}},
		{"role": "tool", "content": "echo-result", "tool_call_id": "call_b5"},
	}
	snap, _ := json.Marshal(map[string]any{"system_prompt": "s", "messages": msgs})
	cp := &CheckpointData{
		Version: CheckpointVersion, UUID: uuid, LastStep: 2, Timestamp: time.Now(),
		ContextSnapshot: snap,
		ProcState: CheckpointProcState{
			PID: 99, Provider: "claude", Model: "gpt-5.5", AllowedDevices: []string{"/dev/tools/echo"},
			Intent: "use the echo tool", EnvSnapshot: map[string]string{"HOME": os.Getenv("HOME")},
		},
	}
	if err := writeCheckpoint(stepsDir, cp); err != nil {
		t.Fatalf("writeCheckpoint: %v", err)
	}
}

// AC6 compact: a real compact through the real driver over a history holding
// an archived Responses turn. Compact uses its own system prompt and sends no
// tools, yet the archived items must replay verbatim and in order, and the
// summary must land.
func TestATDD_79_5b_CompactReplaysArchive(t *testing.T) {
	var mu sync.Mutex
	var body string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		body = string(b)
		mu.Unlock()
		final := `{"id":"rc","object":"response","status":"completed","model":"gpt-5.5","output":[` +
			`{"type":"message","id":"msg_c","role":"assistant","status":"completed","content":[{"type":"output_text","text":"SUMMARY_B5","annotations":[]}]}],` + b5Usage() + `}`
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.output_text.delta","item_id":"msg_c","output_index":0,"content_index":0,"delta":"SUMMARY_B5","sequence_number":1}`+"\n\n")
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"sequence_number\":2,\"response\":%s}\n\n", final)
	}))
	defer ts.Close()

	drv := llm.NewOpenAIResponsesDriver("oai", llm.WithOpenAIBaseURL(ts.URL), llm.WithOpenAIKey("sk-test"), llm.WithOpenAIModel("gpt-5.5"))
	reg := vfs.NewDeviceRegistry()
	_ = reg.Register("/dev/llm/claude", llm.FileFactory(drv, "/dev/llm/claude", ""))
	ctxMgr := rnixctx.NewManager()
	k := NewKernel(vfs.NewVFS(reg), ctxMgr, nil)
	t.Cleanup(k.Shutdown)

	cid, _ := ctxMgr.CtxAlloc(0)
	_ = ctxMgr.SetSystemPrompt(cid, "agent system prompt")
	_ = ctxMgr.AppendMessage(cid, rnixctx.RoleUser, "use the echo tool")
	_ = ctxMgr.AppendAssistantWithToolCalls(cid, "", "need the tool", []rnixctx.ReasoningBlock{
		{Type: llm.ResponsesItemBlockType, Thinking: "need the tool", Data: b5Reasoning, Signature: "gpt-5.5"},
		{Type: llm.ResponsesItemBlockType, Data: b5Call, Signature: "gpt-5.5"},
	}, []rnixctx.ToolCall{{ID: "call_b5", Name: "/dev/tools/echo", Input: map[string]any{}}})
	_ = ctxMgr.AppendToolResult(cid, "call_b5", strings.Repeat("echo-result ", 200))
	_ = ctxMgr.AppendMessage(cid, rnixctx.RoleUser, "continue")

	proc := NewProcess(0, "compact responses", nil)
	proc.CtxID = cid
	proc.PrimaryDevice = "/dev/llm/claude"
	proc.Model = "gpt-5.5"
	proc.CompactTimeout = 5 * time.Second
	proc.toolMap = map[string]toolMapping{}
	if err := proc.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := ctxMgr.Compact(cid, rnixctx.CompactOpts{LLMCall: k.BuildCompactLLMCall(proc)}); err != nil {
		t.Fatalf("compact through the Responses driver failed: %v", err)
	}

	mu.Lock()
	got := body
	mu.Unlock()
	if got == "" {
		t.Fatal("compact sent no request")
	}
	items := inputItems(t, got)
	var types []string
	idx := map[string]int{}
	for i, it := range items {
		ty := itemType(t, it)
		types = append(types, ty)
		if _, seen := idx[ty]; !seen {
			idx[ty] = i
		}
	}
	ri, ok1 := idx["reasoning"]
	ci, ok2 := idx["function_call"]
	oi, ok3 := idx["function_call_output"]
	if !ok1 || !ok2 || !ok3 || ri >= ci || ci >= oi {
		t.Fatalf("compact request item order = %v", types)
	}
	if items[ri] != b5Reasoning || items[ci] != b5Call {
		t.Errorf("archived items not verbatim in compact request:\n%s\n%s", items[ri], items[ci])
	}
	if strings.Contains(got, `"tools":`) {
		t.Errorf("compact request must not declare tools: %.300s", got)
	}
	var req struct {
		Instructions string `json:"instructions"`
	}
	_ = json.Unmarshal([]byte(got), &req)
	if req.Instructions == "" || req.Instructions == "agent system prompt" {
		t.Errorf("compact must send its own system prompt as instructions, got %.80q", req.Instructions)
	}
	c, _ := ctxMgr.GetContext(cid)
	snap, _ := c.Serialize()
	if !strings.Contains(string(snap), "SUMMARY_B5") {
		t.Errorf("compact summary did not land in the context: %.400s", snap)
	}
}
