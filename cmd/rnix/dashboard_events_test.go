package main

import (
	"sort"
	"testing"
	"time"

	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/ipc"
	"github.com/rnixai/rnix/vfs"
)

// --- Task 4.1: TestUnifiedEvent_SortByTimestamp ---

func TestUnifiedEvent_SortByTimestamp(t *testing.T) {
	now := time.Now()
	events := UnifiedEventSlice{
		{Type: EventStep, Timestamp: now.Add(2 * time.Second), Summary: "third"},
		{Type: EventCompact, Timestamp: now, Summary: "first"},
		{Type: EventBudget, Timestamp: now.Add(1 * time.Second), Summary: "second"},
	}
	sort.Sort(events)

	// Descending order: newest first
	if events[0].Summary != "third" {
		t.Errorf("expected first event 'third' (newest), got %q", events[0].Summary)
	}
	if events[1].Summary != "second" {
		t.Errorf("expected second event 'second', got %q", events[1].Summary)
	}
	if events[2].Summary != "first" {
		t.Errorf("expected third event 'first' (oldest), got %q", events[2].Summary)
	}
}

// --- Task 4.2: TestStepToUnifiedEvent ---

func TestStepToUnifiedEvent(t *testing.T) {
	t.Run("normal step", func(t *testing.T) {
		e := &stepEntry{
			Summary: ipc.StepSummaryWire{
				Step:       1,
				Action:     "tool_call",
				Summary:    "read file",
				DurationMs: 500,
				HasError:   false,
			},
		}
		baseTime := time.Now()
		ue := stepToUnifiedEvent(e, baseTime, 0)
		if ue.Type != EventStep {
			t.Errorf("expected type %q, got %q", EventStep, ue.Type)
		}
		if ue.Severity != SevInfo {
			t.Errorf("expected severity %d, got %d", SevInfo, ue.Severity)
		}
		if ue.StepEntry != e {
			t.Error("StepEntry pointer mismatch")
		}
		if ue.Timestamp.IsZero() {
			t.Error("timestamp should not be zero")
		}
	})

	t.Run("error step", func(t *testing.T) {
		e := &stepEntry{
			Summary: ipc.StepSummaryWire{
				Step:     2,
				Action:   "tool_call",
				Summary:  "failed write",
				HasError: true,
			},
		}
		baseTime := time.Now()
		ue := stepToUnifiedEvent(e, baseTime, 0)
		if ue.Severity != SevError {
			t.Errorf("expected severity %d for error step, got %d", SevError, ue.Severity)
		}
	})

	t.Run("index offsets produce monotonic timestamps", func(t *testing.T) {
		e1 := &stepEntry{Summary: ipc.StepSummaryWire{Step: 1, Action: "a", Summary: "s1"}}
		e2 := &stepEntry{Summary: ipc.StepSummaryWire{Step: 2, Action: "b", Summary: "s2"}}
		baseTime := time.Now()
		ue1 := stepToUnifiedEvent(e1, baseTime, 0)
		ue2 := stepToUnifiedEvent(e2, baseTime, 1)
		if !ue2.Timestamp.After(ue1.Timestamp) {
			t.Error("expected index 1 timestamp to be after index 0")
		}
	})
}

// --- Task 4.3: TestCompactEventFromSyscall ---

func TestCompactEventFromSyscall(t *testing.T) {
	ev := ipc.SyscallEventWire{
		TimestampMs: time.Now().UnixMilli(),
		PID:         42,
		Syscall:     "Compact",
		Args: map[string]any{
			"pre_tokens":     float64(180000),
			"post_tokens":    float64(52000),
			"restored_items": float64(3),
			"duration_ms":    float64(1200),
		},
	}

	ue := compactEventFromSyscall(ev)
	if ue.Type != EventCompact {
		t.Errorf("expected type %q, got %q", EventCompact, ue.Type)
	}
	if ue.Severity != SevInfo {
		t.Errorf("expected severity %d, got %d", SevInfo, ue.Severity)
	}
	if ue.PID != 42 {
		t.Errorf("expected PID 42, got %d", ue.PID)
	}
	if ue.RawEvent == nil {
		t.Error("RawEvent should not be nil")
	}
	// Check summary contains key info
	if ue.Summary == "" {
		t.Error("summary should not be empty")
	}
}

