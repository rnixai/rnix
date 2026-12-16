package kernel

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	rnixctx "github.com/rnixai/rnix/context"
	"github.com/rnixai/rnix/drivers/llm"
	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/vfs"
)

// Story 79.6 end to end: a streaming driver behind the real VFS LLMFile and a
// real reasonStep writes the provider's reasoning count into steps.jsonl,
// without folding it into any total.
func TestATDD_79_6_ReasoningTokensReachStepsJSONL(t *testing.T) {
	final := `{"id":"r","object":"response","status":"completed","model":"gpt-5.5","output":[` +
		`{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"42","annotations":[]}]}],` +
		`"usage":{"input_tokens":50,"input_tokens_details":{"cached_tokens":0},"output_tokens":77,"output_tokens_details":{"reasoning_tokens":64},"total_tokens":127}}`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"sequence_number\":1,\"response\":"+final+"}\n\n")
	}))
	defer ts.Close()

	drv := llm.NewOpenAIResponsesDriver("oai", llm.WithOpenAIBaseURL(ts.URL), llm.WithOpenAIKey("sk-test"), llm.WithOpenAIModel("gpt-5.5"))
	reg := vfs.NewDeviceRegistry()
	_ = reg.Register("/dev/llm/claude", llm.FileFactory(drv, "/dev/llm/claude", ""))
	k := NewKernel(vfs.NewVFS(reg), rnixctx.NewManager(), nil)
	t.Cleanup(k.Shutdown)
	_, projBase := TestSetupDataDir(t, k)

	pid, err := k.Spawn("answer", nil, SpawnOpts{ProjectConfig: &config.ProjectConfig{ProjectDir: testProjectDir}, MaxTurns: 3})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	proc, _ := k.GetProcess(pid)
	uuid := proc.UUID
	done := make(chan struct{})
	go func() { _, _ = k.Wait(pid); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("process did not exit")
	}

	var recs []int
	var found bool
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !found {
		for _, rec := range readStepsForUUID566(t, projBase, uuid) {
			if rec.InputTokens == 50 {
				found = true
				recs = append(recs, rec.ReasoningTokens)
				if rec.OutputTokens != 77 || rec.TokenCount != 127 {
					t.Errorf("totals changed: output=%d tokens=%d, want 77/127", rec.OutputTokens, rec.TokenCount)
				}
			}
		}
		if !found {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if !found {
		t.Fatalf("no step record with the LLM usage in %s", projBase)
	}
	if recs[0] != 64 {
		t.Errorf("steps.jsonl reasoning_tokens = %d, want 64", recs[0])
	}
}
