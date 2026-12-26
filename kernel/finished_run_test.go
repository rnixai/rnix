package kernel

import (
	"bytes"
	gocontext "context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

func TestStepIdx_FinishedProcessNeedsNoFullScan(t *testing.T) {
	base := t.TempDir()
	sw, err := NewStepWriter(base, "u")
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		if err := sw.WriteStep(types.StepRecord{Step: i, Action: "text"}); err != nil {
			t.Fatal(err)
		}
	}
	_ = sw.Close()
	dir := filepath.Join(base, "steps", "u")
	idx, steps := filepath.Join(dir, "steps.idx"), filepath.Join(dir, "steps.jsonl")
	entries, total, _, err := ReadStepsFromIdx(idx, steps, 0, false)
	if err != nil || total != 3 || len(entries) != 3 {
		t.Fatalf("complete idx: %d entries of %d, err %v", len(entries), total, err)
	}

	// A resumed process appends to both files.
	if sw, err = NewStepWriter(base, "u"); err != nil {
		t.Fatal(err)
	}
	_ = sw.WriteStep(types.StepRecord{Step: 4, Action: "text"})
	_ = sw.Close()
	if entries, _, _, err = ReadStepsFromIdx(idx, steps, 0, false); err != nil || len(entries) != 4 {
		t.Fatalf("after a resume: %d entries, err %v", len(entries), err)
	}

	// Without the entry of one record the idx must not be trusted.
	data, _ := os.ReadFile(idx)
	lines := bytes.SplitAfter(data, []byte("\n"))
	gap := bytes.Join(slices.Delete(lines, 2, 3), nil)
	if err := os.WriteFile(idx, gap, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = ReadStepsFromIdx(idx, steps, 0, false); !errors.Is(err, ErrIdxUnavailable) {
		t.Errorf("idx with a gap: err = %v, want ErrIdxUnavailable", err)
	}

	scanned, total, bad, err := ReadStepIdxFromJSONL(steps)
	if err != nil || total != 4 || bad != 0 || !slices.Equal(scanned, entries) {
		t.Errorf("scan = %+v (%d, %d bad, %v), want the same as the idx %+v", scanned, total, bad, err, entries)
	}
}

func TestStepIdx_LostIdxOfAnExistingFileIsNotTrusted(t *testing.T) {
	base := t.TempDir()
	sw, _ := NewStepWriter(base, "u")
	_ = sw.WriteStep(types.StepRecord{Step: 1})
	_ = sw.Close()
	dir := filepath.Join(base, "steps", "u")
	idx := filepath.Join(dir, "steps.idx")
	_ = os.Remove(idx)
	sw, _ = NewStepWriter(base, "u")
	_ = sw.WriteStep(types.StepRecord{Step: 2})
	_ = sw.Close()
	if _, _, _, err := ReadStepsFromIdx(idx, filepath.Join(dir, "steps.jsonl"), 0, false); !errors.Is(err, ErrIdxUnavailable) {
		t.Errorf("err = %v, want ErrIdxUnavailable", err)
	}
}

func TestGc_SkipsProcInfoOfAnotherProcess(t *testing.T) {
	base := t.TempDir()
	const a, b = "aaaaaaaa-0001", "bbbbbbbb-0002"
	writeProcInfoWithDeadAt(t, base, a, "dead", "2020-01-01T00:00:00Z")
	writeProcInfoWithDeadAt(t, base, b, "running", "")
	data, _ := os.ReadFile(filepath.Join(base, "steps", a, "proc-info.json"))
	copied := filepath.Join(base, "steps", "cccccccc-0003")
	_ = os.MkdirAll(copied, 0o700)
	var info map[string]any
	_ = json.Unmarshal(data, &info)
	info["uuid"] = "../steps/" + b
	data, _ = json.Marshal(info)
	_ = os.WriteFile(filepath.Join(copied, "proc-info.json"), data, 0o600)

	got, err := scanGcCandidates(filepath.Join(base, "steps"), GcConfig{RetentionDays: 1})
	if err != nil || len(got) != 1 || got[0].UUID != a {
		t.Errorf("candidates = %+v, %v; want only %s", got, err, a)
	}
}

func TestReconcile_InterruptedRunHasAnExitCode(t *testing.T) {
	k, base := setupResumeKernel(t)
	out, changed := k.reconcileStaleHistoryEntry(base, vfs.ProcInfo{UUID: "interrupted-0001", State: types.StateRunning, Provider: "claude", PrimaryDevice: "/dev/llm/claude"})
	if !changed || out.ExitReason != exitReasonInterrupted || !out.ExitCodeSet || out.ExitCode == 0 {
		t.Errorf("changed=%v reason=%q code=%d set=%v, want a failure code", changed, out.ExitReason, out.ExitCode, out.ExitCodeSet)
	}
}

func TestProcessFinish_ReasonIsNotTheResult(t *testing.T) {
	tests := []struct {
		result     string
		code       int
		err        error
		wantReason string
		wantResult string
	}{
		{"the answer", 0, nil, "completed", "the answer"},
		{"", 1, errors.New("line 3: boom"), "line 3: boom", "line 3: boom"},
		{"partial", 2, nil, "exit code 2", "partial"},
	}
	for _, tt := range tests {
		p := NewProcess(0, "script", nil)
		_ = p.Start()
		p.Finish(tt.result, tt.code, tt.err)
		exit := <-p.Done
		if exit.Reason != tt.wantReason || exit.Result != tt.wantResult || p.Result != tt.wantResult {
			t.Errorf("Finish(%q, %d, %v) = %+v, result %q", tt.result, tt.code, tt.err, exit, p.Result)
		}
	}
}

func TestReputation_ForeignFilesAndDamagedLines(t *testing.T) {
	dir := t.TempDir()
	rs := NewReputationStore(dir)
	for _, tokens := range []int{1000, 1001} {
		if err := rs.RecordResult("worker", &SLAResult{AgentName: "worker", Passed: true, TokensUsed: tokens}); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.OpenFile(filepath.Join(dir, "worker.json"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("{\"agent_name\":\n")
	_ = f.Close()
	if err := os.WriteFile(filepath.Join(dir, synergyMatrixFile), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	all, err := rs.GetAllSummaries()
	if err != nil || len(all) != 1 || all[0].AgentName != "worker" || all[0].TotalRecords != 2 {
		t.Fatalf("summaries = %+v, %v; want only worker with 2 records", all, err)
	}
	if all[0].Score < 0.99 {
		t.Errorf("score = %v; runs of nearly equal cost must score like equal ones", all[0].Score)
	}
}

func TestProviderGate_ReportsAWaitAfterTheThreshold(t *testing.T) {
	k, pa, _, _ := gateLimitProc(t, 1, "a")
	if err := k.acquireProviderGate(pa.ctx, pa, "a"); err != nil {
		t.Fatal(err)
	}
	_, pb, _, _ := gateLimitProc(t, 1, "a")
	rec := installSleepRecorder(t, false, 0)
	_ = k.acquireProviderGate(pb.ctx, pb, "a")
	if chunks := rec.snapshot(); len(chunks) == 0 || chunks[0] != gateWaitEmitThreshold {
		t.Errorf("first chunk = %v, want %v", chunks, gateWaitEmitThreshold)
	}
}

// slowStopLLM takes a while to react to a cancel, like a CLI program does.
type slowStopLLM struct {
	mockLLMFile
	started chan struct{}
}

func (f *slowStopLLM) Write(ctx gocontext.Context, _ []byte) error {
	f.started <- struct{}{}
	<-ctx.Done()
	time.Sleep(400 * time.Millisecond)
	return ctx.Err()
}

func TestShutdown_StopsProcessesTogether(t *testing.T) {
	const n = 4
	f := &slowStopLLM{started: make(chan struct{}, n)}
	k := newSimpleTestKernel(t, f)
	k.SetProviderConcurrencyLimitFunc(func(string) int { return n })
	for range n {
		if _, err := k.Spawn("x", nil, SpawnOpts{}); err != nil {
			t.Fatal(err)
		}
		<-f.started
	}
	begin := time.Now()
	k.Shutdown()
	if took := time.Since(begin); took > 1200*time.Millisecond {
		t.Errorf("shutdown took %v for %d processes that each need 0.4s", took, n)
	}
}