// --- Task 4.4: TestDetectSpawnExitEvents ---

func TestDetectSpawnExitEvents(t *testing.T) {
	now := time.Now()

	t.Run("detect spawn", func(t *testing.T) {
		prev := map[types.PID]vfs.ProcInfo{
			1: {PID: 1, State: types.StateRunning, Intent: "init", CreatedAt: now},
		}
		curr := []vfs.ProcInfo{
			{PID: 1, State: types.StateRunning, Intent: "init", CreatedAt: now},
			{PID: 2, State: types.StateRunning, Intent: "review", CreatedAt: now},
		}
		events := detectSpawnExitEvents(prev, curr)
		if len(events) != 1 {
			t.Fatalf("expected 1 spawn event, got %d", len(events))
		}
		if events[0].Type != EventSpawn {
			t.Errorf("expected type %q, got %q", EventSpawn, events[0].Type)
		}
		if events[0].PID != 2 {
			t.Errorf("expected PID 2, got %d", events[0].PID)
		}
	})

	t.Run("clean exit with authoritative ExitCode=0", func(t *testing.T) {
		prev := map[types.PID]vfs.ProcInfo{
			1: {PID: 1, State: types.StateRunning, Intent: "init", CreatedAt: now},
		}
		curr := []vfs.ProcInfo{
			{PID: 1, State: types.StateDead, Intent: "init", CreatedAt: now, DeadAt: now, ExitCode: 0, ExitCodeSet: true},
		}
		events := detectSpawnExitEvents(prev, curr)
		if len(events) != 1 {
			t.Fatalf("expected 1 exit event, got %d", len(events))
		}
		if events[0].Type != EventExit {
			t.Errorf("expected type %q, got %q", EventExit, events[0].Type)
		}
		if events[0].Severity != SevInfo {
			t.Errorf("expected info severity for clean exit, got %d", events[0].Severity)
		}
	})

	t.Run("failed exit with authoritative ExitCode=1", func(t *testing.T) {
		prev := map[types.PID]vfs.ProcInfo{
			1: {PID: 1, State: types.StateRunning, Intent: "build", CreatedAt: now},
		}
		curr := []vfs.ProcInfo{
			{PID: 1, State: types.StateDead, Intent: "build", Result: "error: timeout", CreatedAt: now, DeadAt: now, ExitCode: 1, ExitCodeSet: true},
		}
		events := detectSpawnExitEvents(prev, curr)
		if len(events) != 1 {
			t.Fatalf("expected 1 exit event, got %d", len(events))
		}
		if events[0].Severity != SevError {
			t.Errorf("expected error severity for failed exit, got %d", events[0].Severity)
		}
	})

	// Legacy success path: ExitCodeSet=false (older snapshots) with a neutral
	// result text. The fallback heuristic in IsProcessFailed must classify
	// this as success — proves the fallback isn't biased toward failure for
	// non-empty, non-error Result text.
	t.Run("legacy success exit with neutral result text", func(t *testing.T) {
		prev := map[types.PID]vfs.ProcInfo{
			1: {PID: 1, State: types.StateRunning, Intent: "noop", CreatedAt: now},
		}
		curr := []vfs.ProcInfo{
			{PID: 1, State: types.StateDead, Intent: "noop", Result: "completed", CreatedAt: now, DeadAt: now, ExitCodeSet: false},
		}
		events := detectSpawnExitEvents(prev, curr)
		if len(events) != 1 {
			t.Fatalf("expected 1 exit event, got %d", len(events))
		}
		if events[0].Severity != SevInfo {
			t.Errorf("legacy fallback with non-error result should be SevInfo; got %d", events[0].Severity)
		}
	})

	// Regression for the user-reported bug: Edge Case Hunter / code review subagents
	// completed successfully (ExitCode=0, ExitCodeSet=true) but whose Result text
	// contains words like "error" / "fail" must NOT render as red in the Timeline.
	// Before the fix, detectSpawnExitEvents used inferExitError (a result-text
	// heuristic) and misclassified these as SevError, contradicting the Agent Tree
	// which already showed the process as ✓ via ui.IsProcessFailed.
	t.Run("successful exit with error-like result text stays SevInfo", func(t *testing.T) {
		prev := map[types.PID]vfs.ProcInfo{
			1: {PID: 1, State: types.StateRunning, Intent: "edge-case-hunter", CreatedAt: now},
		}
		curr := []vfs.ProcInfo{
			{
				PID: 1, State: types.StateDead, Intent: "edge-case-hunter",
				Result:      "Here are the edge case findings:\n\n### Finding 1: AbortError detection missing — failure path silently swallowed",
				CreatedAt:   now,
				DeadAt:      now,
				ExitCode:    0,
				ExitCodeSet: true,
			},
		}
		events := detectSpawnExitEvents(prev, curr)
		if len(events) != 1 {
			t.Fatalf("expected 1 exit event, got %d", len(events))
		}
		if events[0].Severity != SevInfo {
			t.Errorf("authoritative ExitCode=0 must outrank result-text heuristic; "+
				"expected SevInfo, got severity=%d", events[0].Severity)
		}
	})

	// Legacy fallback path: when ExitCodeSet=false (older snapshots) and Result
	// contains "error", IsProcessFailed walks the text heuristic and marks failure.
	t.Run("legacy exit without ExitCodeSet falls back to result heuristic", func(t *testing.T) {
		prev := map[types.PID]vfs.ProcInfo{
			1: {PID: 1, State: types.StateRunning, Intent: "legacy", CreatedAt: now},
		}
		curr := []vfs.ProcInfo{
			{PID: 1, State: types.StateDead, Intent: "legacy", Result: "error: boom", CreatedAt: now, DeadAt: now, ExitCodeSet: false},
		}
		events := detectSpawnExitEvents(prev, curr)
		if len(events) != 1 {
			t.Fatalf("expected 1 exit event, got %d", len(events))
		}
		if events[0].Severity != SevError {
			t.Errorf("legacy fallback should flag 'error' in result as failure; got severity=%d", events[0].Severity)
		}
	})

	t.Run("detect exit by disappearance", func(t *testing.T) {
		prev := map[types.PID]vfs.ProcInfo{
			1: {PID: 1, State: types.StateRunning, Intent: "init", CreatedAt: now},
			2: {PID: 2, State: types.StateRunning, Intent: "build", CreatedAt: now},
		}
		curr := []vfs.ProcInfo{
			{PID: 1, State: types.StateRunning, Intent: "init", CreatedAt: now},
		}
		events := detectSpawnExitEvents(prev, curr)
		if len(events) != 1 {
			t.Fatalf("expected 1 exit event, got %d", len(events))
		}
		if events[0].Type != EventExit {
			t.Errorf("expected type %q, got %q", EventExit, events[0].Type)
		}
		if events[0].PID != 2 {
			t.Errorf("expected PID 2, got %d", events[0].PID)
		}
	})

	// Already-Dead process disappearing is TTL cleanup, not a new exit —
	// the EXIT event was already emitted when the process transitioned to Dead.
	t.Run("already Dead disappearance does not emit duplicate EXIT", func(t *testing.T) {
		prev := map[types.PID]vfs.ProcInfo{
			2: {
				PID: 2, State: types.StateDead, Intent: "review", CreatedAt: now, DeadAt: now,
				Result:      "Finding: AbortError detection missing",
				ExitCode:    0,
				ExitCodeSet: true,
			},
			3: {PID: 3, State: types.StateRunning, Intent: "anchor", CreatedAt: now},
		}
		curr := []vfs.ProcInfo{
			{PID: 3, State: types.StateRunning, Intent: "anchor", CreatedAt: now},
		}
		events := detectSpawnExitEvents(prev, curr)
		if len(events) != 0 {
			t.Fatalf("expected 0 events for already-Dead disappearance, got %d", len(events))
		}
	})

	// Non-Dead process disappearing (e.g. Running process reaped between ticks
	// without transitioning through Dead in view) still emits EXIT with correct severity.
	t.Run("disappearance of non-Dead process with ExitCode=1 is SevError", func(t *testing.T) {
		prev := map[types.PID]vfs.ProcInfo{
			2: {
				PID: 2, State: types.StateRunning, Intent: "build", CreatedAt: now,
				Result: "compile failed", ExitCode: 1, ExitCodeSet: true,
			},
			3: {PID: 3, State: types.StateRunning, Intent: "anchor", CreatedAt: now},
		}
		curr := []vfs.ProcInfo{
			{PID: 3, State: types.StateRunning, Intent: "anchor", CreatedAt: now},
		}
		events := detectSpawnExitEvents(prev, curr)
		if len(events) != 1 {
			t.Fatalf("expected 1 exit event, got %d", len(events))
		}
		if events[0].Severity != SevError {
			t.Errorf("disappearance of ExitCode=1 process must be SevError; got %d", events[0].Severity)
		}
	})

	t.Run("no events when stable", func(t *testing.T) {
		prev := map[types.PID]vfs.ProcInfo{
			1: {PID: 1, State: types.StateRunning, Intent: "init", CreatedAt: now},
		}
		curr := []vfs.ProcInfo{
			{PID: 1, State: types.StateRunning, Intent: "init", CreatedAt: now},
		}
		events := detectSpawnExitEvents(prev, curr)
		if len(events) != 0 {
			t.Errorf("expected 0 events, got %d", len(events))
		}
	})

	t.Run("no previous list returns nil (first tick)", func(t *testing.T) {
		var prev map[types.PID]vfs.ProcInfo
		curr := []vfs.ProcInfo{
			{PID: 1, State: types.StateRunning, Intent: "init", CreatedAt: now},
		}
		events := detectSpawnExitEvents(prev, curr)
		if events != nil {
			t.Errorf("expected nil on first tick, got %d events", len(events))
		}
	})

	t.Run("first process after an empty list is a spawn", func(t *testing.T) {
		curr := []vfs.ProcInfo{
			{PID: 1, State: types.StateRunning, Intent: "init", CreatedAt: now},
		}
		events := detectSpawnExitEvents(map[types.PID]vfs.ProcInfo{}, curr)
		if len(events) != 1 || events[0].Type != EventSpawn {
			t.Errorf("got %+v, want one SPAWN", events)
		}
	})
}

