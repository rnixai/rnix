package main

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/rnixai/rnix/internal/dashboard/timeline"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/internal/ui"
	"github.com/rnixai/rnix/ipc"
	"github.com/rnixai/rnix/vfs"
)

const maxSysEvents = 200

// stepToUnifiedEvent converts a stepEntry to a UnifiedEvent.
// baseTime is the reference time; step index offsets ensure stable ordering.
func stepToUnifiedEvent(e *stepEntry, baseTime time.Time, index int) UnifiedEvent {
	sev := SevInfo
	if e.Summary.HasError {
		sev = SevError
	}
	// Use real timestamp from step record if available; fall back to synthetic ordering
	ts := baseTime.Add(time.Duration(index) * time.Millisecond)
	if e.Summary.TimestampMs > 0 {
		ts = baseTime.Add(time.Duration(e.Summary.TimestampMs) * time.Millisecond)
	}
	summary := fmt.Sprintf("[%d] %s — %s (%.0fms)",
		e.Summary.Step, e.Summary.Action, e.Summary.Summary, e.Summary.DurationMs)
	return UnifiedEvent{
		Type:      EventStep,
		Severity:  sev,
		Timestamp: ts,
		PID:       0, // populated by caller
		Summary:   summary,
		StepEntry: e,
	}
}

// compactPhase tells what a Compact syscall event stands for: the kernel emits
// "started" first and then one event for the outcome (Story 71.4).
type compactPhase int

const (
	compactDone compactPhase = iota
	compactStarted
	compactFailed
)

func compactPhaseOf(ev *ipc.SyscallEventWire) compactPhase {
	if ev == nil {
		return compactDone
	}
	if phase, _ := ev.Args["phase"].(string); phase == "started" {
		return compactStarted
	}
	if msg, _ := ev.Args["compact_error"].(string); msg != "" || ev.Error != "" {
		return compactFailed
	}
	return compactDone
}

// compactEventFromSyscall converts a Compact syscall event into a UnifiedEvent.
func compactEventFromSyscall(ev ipc.SyscallEventWire) UnifiedEvent {
	ts := time.UnixMilli(ev.TimestampMs)

	preTokens := getArgInt(ev.Args, "pre_tokens")
	postTokens := getArgInt(ev.Args, "post_tokens")
	restored := getArgInt(ev.Args, "restored_items")
	durMs := getArgFloat(ev.Args, "duration_ms")

	summary := fmt.Sprintf("★ COMPACT %dK→%dK restored:%d %.1fs",
		preTokens/1000, postTokens/1000, restored, durMs/1000.0)
	severity := SevInfo
	switch compactPhaseOf(&ev) {
	case compactStarted:
		summary = fmt.Sprintf("★ COMPACT started %dK", preTokens/1000)
	case compactFailed:
		severity = SevWarn
		kind, _ := ev.Args["failure_kind"].(string)
		if kind == "" {
			kind = "error"
		}
		summary = fmt.Sprintf("★ COMPACT failed (%s)", kind)
		if preTokens > 0 {
			summary += fmt.Sprintf(" %dK→%dK", preTokens/1000, postTokens/1000)
		}
	}

	return UnifiedEvent{
		Type:      EventCompact,
		Severity:  severity,
		Timestamp: ts,
		PID:       ev.PID,
		Summary:   summary,
		Detail:    fmt.Sprintf("pre=%d post=%d restored=%d duration=%.0fms", preTokens, postTokens, restored, durMs),
		RawEvent:  &ev,
	}
}

