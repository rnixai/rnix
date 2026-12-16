package ipc

import (
	"testing"
	"time"

	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/kernel"
)

// Story 79.6: get_step_detail carries reasoning_tokens from steps.jsonl, and
// a legacy row without the field reads back as 0.
func TestATDD_79_6_GetStepDetailReasoningTokens(t *testing.T) {
	srv, sockPath, projDir, projBase := newE2E741Harness(t)
	proc := kernel.NewProcess(0, "79-6 reasoning", nil)
	proc.ProjectConfig = &config.ProjectConfig{ProjectDir: projDir}
	_ = proc.Start()
	base := types.StepRecord{Timestamp: time.Second, Action: "text", MessageCount: 1, TokenCount: 127, InputTokens: 50, OutputTokens: 77}
	withR, legacy := base, base
	withR.Step, withR.ReasoningTokens = 1, 64
	legacy.Step = 2
	writeTestStepsUUID(t, projBase, proc.UUID, []types.StepRecord{withR, legacy})
	srv.kern.AddProcess(proc)

	client, err := DialTimeout(sockPath, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	d1, err := client.GetStepDetail(proc.PID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if d1.ReasoningTokens != 64 || d1.OutputTokens != 77 {
		t.Errorf("step 1 reasoning=%d output=%d, want 64/77", d1.ReasoningTokens, d1.OutputTokens)
	}
	d2, err := client.GetStepDetail(proc.PID, 2)
	if err != nil {
		t.Fatal(err)
	}
	if d2.ReasoningTokens != 0 {
		t.Errorf("legacy row reasoning=%d, want 0", d2.ReasoningTokens)
	}
}