// --- Task 4.5: TestDetectBudgetEvents ---

func TestDetectBudgetEvents(t *testing.T) {
	t.Run("above 80 pct", func(t *testing.T) {
		procs := []vfs.ProcInfo{
			{PID: 1, LastInputTokens: 85000, ContextBudget: 100000},
		}
		alertSeen := make(map[types.PID]int)
		events := detectBudgetEvents(procs, alertSeen)
		if len(events) != 1 {
			t.Fatalf("expected 1 budget event, got %d", len(events))
		}
		if events[0].Severity != SevWarn {
			t.Errorf("expected severity %d, got %d", SevWarn, events[0].Severity)
		}
	})

	t.Run("above 95 pct", func(t *testing.T) {
		procs := []vfs.ProcInfo{
			{PID: 1, LastInputTokens: 96000, ContextBudget: 100000},
		}
		alertSeen := make(map[types.PID]int)
		events := detectBudgetEvents(procs, alertSeen)
		if len(events) != 1 {
			t.Fatalf("expected 1 budget event, got %d", len(events))
		}
		if events[0].Severity != SevError {
			t.Errorf("expected severity %d, got %d", SevError, events[0].Severity)
		}
	})

	t.Run("below threshold", func(t *testing.T) {
		procs := []vfs.ProcInfo{
			{PID: 1, LastInputTokens: 50000, ContextBudget: 100000},
		}
		alertSeen := make(map[types.PID]int)
		events := detectBudgetEvents(procs, alertSeen)
		if len(events) != 0 {
			t.Errorf("expected 0 budget events, got %d", len(events))
		}
	})

	t.Run("no duplicate at same severity", func(t *testing.T) {
		procs := []vfs.ProcInfo{
			{PID: 1, LastInputTokens: 85000, ContextBudget: 100000},
		}
		alertSeen := map[types.PID]int{1: SevWarn}
		events := detectBudgetEvents(procs, alertSeen)
		if len(events) != 0 {
			t.Errorf("expected 0 events (same severity), got %d", len(events))
		}
	})

	t.Run("escalation emits new event", func(t *testing.T) {
		procs := []vfs.ProcInfo{
			{PID: 1, LastInputTokens: 96000, ContextBudget: 100000},
		}
		alertSeen := map[types.PID]int{1: SevWarn}
		events := detectBudgetEvents(procs, alertSeen)
		if len(events) != 1 {
			t.Fatalf("expected 1 escalation event, got %d", len(events))
		}
		if events[0].Severity != SevError {
			t.Errorf("expected severity %d, got %d", SevError, events[0].Severity)
		}
	})

	t.Run("exactly 80 pct triggers warning", func(t *testing.T) {
		procs := []vfs.ProcInfo{
			{PID: 1, LastInputTokens: 80000, ContextBudget: 100000},
		}
		alertSeen := make(map[types.PID]int)
		events := detectBudgetEvents(procs, alertSeen)
		if len(events) != 1 {
			t.Fatalf("expected 1 budget event at exactly 80%%, got %d", len(events))
		}
		if events[0].Severity != SevWarn {
			t.Errorf("expected severity %d, got %d", SevWarn, events[0].Severity)
		}
	})

	t.Run("zero budget ignored", func(t *testing.T) {
		procs := []vfs.ProcInfo{
			{PID: 1, LastInputTokens: 5000, ContextBudget: 0},
		}
		alertSeen := make(map[types.PID]int)
		events := detectBudgetEvents(procs, alertSeen)
		if len(events) != 0 {
			t.Errorf("expected 0 events for zero budget, got %d", len(events))
		}
	})

	// 🔴 回归守卫（2026-08-03 meetup epic-14 事故）：分子必须是上下文占用量
	// LastInputTokens，不是累计 TokensUsed。累计 62M ÷ 单请求容量 885k 会让
	// 任何长跑进程恒越阈值，产生永久虚假 BUDGET 告警。
	t.Run("huge cumulative TokensUsed with low occupancy emits nothing", func(t *testing.T) {
		procs := []vfs.ProcInfo{
			{PID: 1, TokensUsed: 62_000_000, LastInputTokens: 5000, ContextBudget: 100000},
		}
		alertSeen := make(map[types.PID]int)
		events := detectBudgetEvents(procs, alertSeen)
		if len(events) != 0 {
			t.Errorf("expected 0 events (occupancy 5%% despite 62M cumulative), got %d", len(events))
		}
	})

	t.Run("zero LastInputTokens emits nothing", func(t *testing.T) {
		procs := []vfs.ProcInfo{
			{PID: 1, TokensUsed: 900_000, LastInputTokens: 0, ContextBudget: 100000},
		}
		alertSeen := make(map[types.PID]int)
		events := detectBudgetEvents(procs, alertSeen)
		if len(events) != 0 {
			t.Errorf("expected 0 events before first provider usage report, got %d", len(events))
		}
	})
}