// detectSpawnExitEvents compares previous and current process lists to detect spawns and exits.
// Returns nil on the first tick (when prev is empty) to avoid spurious spawn events.
func detectSpawnExitEvents(prev map[types.PID]vfs.ProcInfo, curr []vfs.ProcInfo) []UnifiedEvent {
	// nil means there is no earlier list to compare with. An empty list is a
	// valid one: the next process to start is a spawn like any other.
	if prev == nil {
		return nil
	}
	var events []UnifiedEvent
	currMap := make(map[types.PID]vfs.ProcInfo, len(curr))
	for _, p := range curr {
		currMap[p.PID] = p
	}

	// Detect spawns: PID in curr but not in prev
	for _, p := range curr {
		if p.PID == 0 {
			continue // a history record, not a process that just started
		}
		if _, existed := prev[p.PID]; !existed {
			events = append(events, UnifiedEvent{
				Type:      EventSpawn,
				Severity:  SevInfo,
				Timestamp: p.CreatedAt,
				PID:       p.PID,
				UUID:      p.UUID,
				Summary:   fmt.Sprintf("↑ SPAWN %s %q", procLabel(p.PID, p.UUID), p.Intent),
			})
		}
	}

	// Detect exits: PID in prev that is now Dead (but was not Dead before)
	for pid, prevProc := range prev {
		currProc, stillExists := currMap[pid]
		if !stillExists {
			// Already-Dead process removed by TTL cleanup — EXIT was emitted
			// when it transitioned to Dead; skip to avoid duplicate.
			if prevProc.State == types.StateDead {
				continue
			}
			// Process disappeared entirely from the procTable (e.g. reaped between
			// ticks). Apply the same authoritative ExitCode judgement as the
			// state-change branch so a failed reap path doesn't render green here
			// while the Agent Tree shows it red.
			sev := SevInfo
			if ui.IsProcessFailed(prevProc.ExitCode, prevProc.ExitCodeSet, prevProc.Result) {
				sev = SevError
			}
			events = append(events, UnifiedEvent{
				Type:      EventExit,
				Severity:  sev,
				Timestamp: time.Now(),
				PID:       pid,
				UUID:      prevProc.UUID,
				Summary:   exitEventSummary(prevProc),
				Detail:    prevProc.Result,
			})
			continue
		}
		if currProc.State == types.StateDead && prevProc.State != types.StateDead {
			sev := SevInfo
			if ui.IsProcessFailed(currProc.ExitCode, currProc.ExitCodeSet, currProc.Result) {
				sev = SevError
			}
			ts := currProc.DeadAt
			if ts.IsZero() {
				ts = time.Now()
			}
			events = append(events, UnifiedEvent{
				Type:      EventExit,
				Severity:  sev,
				Timestamp: ts,
				PID:       pid,
				UUID:      currProc.UUID,
				Summary:   exitEventSummary(currProc),
				Detail:    currProc.Result,
			})
		}
	}
	return events
}

// detectBudgetEvents checks context usage and generates warning events.
//
// 🔴 分子是 LastInputTokens（上下文占用量，provider 上报的最近一请求 prompt
// tokens），不是累计 TokensUsed——后者 ÷ ContextBudget（单请求容量）会让任何
// 长跑进程恒越 80%/95% 阈值，产生永久虚假 BUDGET 告警（2026-08-03 meetup
// epic-14 dashboard 事故同族缺陷）。
func detectBudgetEvents(processes []vfs.ProcInfo, alertSeen map[types.PID]int) []UnifiedEvent {
	var events []UnifiedEvent
	for _, p := range processes {
		if p.ContextBudget <= 0 || p.LastInputTokens <= 0 {
			continue
		}
		usagePct := int(int64(p.LastInputTokens) * 100 / int64(p.ContextBudget))
		var sev int
		switch {
		case usagePct >= 95:
			sev = SevError
		case usagePct >= 80:
			sev = SevWarn
		default:
			// Below threshold — clear any previous alert
			delete(alertSeen, p.PID)
			continue
		}
		// Only emit if severity changed
		if prevSev, seen := alertSeen[p.PID]; seen && prevSev == sev {
			continue
		}
		alertSeen[p.PID] = sev
		events = append(events, UnifiedEvent{
			Type:      EventBudget,
			Severity:  sev,
			Timestamp: time.Now(),
			PID:       p.PID,
			UUID:      p.UUID,
			Summary:   fmt.Sprintf("⚠ BUDGET PID %d %d%% threshold reached", p.PID, usagePct),
			Detail:    fmt.Sprintf("last_input_tokens=%s context_budget=%s usage=%d%%", timeline.FormatTokenCount(p.LastInputTokens), timeline.FormatTokenCount(p.ContextBudget), usagePct),
		})
	}
	return events
}

// detectStallEvents generates stall events from heartbeat status.
func detectStallEvents(hbStatus *ipc.HeartbeatStatusResponse, stallSeen map[types.PID]struct{}) []UnifiedEvent {
	if hbStatus == nil {
		// Clear stale entries when heartbeat data is unavailable
		for pid := range stallSeen {
			delete(stallSeen, pid)
		}
		return nil
	}
	var events []UnifiedEvent
	currentPIDs := make(map[types.PID]struct{}, len(hbStatus.CurrentStalled))

	for _, sp := range hbStatus.CurrentStalled {
		currentPIDs[sp.PID] = struct{}{}
		if _, seen := stallSeen[sp.PID]; seen {
			continue // already reported
		}
		stallSeen[sp.PID] = struct{}{}
		gapSec := sp.HeartbeatGapMs / 1000
		severity := SevWarn
		if sp.ConsecutiveStalls >= 3 {
			severity = SevError
		}
		events = append(events, UnifiedEvent{
			Type:      EventStall,
			Severity:  severity,
			Timestamp: time.Now(),
			PID:       sp.PID,
			UUID:      sp.UUID,
			Summary:   fmt.Sprintf("⚠ STALL PID %d no heartbeat %ds", sp.PID, gapSec),
			Detail:    fmt.Sprintf("heartbeat_gap_ms=%d detected_ago_ms=%d consecutive_stalls=%d last_action=%s", sp.HeartbeatGapMs, sp.StalledDurationMs, sp.ConsecutiveStalls, sp.LastAction),
		})
	}

	// Clean up stall tracking for processes no longer stalled
	for pid := range stallSeen {
		if _, still := currentPIDs[pid]; !still {
			delete(stallSeen, pid)
		}
	}
	return events
}

