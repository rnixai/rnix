package kernel

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	rnixctx "github.com/rnixai/rnix/context"
	"github.com/rnixai/rnix/drivers/llm"
	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/vfs"
)

// Story 79.5a: Responses status / incomplete_details.reason values.
func TestATDD_79_5a_StopReasonClasses(t *testing.T) {
	for reason, want := range map[string]string{
		"completed":                   "",
		"max_output_tokens":           "truncated",
		"content_filter":              "refusal",
		"max_messages":                "incomplete",
		"steered":                     "incomplete",
		"reasoning_deadline_exceeded": "incomplete",
	} {
		if got := classifyStopReason(reason); got != want {
			t.Errorf("classifyStopReason(%q) = %q, want %q", reason, got, want)
		}
	}
}

// A provider-declared in-stream failure is permanent even when its message
// contains words the keyword fallback treats as transient.
func TestATDD_79_5a_StreamFailedNeverTransient(t *testing.T) {
	err := llm.NewLLMError("oai", 0, fmt.Errorf("upstream stream connection timeout (code=invalid_prompt): %w", llm.ErrStreamFailed))
	if isTransientLLMError(err) {
		t.Errorf("ErrStreamFailed must be vetoed as permanent: %v", err)
	}
	// An early-ended stream stays retryable.
	if !isTransientLLMError(llm.NewLLMError("oai", 0, fmt.Errorf("ended: %w", llm.ErrStreamIncomplete))) {
		t.Error("ErrStreamIncomplete must stay transient")
	}
}

// End to end: the real OpenAIResponsesDriver (text-only, no ToolCallingDriver)
// behind the real VFS LLMFile, driven by a real reasonStep. The process must
// exit cleanly on a plain-text answer.
func TestATDD_79_5a_KernelEndToEnd(t *testing.T) {
	final := `{"id":"r","object":"response","status":"completed","model":"gpt-5.5","output":[` +
		`{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"The answer is 42.","annotations":[]}]}],` +
		`"usage":{"input_tokens":50,"input_tokens_details":{"cached_tokens":0},"output_tokens":5,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":55}}`
	var mu sync.Mutex
	var bodies []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"The answer is 42.\",\"sequence_number\":1}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"sequence_number\":2,\"response\":"+final+"}\n\n")
	}))
	defer ts.Close()

	drv := llm.NewOpenAIResponsesDriver("oai", llm.WithOpenAIBaseURL(ts.URL), llm.WithOpenAIKey("sk-test"), llm.WithOpenAIModel("gpt-5.5"))
	reg := vfs.NewDeviceRegistry()
	_ = reg.Register("/dev/llm/claude", llm.FileFactory(drv, "/dev/llm/claude", ""))
	k := NewKernel(vfs.NewVFS(reg), rnixctx.NewManager(), nil)
	t.Cleanup(k.Shutdown)
	TestSetupDataDir(t, k)

	pid, err := k.Spawn("what is the answer", nil, SpawnOpts{
		ProjectConfig: &config.ProjectConfig{ProjectDir: testProjectDir},
		MaxTurns:      5,
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	done := make(chan struct{})
	var exit ExitStatus
	go func() { exit, err = k.Wait(pid); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("process did not exit")
	}
	proc, _ := k.GetProcess(pid)
	mu.Lock()
	defer mu.Unlock()
	t.Logf("exit=%+v err=%v requests=%d result=%q", exit, err, len(bodies), func() string {
		if proc == nil {
			return ""
		}
		return proc.Result
	}())
	if err != nil || exit.Code != 0 {
		t.Errorf("want clean exit, got exit=%+v err=%v", exit, err)
	}
	if len(bodies) != 1 {
		t.Errorf("a plain-text answer should finish in one request, got %d", len(bodies))
	}
	if len(bodies) > 0 {
		var req struct {
			Instructions string           `json:"instructions"`
			Input        []map[string]any `json:"input"`
		}
		if err := json.Unmarshal([]byte(bodies[0]), &req); err != nil {
			t.Fatal(err)
		}
		roles := []any{}
		for _, it := range req.Input {
			roles = append(roles, it["role"])
			if it["role"] == "system" && it["content"] == req.Instructions {
				t.Error("system prompt sent twice: as instructions and as a system input item")
			}
		}
		t.Logf("instructions=%d bytes, input roles=%v", len(req.Instructions), roles)
		if req.Instructions == "" {
			t.Error("system prompt must travel as instructions")
		}
	}
}