// --- Task 4.5b: TestPruneBudgetAlertSeen ---

func TestPruneBudgetAlertSeen(t *testing.T) {
	alertSeen := map[types.PID]int{1: SevWarn, 2: SevError, 3: SevWarn}
	procs := []vfs.ProcInfo{
		{PID: 1, State: types.StateRunning},
	}
	pruneBudgetAlertSeen(alertSeen, procs)
	if _, exists := alertSeen[1]; !exists {
		t.Error("PID 1 should still be in alertSeen (alive)")
	}
	if _, exists := alertSeen[2]; exists {
		t.Error("PID 2 should be pruned (not in process list)")
	}
	if _, exists := alertSeen[3]; exists {
		t.Error("PID 3 should be pruned (not in process list)")
	}
}

// --- Task 4.6: TestDetectStallEvents ---

func TestDetectStallEvents(t *testing.T) {
	t.Run("detects stall", func(t *testing.T) {
		hb := &ipc.HeartbeatStatusResponse{
			Running: true,
			CurrentStalled: []ipc.StalledProcWire{
				{PID: 42, StalledDurationMs: 15000, HeartbeatGapMs: 315000, ConsecutiveStalls: 3, LastAction: "tool_call"},
			},
		}
		stallSeen := make(map[types.PID]struct{})
		events := detectStallEvents(hb, stallSeen)
		if len(events) != 1 {
			t.Fatalf("expected 1 stall event, got %d", len(events))
		}
		if events[0].Type != EventStall {
			t.Errorf("expected type %q, got %q", EventStall, events[0].Type)
		}
		if events[0].Severity != SevError {
			t.Errorf("expected severity %d, got %d", SevError, events[0].Severity)
		}
		if events[0].PID != 42 {
			t.Errorf("expected PID 42, got %d", events[0].PID)
		}
	})

	t.Run("no duplicate stall", func(t *testing.T) {
		hb := &ipc.HeartbeatStatusResponse{
			Running: true,
			CurrentStalled: []ipc.StalledProcWire{
				{PID: 42, StalledDurationMs: 15000},
			},
		}
		stallSeen := map[types.PID]struct{}{42: {}}
		events := detectStallEvents(hb, stallSeen)
		if len(events) != 0 {
			t.Errorf("expected 0 events (already seen), got %d", len(events))
		}
	})

	t.Run("cleans up resolved stalls", func(t *testing.T) {
		hb := &ipc.HeartbeatStatusResponse{
			Running:        true,
			CurrentStalled: []ipc.StalledProcWire{},
		}
		stallSeen := map[types.PID]struct{}{42: {}}
		detectStallEvents(hb, stallSeen)
		if _, exists := stallSeen[42]; exists {
			t.Error("expected PID 42 to be removed from stallSeen")
		}
	})

	t.Run("nil heartbeat status clears stallSeen", func(t *testing.T) {
		stallSeen := map[types.PID]struct{}{42: {}, 99: {}}
		events := detectStallEvents(nil, stallSeen)
		if len(events) != 0 {
			t.Errorf("expected 0 events for nil status, got %d", len(events))
		}
		if len(stallSeen) != 0 {
			t.Errorf("expected stallSeen to be cleared, got %d entries", len(stallSeen))
		}
	})
}