// alertSourceEvents returns the events the alert strip draws from: system events
// of all processes plus the step events of the selected one.
func (m dashboardModel) alertSourceEvents() []UnifiedEvent {
	events := make([]UnifiedEvent, 0, len(m.sysEvents)+len(m.timeline.StepEntries))
	events = append(events, m.sysEvents...)
	for _, ev := range m.unifiedEvents {
		if ev.StepEntry != nil {
			events = append(events, ev)
		}
	}
	return events
}

// mergeUnifiedEvents merges step entries and system events into a single sorted list.
// When selectedUUID is non-empty, only system events matching that UUID are included.
// Falls back to PID-based filtering when UUID is empty (backward compat with old daemons).
// Story 36-4: ascending=true renders oldest-first (newest at bottom, aligns with Debug
// mode and common log tools); ascending=false preserves the legacy newest-first order.
func mergeUnifiedEvents(stepEntries []stepEntry, sysEvents []UnifiedEvent, selectedPID types.PID, selectedUUID string, processes []vfs.ProcInfo, ascending bool) []UnifiedEvent {
	merged := make([]UnifiedEvent, 0, len(stepEntries)+len(sysEvents))

	// Resolve process CreatedAt for real step timestamps
	var baseTime time.Time
	for _, p := range processes {
		if p.PID == selectedPID && (selectedUUID == "" || p.UUID == selectedUUID) {
			baseTime = p.CreatedAt
			break
		}
	}
	if baseTime.IsZero() {
		baseTime = time.Now()
	}
	for i := range stepEntries {
		ue := stepToUnifiedEvent(&stepEntries[i], baseTime, i)
		ue.PID = selectedPID
		ue.UUID = selectedUUID
		merged = append(merged, ue)
	}

	// Add system events filtered by selected process identity
	for _, ev := range sysEvents {
		if selectedUUID != "" {
			// Prefer UUID matching (exact process instance)
			if ev.UUID != selectedUUID {
				continue
			}
		} else if selectedPID > 0 {
			// Fallback: PID-only (old daemons without UUID)
			if ev.PID != selectedPID {
				continue
			}
		}
		merged = append(merged, ev)
	}

	// Sort by step number, NOT by reconstructed timestamp. A step record's
	// TimestampMs is relative to the CreatedAt of the leg that wrote it; after a
	// resume each leg has a different CreatedAt, so the rebuilt absolute time is
	// meaningless across legs and produced the "step 7,8,3,12,4,9,10,…" scramble.
	// Step numbers ARE monotonic across resume legs (reasonStep continues from
	// StartStep) and ReadAllSteps already dedups same-numbered records, so the
	// step axis gives a stable, correct order. SPAWN sinks before all steps and
	// EXIT floats after; other syscall events anchor to their emitting step.
	sort.SliceStable(merged, func(i, j int) bool {
		bi, si := timelineStepBucket(merged[i])
		bj, sj := timelineStepBucket(merged[j])
		if bi != bj {
			if ascending {
				return bi < bj
			}
			return bi > bj
		}
		if si != sj {
			if ascending {
				return si < sj
			}
			return si > sj
		}
		// Final tie-break: step entries before raw sys events (legacy ordering).
		if (merged[i].StepEntry != nil) != (merged[j].StepEntry != nil) {
			return merged[i].StepEntry != nil
		}
		return false
	})

	return merged
}

// timelineStepBucket maps a unified event onto the step-number axis used to
// order the timeline. Returns (bucket, sub): bucket is the step the row belongs
// to; sub orders rows sharing a bucket (the step row itself before any syscall
// events emitted during that step). SPAWN sinks before all steps (MinInt32) and
// EXIT floats after all steps (MaxInt32); syscall events without a step anchor
// just before EXIT. See mergeUnifiedEvents for why step number, not timestamp,
// is the sort key.
func timelineStepBucket(ue UnifiedEvent) (bucket, sub int) {
	switch ue.Type {
	case EventSpawn:
		return math.MinInt32, 0
	case EventExit:
		return math.MaxInt32, 0
	case EventStep:
		if ue.StepEntry != nil {
			return ue.StepEntry.Summary.Step, 1
		}
		return math.MaxInt32 - 1, 0
	default:
		// Compact / Resume / other syscall events carry a "step" arg from the
		// kernel emit site; anchor them right after the step row of that number.
		if ue.RawEvent != nil {
			if s := getArgInt(ue.RawEvent.Args, "step"); s > 0 {
				return s, 2
			}
		}
		return math.MaxInt32 - 1, 0
	}
}