// --- Task 4.7: TestMergeUnifiedEvents_Dedup ---

func TestMergeUnifiedEvents_Dedup(t *testing.T) {
	now := time.Now()
	seen := make(map[string]struct{})

	events := []UnifiedEvent{
		{Type: EventSpawn, PID: 1, Timestamp: now},
		{Type: EventSpawn, PID: 1, Timestamp: now}, // duplicate
		{Type: EventSpawn, PID: 2, Timestamp: now},  // different PID
	}

	result := sysEventDedup(events, seen)
	if len(result) != 2 {
		t.Errorf("expected 2 events after dedup, got %d", len(result))
	}
}

// --- Task 4.8: TestMergeUnifiedEvents_FIFOEviction ---

func TestMergeUnifiedEvents_FIFOEviction(t *testing.T) {
	now := time.Now()
	seen := make(map[string]struct{})
	events := make([]UnifiedEvent, 250)
	for i := range events {
		events[i] = UnifiedEvent{
			Type:      EventCompact,
			PID:       types.PID(i),
			Timestamp: now.Add(time.Duration(i) * time.Second),
			Summary:   "event",
		}
	}

	result := sysEventFIFO(events, seen)
	if len(result) != maxSysEvents {
		t.Errorf("expected %d events after FIFO, got %d", maxSysEvents, len(result))
	}
	// Oldest events should be dropped, newest kept
	if result[0].PID != types.PID(50) {
		t.Errorf("expected first event PID 50 (oldest kept), got %d", result[0].PID)
	}
	if result[len(result)-1].PID != types.PID(249) {
		t.Errorf("expected last event PID 249 (newest), got %d", result[len(result)-1].PID)
	}
}