// seedHistoricalSysEvents generates SPAWN and EXIT events for processes that were
// already in their final state when the dashboard started. This ensures the timeline
// shows meaningful history when opened after a multi-agent run has already completed.
func seedHistoricalSysEvents(processes []vfs.ProcInfo) []UnifiedEvent {
	var events []UnifiedEvent
	for _, p := range processes {
		// Seed SPAWN event using CreatedAt timestamp
		spawnTs := p.CreatedAt
		if spawnTs.IsZero() {
			spawnTs = time.Now()
		}
		events = append(events, UnifiedEvent{
			Type:      EventSpawn,
			Severity:  SevInfo,
			Timestamp: spawnTs,
			PID:       p.PID,
			UUID:      p.UUID,
			Summary:   fmt.Sprintf("↑ SPAWN %s %q", procLabel(p.PID, p.UUID), p.Intent),
		})

		// Seed EXIT event only for dead processes
		if p.State != types.StateDead {
			continue
		}
		exitTs := p.DeadAt
		if exitTs.IsZero() {
			exitTs = spawnTs.Add(time.Millisecond)
		}
		sev := SevInfo
		if ui.IsProcessFailed(p.ExitCode, p.ExitCodeSet, p.Result) {
			sev = SevError
		}
		events = append(events, UnifiedEvent{
			Type:      EventExit,
			Severity:  sev,
			Timestamp: exitTs,
			PID:       p.PID,
			UUID:      p.UUID,
			Summary:   exitEventSummary(p),
			Detail:    p.Result,
		})
	}
	// Sort by timestamp so the timeline renders in chronological order.
	sort.Slice(events, func(i, j int) bool {
		return events[i].Timestamp.Before(events[j].Timestamp)
	})
	return events
}

func sysEventKey(e UnifiedEvent) string {
	return fmt.Sprintf("%s:%d:%s:%d:%s", e.Type, e.PID, e.UUID, e.Timestamp.UnixMilli(), e.Summary)
}

// sysEventDedup deduplicates system events using a seen map.
// Key format: "Type:PID:UUID:TimestampMs:Summary".
// Summary is included so events sharing (Type, PID, UUID, ms) but rendered
// differently — e.g. EventScript's ScriptStmtBegin vs ScriptStmtEnd in the
// same millisecond for a fast statement — survive as separate rows. The
// pattern remains safe for other event types since their Summary is already
// unique per logical row.
func sysEventDedup(events []UnifiedEvent, seen map[string]struct{}) []UnifiedEvent {
	var result []UnifiedEvent
	for _, e := range events {
		key := sysEventKey(e)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, e)
	}
	return result
}

// sysEventFIFO trims system events to maxSysEvents, keeping the newest.
func sysEventFIFO(events []UnifiedEvent, seen map[string]struct{}) []UnifiedEvent {
	if len(events) <= maxSysEvents {
		return events
	}
	// Prune dedup keys for evicted events
	evicted := events[:len(events)-maxSysEvents]
	for _, e := range evicted {
		delete(seen, sysEventKey(e))
	}
	return events[len(events)-maxSysEvents:]
}

// pruneBudgetAlertSeen removes entries for PIDs no longer in the process list.
func pruneBudgetAlertSeen(alertSeen map[types.PID]int, processes []vfs.ProcInfo) {
	active := make(map[types.PID]struct{}, len(processes))
	for _, p := range processes {
		active[p.PID] = struct{}{}
	}
	for pid := range alertSeen {
		if _, exists := active[pid]; !exists {
			delete(alertSeen, pid)
		}
	}
}

// --- helpers ---

// exitEventSummary builds the summary line for an EXIT event.
// For failed exits with a non-empty result, the result snippet replaces the intent
// so the user can see why the process failed directly in the timeline.
// For successful or result-less exits, shows the intent as before.
// Failure judgement uses the authoritative ExitCode path (with text-heuristic
// fallback for legacy snapshots) via ui.IsProcessFailed.
func exitEventSummary(p vfs.ProcInfo) string {
	if p.Result != "" && ui.IsProcessFailed(p.ExitCode, p.ExitCodeSet, p.Result) {
		snippet := truncateRuneSafe(singleLine(p.Result), 70)
		return fmt.Sprintf("↓ EXIT %s ✗ %s", procLabel(p.PID, p.UUID), snippet)
	}
	return fmt.Sprintf("↓ EXIT %s %q", procLabel(p.PID, p.UUID), p.Intent)
}

func getArgInt(args map[string]any, key string) int {
	v, ok := args[key]
	if !ok {
		return 0
	}
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	default:
		return 0
	}
}

func getArgFloat(args map[string]any, key string) float64 {
	v, ok := args[key]
	if !ok {
		return 0
	}
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	default:
		return 0
	}
}