func TestMergeUnifiedEvents_MergesAndSorts(t *testing.T) {
	now := time.Now()
	steps := []stepEntry{
		{Summary: ipc.StepSummaryWire{Step: 1, Action: "tool_call", Summary: "read"}},
		{Summary: ipc.StepSummaryWire{Step: 2, Action: "complete", Summary: "done"}},
	}
	sysEvts := []UnifiedEvent{
		{Type: EventSpawn, PID: 1, UUID: "uuid-1", Timestamp: now.Add(-10 * time.Second), Summary: "spawn"},
	}

	merged := mergeUnifiedEvents(steps, sysEvts, 1, "uuid-1", nil, false)
	if len(merged) != 3 {
		t.Fatalf("expected 3 merged events, got %d", len(merged))
	}
	// Should be sorted by timestamp descending
	for i := 0; i < len(merged)-1; i++ {
		if merged[i].Timestamp.Before(merged[i+1].Timestamp) {
			t.Errorf("event %d timestamp before event %d — expected descending", i, i+1)
		}
	}
}

func TestMergeUnifiedEvents_FiltersBySelectedPID(t *testing.T) {
	now := time.Now()
	steps := []stepEntry{
		{Summary: ipc.StepSummaryWire{Step: 1, Action: "tool_call", Summary: "read"}},
	}
	sysEvts := []UnifiedEvent{
		{Type: EventSpawn, PID: 1, UUID: "uuid-1", Timestamp: now.Add(-10 * time.Second), Summary: "spawn pid 1"},
		{Type: EventSpawn, PID: 5, UUID: "uuid-5", Timestamp: now.Add(-5 * time.Second), Summary: "spawn pid 5"},
		{Type: EventExit, PID: 1, UUID: "uuid-1", Timestamp: now.Add(-1 * time.Second), Summary: "exit pid 1"},
	}

	merged := mergeUnifiedEvents(steps, sysEvts, 1, "uuid-1", nil, false)
	// Should include 1 step + 2 sys events for UUID uuid-1, excluding UUID uuid-5
	if len(merged) != 3 {
		t.Fatalf("expected 3 merged events (1 step + 2 sys for UUID uuid-1), got %d", len(merged))
	}
	for _, ev := range merged {
		if ev.UUID != "uuid-1" {
			t.Errorf("expected all events to have UUID uuid-1, got UUID %q: %s", ev.UUID, ev.Summary)
		}
	}
}