// fetchCompactEventsCmd returns a tea.Cmd that fetches syscall events for a process.
// Creates its own IPC client to avoid racing with the synchronous dashboardTick.
// Only the part of the log after offset is read, and only the syscalls the
// dashboard shows are returned.
func fetchCompactEventsCmd(pid types.PID, uuid string, offset int64, dead bool) tea.Cmd {
	return func() tea.Msg {
		msg := compactEventsMsg{pid: pid, uuid: uuid, from: offset, dead: dead}
		client, err := ipc.Dial(ipc.SocketPath())
		if err != nil {
			msg.err = err
			return msg
		}
		defer client.Close()
		msg.events, msg.next, msg.err = client.ListEventsSince(pid, uuid, offset, dashboardSyscalls)
		return msg
	}
}

// dashboardSyscalls are the syscalls handleCompactEvents turns into timeline
// events.
var dashboardSyscalls = append([]string{"Compact"}, scriptSyscalls...)

// eventsFetchDue reports whether the selected process may have events the
// dashboard has not read yet.
func (m dashboardModel) eventsFetchDue() bool {
	if !m.hasProcessSelected() || !m.connected || m.fetchingCompact {
		return false
	}
	return !m.eventFeed.complete || !m.isSelectedProcessDead()
}

// markPaneUnread sets the unread flag for the given pane (Story 38-4 AC#1).
//
// Returns the updated dashboardModel; callers MUST reassign with the
// returned value (`m = m.markPaneUnread(paneTimeline)`) to persist the
// change under Bubble Tea's value-passing semantics. This mirrors the
// existing `selectProcess` / `clearSearchState` pattern.
//
// Behaviour:
//   - paneType is a fixed iota (paneTree..paneEval); guard with bounds
//     check so a future enum addition cannot corrupt memory.
//   - No-op if the flag is already set (avoids redundant writes that could
//     otherwise be picked up as state changes by an observer).
//
// Performance: O(1), one bounds compare + one bool write.
//
// ASCII fallback: this is a state mutator only; ASCII rendering happens
// later in renderPanelTabsLine (`*` instead of `●`).
func (m dashboardModel) markPaneUnread(p paneType) dashboardModel {
	if int(p) < 0 || int(p) >= len(m.paneHasUnread) {
		return m
	}
	if !m.paneHasUnread[p] {
		m.paneHasUnread[p] = true
	}
	return m
}

// clearPaneUnread removes the unread flag for the given pane (Story 38-4 AC#1).
//
// Called from every pane-switch path: Layer 0 keys 1 / 2-8, Layer 1
// Default tab / shift+tab, plus the AC2/AC3/AC4 cross-pane drill-in
// paths. Idempotent and bounds-checked.
//
// Performance: O(1).
func (m dashboardModel) clearPaneUnread(p paneType) dashboardModel {
	if int(p) < 0 || int(p) >= len(m.paneHasUnread) {
		return m
	}
	m.paneHasUnread[p] = false
	return m
}

// eventTargetPane maps an event Type to the pane that owns it for the
// purposes of cross-pane unread marking (Story 38-4 AC#1 mapping table).
//
// Returns (pane, ok). When ok==false the event has no pane mapping and
// SHOULD NOT trigger a mark — most notably EventImmune which is handled
// via the dedicated AC#4 synthSecurityAlerts path so that synth events
// never appear twice. Step / Compact / Budget / Stall / Error / Syscall
// / Spawn / Exit all flow into Timeline.
func eventTargetPane(eventType string) (paneType, bool) {
	switch eventType {
	case EventStep, EventCompact, EventBudget, EventStall, EventError, EventSyscall, EventSpawn, EventExit, EventScript:
		return paneTimeline, true
	case EventImmune:
		return paneSecurity, true
	default:
		return paneTimeline, false
	}
}

// unreadEventKey returns a stable identity key for an UnifiedEvent used by
// applyUnreadMarks to detect which rows are NEW relative to the previous
// tick (Story 38-4 patch P3 — replaces the brittle length-only gate).
//
// Composition: Type + PID + UUID + Timestamp.UnixNano(). Two events with
// identical fingerprints are considered the same row across ticks; this
// matches the existing sysEventDedup key shape.
func unreadEventKey(ev *UnifiedEvent) string {
	return fmt.Sprintf("%s:%d:%s:%d", ev.Type, ev.PID, ev.UUID, ev.Timestamp.UnixNano())
}

// applyUnreadMarks scans the latest unifiedEvents and marks any non-active
// target panes as unread (Story 38-4 AC#1).
//
// Patch P3 (2026-05-03): the previous implementation used a single
// `prevUnifiedEventCount int` length gate which silently failed in two
// regression scenarios:
//  1. PID switch — `mergeUnifiedEvents` rebuilds the slice from a different
//     filter set; the new len is often smaller, `len(curr) > prev` is false,
//     so the first batch on the new PID never raises a red dot.
//  2. Ring-buffer trim — `mergeUnifiedEvents` may swap rows in place when
//     sysEvents reaches `maxSysEvents`; length stays constant while
//     contents change, so the new event is invisible to the gate.
//
// The fix uses an identity set: every tick we compute the fingerprint of
// the current unifiedEvents and mark a pane unread only for events whose
// fingerprint is NOT in the previous tick's set. PID switches reset the
// set to nil via `handlePIDChange`, which triggers a one-shot "sync without
// marking" path here so the first post-switch tick does not flood the user
// with red dots for events they just selected to look at.
//
// Performance: O(N) over unifiedEvents per tick; N is capped by
// mergeUnifiedEvents to ~maxSysEvents+stepEntries (a few hundred at most).
func (m dashboardModel) applyUnreadMarks() dashboardModel {
	currKeys := make(map[string]struct{}, len(m.unifiedEvents))
	firstSync := m.lastUnreadEventKeys == nil
	for i := range m.unifiedEvents {
		ev := &m.unifiedEvents[i]
		k := unreadEventKey(ev)
		currKeys[k] = struct{}{}
		if firstSync {
			continue
		}
		if _, seen := m.lastUnreadEventKeys[k]; seen {
			continue
		}
		target, ok := eventTargetPane(ev.Type)
		if !ok || target == m.activePane {
			continue
		}
		m = m.markPaneUnread(target)
	}
	m.lastUnreadEventKeys = currKeys
	return m
}

// resolveAlertJumpTarget consumes a pending alertJumpTarget (set by the
// alert+enter path on PID change) and locates the matching cursor on the
// destination pane. Story 38-4 AC#2 extends this to handle EventImmune
// targets by scanning m.security.Alerts.
//
// Code-review patch P5 (2026-05-03): the EventImmune match now requires
// PID + Timestamp.UnixMilli to align — same rationale as the same-PID
// branch in dashboard_keylayers.go: a single agent may have multiple
// deviations sharing the same PID and a PID-only match would silently
// snap to the first one, contradicting which row the user pressed enter
// on. When the precise pair is missing (synth row pruned between tick
// and keypress) we leave the cursor untouched rather than guessing.
func (m dashboardModel) resolveAlertJumpTarget() dashboardModel {
	if m.alertStrip.JumpTarget == nil {
		return m
	}
	target := m.alertStrip.JumpTarget
	m.alertStrip.JumpTarget = nil
	if target.Type == EventImmune {
		targetMs := target.Timestamp.UnixMilli()
		for i, sa := range m.security.Alerts {
			if types.PID(sa.PID) == target.PID && sa.TimestampMs == targetMs {
				m.security.Cursor = i
				securityAdjustScroll(&m)
				break
			}
		}
		return m
	}
	filtered := m.filteredUnifiedEvents()
	for i, ev := range filtered {
		if ev.Type == target.Type && ev.Timestamp.Equal(target.Timestamp) && ev.PID == target.PID {
			m.timeline.StepCursor = i
			m.autoExpandGroupForCursor()
			break
		}
	}
	return m
}

// (diffNewEventsToUnread was removed in Story 38-4 patch P3 — the
// length-based gate it served was replaced by applyUnreadMarks's
// identity-set comparison, which handles PID-switch and ring-buffer
// trim cases the length gate silently skipped.)

// mergeAccumulatedProcs merges a freshly fetched page of processes into the
// accumulated set, keyed by UUID (Story 34.8 AC4). Same UUID → overwrite with
// the newer page data; new UUID → append. Unlike the previous whole-set
// replacement at dashboard.go:634, this preserves processes from earlier pages
// so the cross-page process tree fills in incrementally as more pages load
// (AC5: a child loaded on an earlier page is adopted once its parent arrives on
// a later page, dissolving the "[missing parent …]" synthetic placeholder root).
//
// Ordering is deterministic: existing acc entries keep their position (their
// data refreshed in place when the page carries the same UUID), then page-only
// UUIDs are appended. Entries with an empty UUID can't be deduped, so they are
// passed through verbatim (defensive — real processes always carry a UUID).
func mergeAccumulatedProcs(acc, page []vfs.ProcInfo) []vfs.ProcInfo {
	idx := make(map[string]int, len(acc)+len(page))
	merged := make([]vfs.ProcInfo, 0, len(acc)+len(page))
	for _, p := range acc {
		if p.UUID == "" {
			merged = append(merged, p)
			continue
		}
		if _, ok := idx[p.UUID]; ok {
			continue // collapse any pre-existing duplicates in acc (defensive)
		}
		idx[p.UUID] = len(merged)
		merged = append(merged, p)
	}
	for _, p := range page {
		if p.UUID == "" {
			merged = append(merged, p)
			continue
		}
		if i, ok := idx[p.UUID]; ok {
			merged[i] = p // same UUID → overwrite with the newer page data
			continue
		}
		idx[p.UUID] = len(merged)
		merged = append(merged, p)
	}
	return merged
}