func TestMergeUnifiedEvents_FiltersByUUID_SamePID(t *testing.T) {
	now := time.Now()
	// Two processes with same PID but different UUIDs (PID reuse)
	sysEvts := []UnifiedEvent{
		{Type: EventSpawn, PID: 2, UUID: "uuid-old", Timestamp: now.Add(-20 * time.Second), Summary: "spawn old"},
		{Type: EventExit, PID: 2, UUID: "uuid-old", Timestamp: now.Add(-15 * time.Second), Summary: "exit old"},
		{Type: EventSpawn, PID: 2, UUID: "uuid-new", Timestamp: now.Add(-5 * time.Second), Summary: "spawn new"},
	}

	merged := mergeUnifiedEvents(nil, sysEvts, 2, "uuid-new", nil, false)
	if len(merged) != 1 {
		t.Fatalf("expected 1 event for uuid-new, got %d", len(merged))
	}
	if merged[0].UUID != "uuid-new" {
		t.Errorf("expected UUID uuid-new, got %q", merged[0].UUID)
	}
}

func TestMergeUnifiedEvents_NoPIDShowsAll(t *testing.T) {
	now := time.Now()
	sysEvts := []UnifiedEvent{
		{Type: EventSpawn, PID: 1, UUID: "uuid-1", Timestamp: now.Add(-10 * time.Second), Summary: "spawn pid 1"},
		{Type: EventSpawn, PID: 5, UUID: "uuid-5", Timestamp: now.Add(-5 * time.Second), Summary: "spawn pid 5"},
	}

	merged := mergeUnifiedEvents(nil, sysEvts, 0, "", nil, false)
	if len(merged) != 2 {
		t.Fatalf("expected 2 merged events when no PID selected, got %d", len(merged))
	}
}

func TestMergeUnifiedEvents_PIDFallbackWhenNoUUID(t *testing.T) {
	now := time.Now()
	// Events without UUID (backward compat with old daemons)
	sysEvts := []UnifiedEvent{
		{Type: EventSpawn, PID: 1, Timestamp: now.Add(-10 * time.Second), Summary: "spawn pid 1"},
		{Type: EventSpawn, PID: 5, Timestamp: now.Add(-5 * time.Second), Summary: "spawn pid 5"},
	}

	merged := mergeUnifiedEvents(nil, sysEvts, 1, "", nil, false)
	if len(merged) != 1 {
		t.Fatalf("expected 1 event for PID 1 (fallback), got %d", len(merged))
	}
	if merged[0].PID != 1 {
		t.Errorf("expected PID 1, got %d", merged[0].PID)
	}
}

// --- Verify backward compatibility ---

func TestUnifiedEvents_BackwardCompat(t *testing.T) {
	// Verify newDashboardModel initializes unified event fields
	m := newDashboardModel(nil)
	if m.prevProcessPIDs != nil {
		t.Error("prevProcessPIDs should be nil until the first process list arrives")
	}
	if m.budgetAlertSeen == nil {
		t.Error("budgetAlertSeen should be initialized")
	}
	if m.stallSeen == nil {
		t.Error("stallSeen should be initialized")
	}
	if m.sysEventSeen == nil {
		t.Error("sysEventSeen should be initialized")
	}
	// Step entries and timeline should be unaffected
	if m.timeline.StepEntries != nil {
		t.Error("stepEntries should be nil initially")
	}
}