// mergeActiveProcs adds the active processes missing from the loaded pages.
// Records without a UUID (old daemons) are matched by PID.
func mergeActiveProcs(pages, active []vfs.ProcInfo) []vfs.ProcInfo {
	listed := make(map[types.PID]bool, len(pages))
	for _, p := range pages {
		listed[p.PID] = true
	}
	active = slices.DeleteFunc(slices.Clone(active), func(p vfs.ProcInfo) bool {
		return p.UUID == "" && listed[p.PID]
	})
	return mergeAccumulatedProcs(pages, active)
}

// procLabel names a process on screen. Processes that ended before the daemon
// started, or were reaped, are listed with PID 0 and only their UUID tells them
// apart.
func procLabel(pid types.PID, uuid string) string {
	if pid == 0 && uuid != "" {
		return ui.ShortUUID(uuid)
	}
	return fmt.Sprintf("PID %d", pid)
}

// monitorInputProcs is the FALLBACK active-subset filter (Story 34.8 D1,
// code-review): the tick now prefers an authoritative list_procs query and only
// uses this cumulative-set filter when that query fails.
// It isolates the input for the dashboard's realtime monitoring
// consumers (detectSpawnExitEvents / detectBudgetEvents / computeHealthCounts /
// prevProcessPIDs snapshot) from the accumulated tree-render set (Story 34.8 AC6).
//
// Under cumulative accumulation, m.processes grows to hold every historical
// process. Feeding that whole set to the realtime consumers would (a) misreport
// later-page active processes as new SPAWN events, (b) inflate E/W health counts
// with historical dead-process errors, and (c) emit budget alerts for dead
// processes. This helper returns only the subset those consumers should see —
// the live (non-Dead) processes — while m.processes (the full accumulation)
// stays the tree-render source.
//
// Why this is sufficient given most-recent-first paging (AC6 trap): the kernel
// sorts by CreatedAt and the dashboard pages newest-first, so scrolling loads
// progressively OLDER processes — which are overwhelmingly historical (Dead) and
// thus filtered out here, never reaching detectSpawnExitEvents as a false SPAWN.
// In steady state (page range unchanged) the active subset is stable, which the
// 34.8-UNIT-009 green-guard pins down (a PID present in both prev & curr never
// reports SPAWN). The residual edge case — a long-lived active process whose
// CreatedAt is old enough to sit on a not-yet-loaded page — would report a single
// SPAWN the first time its page loads. Story 34.8 D1 (code-review) removed that
// boundary on the primary path by switching to list_procs; this fallback keeps
// the original (imperfect) behavior only for the query-failure case.
func monitorInputProcs(accumulated []vfs.ProcInfo) []vfs.ProcInfo {
	active := make([]vfs.ProcInfo, 0, len(accumulated))
	for _, p := range accumulated {
		if p.State == types.StateDead {
			continue
		}
		active = append(active, p)
	}
	return active
}

// recentDeadFailureWindow bounds how long a just-failed process keeps counting
// toward the title-bar error tally after it goes Dead (Story 34.8 D1,
// code-review). The realtime monitoring input is the active-only list_procs
// result, which by construction can't see a Dead process's failure;
// recentDeadFailures re-injects recently-Dead failures into the health count for
// this window so a fast Running→Dead exit isn't silently dropped from E, while
// older historical failures age out (matching AC6's "current, not historical"
// intent). 60s spans dozens of ~1Hz ticks — long enough to notice, short enough
// that stale errors don't linger.
const recentDeadFailureWindow = 60 * time.Second

// recentDeadFailures returns the accumulated processes that died within `window`
// of `now` AND failed (Story 34.8 D1, code-review). It is fed to
// computeHealthCounts ALONGSIDE the active subset so a process that failed and
// went Dead between ticks still reaches the error tally for a bounded window —
// the active-only monitoring input alone can't, because list_procs (and the
// monitorInputProcs fallback) exclude Dead processes by construction.
//
// Residual boundary (accepted): m.processes is a paginated cumulative set, so a
// failure whose Dead snapshot sits on a not-yet-loaded page is still missed.
// This is strictly better than the pre-fix behavior (every fast Running→Dead
// failure dropped from E); full coverage would need an unpaginated recent-death
// query (out of scope; tracked alongside deferred D2).
func recentDeadFailures(accumulated []vfs.ProcInfo, now time.Time, window time.Duration) []vfs.ProcInfo {
	var out []vfs.ProcInfo
	for _, p := range accumulated {
		if p.State != types.StateDead {
			continue
		}
		if !ui.IsProcessFailed(p.ExitCode, p.ExitCodeSet, p.Result) {
			continue
		}
		// Zero DeadAt (legacy/unknown) is treated as not-recent so stale data
		// can't permanently occupy E.
		if p.DeadAt.IsZero() || now.Sub(p.DeadAt) > window {
			continue
		}
		out = append(out, p)
	}
	return out
}

// realtimeMonitorInputs derives the two process slices the tick's realtime
// monitoring needs (Story 34.8 D1, code-review):
//   - monitor: the authoritative active-only set (the list_procs result, or the
//     monitorInputProcs cumulative-set fallback on query error) — fed to
//     detectSpawnExitEvents / detectBudgetEvents / prevProcessPIDs.
//   - health: monitor PLUS recently-Dead failures, so computeHealthCounts still
//     counts a fast Running→Dead failure into E while stale failures age out.
func (m dashboardModel) realtimeMonitorInputs(activeProcs []vfs.ProcInfo, activeErr error, now time.Time) (monitor, health []vfs.ProcInfo) {
	monitor = activeProcs
	if activeErr != nil {
		monitor = monitorInputProcs(m.processes)
	}
	health = append(append([]vfs.ProcInfo(nil), monitor...), recentDeadFailures(m.processes, now, recentDeadFailureWindow)...)
	return monitor, health
}

// fetchPagedProcs re-fetches every currently-loaded list_all_procs page
// ("most-recent-first", page 0 = newest) and merges them by UUID into one
// cumulative set (Story 34.8 AC4). The caller is responsible for the read
// deadline around this call. Any page error aborts and is returned verbatim so
// the tick handler can apply its existing disconnect/degrade path.
func (m dashboardModel) fetchPagedProcs() (procs []vfs.ProcInfo, total int, hasMore bool, err error) {
	pageSize := m.procPaging.PageSize
	if pageSize <= 0 {
		pageSize = defaultProcPageSize
	}
	pages := max(m.procPaging.LoadedPages, 1)
	for page := range pages {
		pageProcs, t, hm, perr := m.client.ListAllProcsPaged(page*pageSize, pageSize)
		if perr != nil {
			return nil, 0, false, perr
		}
		procs = mergeAccumulatedProcs(procs, pageProcs)
		total, hasMore = t, hm
	}
	return procs, total, hasMore, nil
}

// handleCompactEvents merges the Compact and Script* syscall events of the
// selected process into the system events.
func (m dashboardModel) handleCompactEvents(msg compactEventsMsg) dashboardModel {
	m.fetchingCompact = false
	if msg.pid != m.selectedPID || msg.uuid != m.selectedUUID {
		return m // stale response for a different process
	}
	if msg.err != nil {
		// Story 72.1 AC3: list_events now reports read failures explicitly
		// instead of swallowing them into an empty list. Surface a degraded
		// status line rather than silently ignoring — presentation only,
		// the events semantics are unchanged.
		m.statusMsg = fmt.Sprintf("%s events: %v", statusGlyphWarn(), msg.err)
		m.statusMsgTTL = statusMsgDefaultTTL
		return m
	}
	// An older daemon returns the whole log every time (next is 0), so skip
	// what the previous batch had. Compare against the watermark of that batch:
	// a started event and its completion can share one millisecond.
	seenUntilMs := m.lastCompactEventMs
	if msg.next > 0 {
		seenUntilMs = 0
	}
	m.eventFeed.offset = msg.next
	m.eventFeed.complete = msg.dead && (msg.next == 0 || msg.next == msg.from)
	for _, ev := range msg.events {
		if ev.Syscall == "Compact" && ev.TimestampMs > seenUntilMs {
			m.lastCompactEventMs = max(m.lastCompactEventMs, ev.TimestampMs)
			ue := compactEventFromSyscall(ev)
			ue.UUID = msg.uuid
			deduped := sysEventDedup([]UnifiedEvent{ue}, m.sysEventSeen)
			m.sysEvents = append(m.sysEvents, deduped...)
			m.sysEvents = sysEventFIFO(m.sysEvents, m.sysEventSeen)
			continue
		}
		m = m.mergeScriptEvent(ev, msg.uuid) // Story 43-3: route Script* syscalls
	}
	return m
}

func toggleRecordCmd(pid types.PID, uuid string, currentRecordID string) tea.Cmd {
	return func() tea.Msg {
		client, err := ipc.Dial(ipc.SocketPath())
		if err != nil {
			return recordToggleMsg{pid: pid, uuid: uuid, err: err}
		}
		defer client.Close()

		if currentRecordID == "" {
			recordID, err := client.RecordStart(pid)
			return recordToggleMsg{pid: pid, uuid: uuid, recordID: recordID, err: err}
		}
		count, err := client.RecordStop(pid)
		return recordToggleMsg{pid: pid, uuid: uuid, stopped: true, eventCount: count, err: err}
	}
}