func TestSysEventFIFO_UnderLimit(t *testing.T) {
	seen := make(map[string]struct{})
	events := []UnifiedEvent{
		{Type: EventSpawn, Summary: "a"},
		{Type: EventExit, Summary: "b"},
	}
	result := sysEventFIFO(events, seen)
	if len(result) != 2 {
		t.Errorf("expected 2 events (under limit), got %d", len(result))
	}
}

// TestMergeUnifiedEvents_StepOrderAcrossResumeLegs verifies the timeline orders
// step rows by step NUMBER, not by the per-leg-relative reconstructed timestamp.
// After a resume each leg's TimestampMs is relative to that leg's CreatedAt, so
// leg-2 steps can carry SMALLER offsets than leg-1 steps — sorting by timestamp
// produced the "step 1,2,12,14 shown as 12,1,14,2" scramble. Step numbers stay
// monotonic across legs, so they are the correct sort key.
func TestMergeUnifiedEvents_StepOrderAcrossResumeLegs(t *testing.T) {
	steps := []stepEntry{
		{Summary: ipc.StepSummaryWire{Step: 1, Action: "tool_call", Summary: "s1", TimestampMs: 100}},
		{Summary: ipc.StepSummaryWire{Step: 2, Action: "tool_call", Summary: "s2", TimestampMs: 200}},
		// resume leg: offsets reset relative to the new CreatedAt → smaller values
		{Summary: ipc.StepSummaryWire{Step: 12, Action: "tool_call", Summary: "s12", TimestampMs: 5}},
		{Summary: ipc.StepSummaryWire{Step: 14, Action: "error", Summary: "s14", TimestampMs: 30}},
	}

	asc := mergeUnifiedEvents(steps, nil, 1, "uuid-1", nil, true)
	wantAsc := []int{1, 2, 12, 14}
	if len(asc) != len(wantAsc) {
		t.Fatalf("ascending: expected %d rows, got %d", len(wantAsc), len(asc))
	}
	for i, ue := range asc {
		if ue.StepEntry == nil {
			t.Fatalf("ascending row %d not a step entry", i)
		}
		if got := ue.StepEntry.Summary.Step; got != wantAsc[i] {
			t.Errorf("ascending row %d: got step %d, want %d", i, got, wantAsc[i])
		}
	}

	desc := mergeUnifiedEvents(steps, nil, 1, "uuid-1", nil, false)
	wantDesc := []int{14, 12, 2, 1}
	for i, ue := range desc {
		if got := ue.StepEntry.Summary.Step; got != wantDesc[i] {
			t.Errorf("descending row %d: got step %d, want %d", i, got, wantDesc[i])
		}
	}
}

// TestMergeUnifiedEvents_SpawnFirstExitLast verifies SPAWN sinks before all
// steps and EXIT floats after all steps regardless of their absolute timestamps.
func TestMergeUnifiedEvents_SpawnFirstExitLast(t *testing.T) {
	steps := []stepEntry{
		{Summary: ipc.StepSummaryWire{Step: 5, Action: "tool_call", Summary: "s5", TimestampMs: 50}},
	}
	sysEvts := []UnifiedEvent{
		{Type: EventExit, PID: 1, UUID: "u", Timestamp: time.Now(), Summary: "exit"},
		{Type: EventSpawn, PID: 1, UUID: "u", Timestamp: time.Now().Add(-time.Minute), Summary: "spawn"},
	}

	asc := mergeUnifiedEvents(steps, sysEvts, 1, "u", nil, true)
	if len(asc) != 3 {
		t.Fatalf("expected 3 rows, got %d", len(asc))
	}
	if asc[0].Type != EventSpawn {
		t.Errorf("ascending: expected SPAWN first, got %v", asc[0].Type)
	}
	if asc[len(asc)-1].Type != EventExit {
		t.Errorf("ascending: expected EXIT last, got %v", asc[len(asc)-1].Type)
	}
}
