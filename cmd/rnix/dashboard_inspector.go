package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode/utf8"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/lipgloss"

	"github.com/rnixai/rnix/internal/dashboard/inspector"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/internal/ui"
	"github.com/rnixai/rnix/ipc"
	"github.com/rnixai/rnix/vfs"
)

// Story 38-3 AC#5: package-level compiled regexes for Raw JSON lens syntax
// highlighting. RE2-safe (linear time, no backreferences). Order matters:
// keys are tagged first, then string values, then numbers, then booleans —
// see Dev Notes 6 for why a single-pass tokenizer (replacing the prior 4
// regex passes) prevents nested-coloring corruption — bool/null literals
// and key-shaped substrings inside string values would otherwise be
// re-coloured by later passes (Story 38-3 code review P1+P6).

// searchMatchPos identifies the byte-range location of a single search hit
// inside the Inspector's currently active lens content. Story 38-3 AC#8:
// stored alongside the legacy `searchMatches []int` (line numbers) so the
// Timeline path is unaffected — this struct is Inspector-only.
//
// Story 38-5 PR10 Step 1: 类型迁出至 internal/dashboard/inspector.SearchMatchPos
// （字段全部公开 LineIdx/ByteStart/ByteEnd · cmd/rnix 端 type alias 兼容 · 与
// PR2/PR3/PR4/PR6/PR8 同模式）。
//
//nolint:unused // 通过 alias 暴露给现有 caller。
type searchMatchPos = inspector.SearchMatchPos

// --- Step Inspector (Story 36.1) ---

// enterStepInspector enters the unified Step Inspector overlay.
func (m dashboardModel) enterStepInspector() (tea.Model, tea.Cmd) {
	if m.selectedPID == 0 && m.selectedUUID == "" {
		m.statusMsg = "No process selected"
		m.statusMsgTTL = statusMsgDefaultTTL
		return m, nil
	}
	m.inspector.PrevMode = int(m.viewMode)
	m.viewMode = viewStepInspector
	m.inspector.PID = m.selectedPID
	m.inspector.UUID = m.selectedUUID
	m.inspector.Step = 0
	m.inspector.StepMax = 0
	m.inspector.Steps = nil
	m.inspector.Detail = nil
	m.inspector.PrevDetail = nil
	m.inspector.PrevStep = 0
	m.inspector.CurDetailStep = 0
	m.inspector.Lens = lensConversation
	m.inspector.Fetching = false
	m.inspector.SystemExpanded = false
	// Story 56.4 review patch: reset the Raw lens lazy-load caches on entry.
	// RawByStep is keyed only by step (not PID/UUID), so a stale entry from a
	// previously-inspected process would otherwise bleed into this process's
	// Raw I/O lens (cache hit → no re-fetch → wrong process's request shown).
	m.inspector.RawByStep = nil
	m.inspector.RawParseErrByStep = nil
	// Story 36-5 fix: reset cross-pane search state when entering Inspector to
	// avoid stale searchQuery carried over from Timeline.
	//
	// Story 38-5 PR11 Step 4(c)：SearchPlugin 7 字段重置委托至 SearchPlugin.Reset
	// （commit 69bbe7e 引入）· wrapper 仅保留 inspector-private SearchPos 清理.
	m.search.Reset()
	m.inspector.SearchPos = nil
	// Story 36-6: reset diff/follow state on entry.
	m.inspector.DiffMode = false
	m.inspector.DiffBase = 0
	m.inspector.DiffDelta = 0
	m.inspector.DiffUnfolded = nil
	m.inspector.DiffPicker = false
	m.inspector.DiffPickerCursor = 0
	m.inspector.FollowLive = false

	contentH := m.inspectorContentHeight()
	for i := range m.inspector.Viewports {
		m.inspector.Viewports[i] = viewport.New(
			viewport.WithWidth(m.width),
			viewport.WithHeight(contentH),
		)
		m.inspector.Contents[i] = ""
	}
	m.inspector.Stale = [inspectorLensCount]bool{}

	return m, fetchInspectorStepListCmd(m.selectedPID, m.selectedUUID)
}

// inspectorContentHeight returns the height of the scrollable lens area: what is
// left of the terminal after the title bar, status bar, alert strip and the
// Inspector's own header and footer.
func (m dashboardModel) inspectorContentHeight() int {
	h := m.height
	if h == 0 {
		h = 40 // same fallback as renderDashboard
	}
	area := max(h-m.titleBarHeight()-1-m.alertReserve(), 3)
	return inspector.ContentHeight(area, m.inspectorChromeHeight(m.width))
}

// inspectorChromeHeight counts the header lines plus the one-line footer.
func (m dashboardModel) inspectorChromeHeight(w int) int {
	return strings.Count(m.renderInspectorHeader(w), "\n") + 1
}

// syncInspectorViewports fits the stored viewports to the current layout.
// Scrolling is clamped against the stored height, so a stale one would make the
// last lines unreachable.
func (m dashboardModel) syncInspectorViewports() dashboardModel {
	contentH := m.inspectorContentHeight()
	for i := range m.inspector.Viewports {
		vp := &m.inspector.Viewports[i]
		vp.SetWidth(m.width)
		if vp.Height() != contentH {
			vp.SetHeight(contentH)
			vp.SetYOffset(vp.YOffset())
		}
	}
	return m
}

// fetchInspectorStepListCmd fetches the step summary list for the Inspector.
func fetchInspectorStepListCmd(pid types.PID, uuid string) tea.Cmd {
	return func() tea.Msg {
		client, err := ipc.Dial(ipc.SocketPath())
		if err != nil {
			return inspectorStepListMsg{pid: pid, uuid: uuid, err: err}
		}
		defer client.Close()
		_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))

		var resp *ipc.ListStepsResponse
		if uuid != "" {
			resp, err = client.ListStepsByUUID(uuid, 0)
		} else {
			resp, err = client.ListSteps(pid, 0)
		}
		if err != nil {
			return inspectorStepListMsg{pid: pid, uuid: uuid, err: err}
		}
		return inspectorStepListMsg{pid: pid, uuid: uuid, steps: resp.Steps, total: resp.Total}
	}
}

// fetchInspectorRawCmd lazily fetches the raw LLM request/response capture for a
// specific step (Story 56.4 · CAP-3 路②). Mirrors fetchInspectorDetailCmd but
// hits the get_raw_capture IPC method and reads disk-persisted raw.jsonl — the
// same single backend the strace --raw path and direct IPC callers use (AC#4).
func fetchInspectorRawCmd(pid types.PID, uuid string, step int) tea.Cmd {
	return func() tea.Msg {
		client, err := ipc.Dial(ipc.SocketPath())
		if err != nil {
			return inspectorRawMsg{pid: pid, uuid: uuid, step: step, err: err}
		}
		defer client.Close()
		_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))

		resp, err := client.GetRawCapture(pid, uuid, step)
		if err != nil {
			return inspectorRawMsg{pid: pid, uuid: uuid, step: step, err: err}
		}
		var rc *vfs.RawCapture
		if len(resp.Records) > 0 {
			rec := resp.Records[0]
			rc = &rec
		}
		return inspectorRawMsg{pid: pid, uuid: uuid, step: step, capture: rc, parseErrors: resp.ParseErrors}
	}
}

// maybeFetchInspectorRaw returns a fetch command for the raw capture(s) needed
// by the Raw lens that are not already cached (nil otherwise). Called when the
// Raw lens activates or when the step changes while the Raw lens is active.
// Fetches the focused step; in diff mode it also fetches the diff base step so
// both diff sides render their own record (56.4 review decision 3→1).
func (m dashboardModel) maybeFetchInspectorRaw() tea.Cmd {
	if m.inspector.Lens != lensRaw {
		return nil
	}
	var cmds []tea.Cmd
	if cmd := m.fetchRawForStepIfMissing(m.inspector.Step); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if m.inspector.DiffMode && m.inspector.DiffBase > 0 && m.inspector.DiffBase != m.inspector.Step {
		if cmd := m.fetchRawForStepIfMissing(m.inspector.DiffBase); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	switch len(cmds) {
	case 0:
		return nil
	case 1:
		return cmds[0]
	default:
		return tea.Batch(cmds...)
	}
}

// fetchRawForStepIfMissing issues a raw-capture fetch for one step unless it is
// already cached (a present key, including a cached nil "no record", counts as
// cached). Returns nil when no fetch is needed.
func (m dashboardModel) fetchRawForStepIfMissing(step int) tea.Cmd {
	if m.inspector.RawByStep != nil {
		if _, ok := m.inspector.RawByStep[step]; ok {
			return nil // already cached (incl. cached nil "no record")
		}
	}
	return fetchInspectorRawCmd(m.inspector.PID, m.inspector.UUID, step)
}

// handleInspectorRawMsg caches a lazily-fetched raw capture and rebuilds lens
// content if the Raw lens is still focused on the same step (Story 56.4). Stale
// responses (PID/UUID mismatch) are dropped. capture==nil normally caches a
// negative hit so a step with no raw record is not re-fetched on every redraw —
// EXCEPT while the inspected process is still Running (56.4 review decision
// 2→1): a not-yet-flushed raw.jsonl line would otherwise pin a permanent nil and
// the record would never appear once it lands on disk. For live processes we
// skip caching the nil so a later revisit (incl. Follow-live) re-fetches.
func (m dashboardModel) handleInspectorRawMsg(msg inspectorRawMsg) (dashboardModel, tea.Cmd) {
	if msg.err != nil {
		m.statusMsg = fmt.Sprintf("✗ Raw I/O: %v", msg.err)
		m.statusMsgTTL = statusMsgDefaultTTL
		return m, nil
	}
	if msg.pid != m.inspector.PID || msg.uuid != m.inspector.UUID {
		return m, nil
	}
	// Liveness-aware negative caching (decision 2→1): only cache a nil capture
	// when the process is no longer Running, so live processes whose raw line
	// hasn't been flushed yet can re-fetch.
	if msg.capture == nil {
		if state, known := m.inspectorProcessState(); known && state == types.StateRunning {
			// Still record the parse-error count so a malformed-only step is
			// not silently empty, but leave RawByStep unset to allow re-fetch.
			if m.inspector.RawParseErrByStep == nil {
				m.inspector.RawParseErrByStep = make(map[int]int)
			}
			m.inspector.RawParseErrByStep[msg.step] = msg.parseErrors
			if m.inspector.Lens == lensRaw && msg.step == m.inspector.Step {
				m.rebuildInspectorContents()
			}
			return m, nil
		}
	}
	if m.inspector.RawByStep == nil {
		m.inspector.RawByStep = make(map[int]*vfs.RawCapture)
	}
	if m.inspector.RawParseErrByStep == nil {
		m.inspector.RawParseErrByStep = make(map[int]int)
	}
	m.inspector.RawByStep[msg.step] = msg.capture
	m.inspector.RawParseErrByStep[msg.step] = msg.parseErrors
	m.inspector.Stale[lensRaw] = true
	if m.inspector.Lens == lensRaw && msg.step == m.inspector.Step {
		m.rebuildInspectorContents()
	}
	return m, nil
}

// fetchInspectorDetailCmd fetches a specific step's detail for the Inspector.
func fetchInspectorDetailCmd(pid types.PID, uuid string, step int) tea.Cmd {
	return func() tea.Msg {
		client, err := ipc.Dial(ipc.SocketPath())
		if err != nil {
			return inspectorDetailMsg{pid: pid, uuid: uuid, step: step, err: err}
		}
		defer client.Close()
		_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))

		var detail *ipc.GetStepDetailResponse
		if uuid != "" {
			detail, err = client.GetStepDetailByUUID(uuid, step)
		} else {
			detail, err = client.GetStepDetail(pid, step)
		}
		return inspectorDetailMsg{pid: pid, uuid: uuid, step: step, detail: detail, err: err}
	}
}

// inspectorKey handles key presses in the Step Inspector overlay.
func (m dashboardModel) inspectorKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	m = m.syncInspectorViewports()
	key := msg.String()

	// Story 36-6: Diff base picker intercepts most keys while active.
	if m.inspector.DiffPicker {
		return m.handleDiffPickerKey(key)
	}

	// Story 36-5: search mode input handling takes priority.
	if m.search.Mode {
		return m.handleInspectorSearchKey(key)
	}

	switch key {
	case "q":
		return m, tea.Quit
	case "esc":
		// Clear active search highlights before closing
		if m.search.Query != "" {
			m.search.Query = ""
			m.search.Matches = nil
			m.inspector.SearchPos = nil
			m.search.MatchIdx = 0
			m.search.Reverse = false
			m.rebuildInspectorContents()
			return m, nil
		}
		// Story 36-6: Esc also exits diff mode if active
		if m.inspector.DiffMode {
			m = m.exitInspectorDiff()
			return m, nil
		}
		// Story 36-6: Esc also stops follow live (via helper so the user sees
		// the standard off-status line, consistent with other exit paths).
		if m.inspector.FollowLive {
			m = m.stopFollowLiveWithStatus()
		}
		m.viewMode = viewMode(m.inspector.PrevMode)
		return m, nil

	// Lens switching: 1-6 (doesn't stop follow — just changing viewpoint)
	case "1":
		return m.switchInspectorLens(lensConversation), nil
	case "2":
		return m.switchInspectorLens(lensSystem), nil
	case "3":
		return m.switchInspectorLens(lensToolIO), nil
	case "4":
		return m.switchInspectorLens(lensMeta), nil
	case "5":
		return m.switchInspectorLens(lensRawJSON), nil
	case "6":
		// Story 56.4: Raw I/O lens — 切入时懒加载该 step 的 raw 记录（仅当未缓存）。
		m = m.switchInspectorLens(lensRaw)
		if cmd := m.maybeFetchInspectorRaw(); cmd != nil {
			return m, cmd
		}
		return m, nil

	// Step navigation (index-based for sparse step support)
	case "h", "left":
		// Story 36-6: Follow auto-off on back-step
		m = m.stopFollowLiveWithStatus()
		if m.inspector.Fetching || len(m.inspector.Steps) == 0 {
			return m, nil
		}
		idx := m.findStepIndex(m.inspector.Step)
		if idx <= 0 {
			return m, nil
		}
		newStep := m.inspector.Steps[idx-1].Step
		m.inspector.Step = newStep
		// Story 36-6: keep diff base relative
		if m.inspector.DiffMode {
			m = m.slideDiffBase(newStep)
		}
		m.inspector.Fetching = true
		return m, fetchInspectorDetailCmd(m.inspector.PID, m.inspector.UUID, newStep)
	case "l", "right":
		if m.inspector.Fetching || len(m.inspector.Steps) == 0 {
			return m, nil
		}
		idx := m.findStepIndex(m.inspector.Step)
		if idx < 0 || idx >= len(m.inspector.Steps)-1 {
			return m, nil
		}
		newStep := m.inspector.Steps[idx+1].Step
		// Story 36-6: follow auto-off unless advancing to latest step
		if newStep != m.inspector.Steps[len(m.inspector.Steps)-1].Step {
			m = m.stopFollowLiveWithStatus()
		}
		m.inspector.Step = newStep
		if m.inspector.DiffMode {
			m = m.slideDiffBase(newStep)
		}
		m.inspector.Fetching = true
		return m, fetchInspectorDetailCmd(m.inspector.PID, m.inspector.UUID, newStep)
	case "H", "home":
		// Story 36-6: Follow auto-off on back-step
		m = m.stopFollowLiveWithStatus()
		if len(m.inspector.Steps) == 0 || m.inspector.Fetching {
			return m, nil
		}
		firstStep := m.inspector.Steps[0].Step
		if firstStep == m.inspector.Step {
			return m, nil
		}
		m.inspector.Step = firstStep
		if m.inspector.DiffMode {
			m = m.slideDiffBase(firstStep)
		}
		m.inspector.Fetching = true
		return m, fetchInspectorDetailCmd(m.inspector.PID, m.inspector.UUID, firstStep)
	case "L", "end":
		if len(m.inspector.Steps) == 0 || m.inspector.Fetching {
			return m, nil
		}
		lastStep := m.inspector.Steps[len(m.inspector.Steps)-1].Step
		if lastStep == m.inspector.Step {
			return m, nil
		}
		m.inspector.Step = lastStep
		if m.inspector.DiffMode {
			m = m.slideDiffBase(lastStep)
		}
		m.inspector.Fetching = true
		return m, fetchInspectorDetailCmd(m.inspector.PID, m.inspector.UUID, lastStep)

	// Copy
	case "y":
		content, ok := m.inspectorPlainContent()
		if !ok {
			m.statusMsg = "No step data to copy"
			m.statusMsgTTL = statusMsgDefaultTTL
			return m, nil
		}
		charCount := utf8.RuneCountInString(content)
		m.statusMsg = fmt.Sprintf("copied %s chars", formatCharCount(charCount))
		m.statusMsgTTL = statusMsgDefaultTTL
		return m, tea.SetClipboard(content)

	// Open full in $PAGER
	case "o":
		return m.openInspectorInPager()

	// Enter: toggle diff fold, expand system lens, or scroll
	case "enter":
		// Story 36-6: in diff mode, Enter toggles all fold regions at once
		if m.inspector.DiffMode {
			m = m.toggleAllDiffFolds()
			return m, nil
		}
		if m.inspector.Lens == lensSystem && !m.inspector.SystemExpanded {
			m.inspector.SystemExpanded = true
			if m.inspector.Detail != nil {
				m.rebuildInspectorContents()
			}
			return m, nil
		}
		// Fall through to viewport scroll
		lens := m.inspector.Lens
		var cmd tea.Cmd
		m.inspector.Viewports[lens], cmd = m.inspector.Viewports[lens].Update(msg)
		return m, cmd

	// Story 36-6: Diff mode toggle / dd picker
	case "d":
		return m.handleInspectorDiffKey()

	// Story 36-6: Follow live toggle
	case "F", "shift+F":
		return m.toggleFollowLive()

	// Story 36-5: Search entry for Conversation / Tool I/O / System / Meta / Raw lenses
	case "/":
		// Story 36-6: stop follow when entering search
		m = m.stopFollowLiveWithStatus()
		// Story 36-5 P-2: clear stale highlight from previous search BEFORE
		// resetting searchQuery, so rebuildInspectorContents sees the no-query
		// path and renders raw content. Without this, the next FindMatches runs
		// over content that already contains reverse-render ANSI escapes from
		// the prior search, causing phantom matches on `\x1b[7m`.
		hadPrior := m.search.Query != ""
		// Story 38-5 PR11 Step 4(c)：Mode+Query+Reverse 委托 SearchPlugin.EnterSearchMode
		m.search.EnterSearchMode(false)
		m.search.Matches = nil
		m.inspector.SearchPos = nil
		m.search.MatchIdx = 0
		if hadPrior {
			m.rebuildInspectorContents()
		}
		return m, nil

	// Story 36-6: Reverse search `?`
	case "?":
		m = m.stopFollowLiveWithStatus()
		hadPrior := m.search.Query != ""
		m.search.EnterSearchMode(true)
		m.search.Matches = nil
		m.inspector.SearchPos = nil
		m.search.MatchIdx = 0
		if hadPrior {
			m.rebuildInspectorContents()
		}
		return m, nil

	// Story 36-6: Ctrl-/ cross-lens search placeholder (Story 36-7)
	case "ctrl+_", "ctrl+/":
		m.search.CrossLens = true
		m.statusMsg = "Cross-lens search: TODO (Story 36-7)"
		m.statusMsgTTL = statusMsgDefaultTTL
		return m, nil

	// Story 36-5: Cycle through current search matches
	case "n":
		return m.inspectorJumpSearchMatch(+1), nil
	case "N", "shift+N":
		return m.inspectorJumpSearchMatch(-1), nil

	default:
		// Story 36-5: j/k/PgUp/PgDn/Ctrl-d/u/g/G/home/end → viewport scroll.
		// Story 36-6: back-scrolling stops follow live.
		if isBackScrollKey(key) {
			m = m.stopFollowLiveWithStatus()
		}
		lens := m.inspector.Lens
		vp := m.inspector.Viewports[lens]
		if ui.HandleListKey(key, &vp, nil, 0, ui.ListNavOpts{}) {
			m.inspector.Viewports[lens] = vp
			return m, nil
		}
		var cmd tea.Cmd
		m.inspector.Viewports[lens], cmd = m.inspector.Viewports[lens].Update(msg)
		return m, cmd
	}
}

// isBackScrollKey — thin wrapper · 见 internal/dashboard/inspector.IsBackScrollKey
// Story 38-5 PR11 Step 4(a-2): 主体迁出至 inspector 包。Story 36-6 AC-13 Follow Live
// 自动关闭判定的键位列表完整保留。
func isBackScrollKey(key string) bool {
	return inspector.IsBackScrollKey(key)
}

// stopFollowLiveWithStatus disables inspectorFollowLive and emits the
// user-facing status line described in Story 36-6 AC-13. No-op if follow is
// already off.
// stopFollowLiveWithStatus disables inspectorFollowLive and emits the
// user-facing status line described in Story 36-6 AC-13. No-op if follow is
// already off.
//
// Story 38-5 PR11 Step 4(c)：state mutation + idempotent 判定主体迁出至
// internal/dashboard/inspector.StopFollowLive（含 FollowLiveStoppedMsg 公开
// 常量）· wrapper 仅保留 m.statusMsg / statusMsgTTL 副作用.
func (m dashboardModel) stopFollowLiveWithStatus() dashboardModel {
	var stopped bool
	m.inspector, stopped = inspector.StopFollowLive(m.inspector)
	if stopped {
		m.statusMsg = inspector.FollowLiveStoppedMsg
		m.statusMsgTTL = statusMsgDefaultTTL
	}
	return m
}

// handleInspectorSearchKey handles keystrokes while the Inspector is in
// search-input mode. Story 36-5 AC-12; Story 36-6 adds reverse flag.
func (m dashboardModel) handleInspectorSearchKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "esc":
		m.search.Mode = false
		m.search.Query = ""
		m.search.Matches = nil
		m.inspector.SearchPos = nil
		m.search.MatchIdx = 0
		m.search.Reverse = false
		m.rebuildInspectorContents()
		return m, nil
	case "enter":
		m.search.Mode = false
		// Story 36-5 P-3: empty-query short-circuit (parity with Timeline). Without
		// this guard, FindMatches("") returns nil and we'd spam "No matches for """.
		if m.search.Query == "" {
			return m, nil
		}
		if m.inspector.Detail != nil {
			m.rebuildInspectorContents() // search the full text, not the shortened one
		} else {
			m.refreshInspectorSearchMatches()
		}
		if len(m.search.Matches) == 0 {
			m.statusMsg = fmt.Sprintf("No matches for %q", m.search.Query)
			m.statusMsgTTL = statusMsgDefaultTTL
			// Story 36-6: TTL for "No matches" notice
			m.search.NoMatchExpireAt = time.Now().Add(3 * time.Second)
			return m, nil
		}
		// Story 36-6 AC-6: reverse search jumps to the last match first.
		if m.search.Reverse {
			m.search.MatchIdx = len(m.search.Matches) - 1
		} else {
			m.search.MatchIdx = 0
		}
		m.showInspectorContent()
		m.scrollInspectorToCurrentMatch()
		return m, nil
	case "backspace", " ", "space":
		// Story 38-5 PR11 Step 4(c)：backspace / space 累积主体迁出至
		// SearchPlugin.HandleInputKey · 复用 timeline 同模式（与 inspector
		// esc 分支不同：esc 需清理 inspector-private 字段，无法整体迁出）。
		m.search.HandleInputKey(key)
		return m, nil
	default:
		// Story 38-5 PR11 Step 4(c)：单字符累积委托 SearchPlugin.HandleInputKey ·
		// multi-char 键 fallback 为 noop 与原 default 分支语义等价。
		m.search.HandleInputKey(key)
		return m, nil
	}
}

func (m *dashboardModel) refreshInspectorSearchMatches() {
	// One entry per occurrence: a line can be longer than the screen, so n/N has
	// to stop at each match in it.
	m.inspector.SearchPos = findInspectorMatchesByPos(m.inspector.Contents[m.inspector.Lens], m.search.Query)
	m.search.Matches = nil
	for _, p := range m.inspector.SearchPos {
		m.search.Matches = append(m.search.Matches, p.LineIdx)
	}
	m.search.MatchIdx = max(min(m.search.MatchIdx, len(m.search.Matches)-1), 0)
}

// inspectorSearchActive reports whether a confirmed search is shown.
func (m dashboardModel) inspectorSearchActive() bool {
	return m.search.Query != "" && !m.search.Mode
}

// findInspectorMatchesByPos locates every case-insensitive substring match of
// `query` inside `content` and returns the per-occurrence byte ranges along
// with the line index. Story 38-3 AC#8: this is the byte-position counterpart
// to `ui.FindMatches` (which returns only line numbers). Lives inside the
// inspector package so the listnav search contract stays unchanged.
//
// Empty query returns nil. Search uses Go's regexp engine with the (?i)
// case-insensitive flag, which performs Unicode-aware case folding while
// reporting byte offsets in the original content. This avoids the per-line
// `strings.ToLower` round-trip that previously corrupted byte offsets when a
// rune's lowercase form had a different byte length (e.g. `İ` U+0130 → `i`,
// 2 bytes → 1 byte) — Story 38-3 code review P5.
//
// Byte offsets are reported in the original `content` so subsequent highlight
// rendering can reuse them directly.
// findInspectorMatchesByPos — thin wrapper · 见 internal/dashboard/inspector.FindInspectorMatchesByPos
// Story 38-5 PR11 Step 4(a-2): 主体迁出至 inspector 包。Story 38-3 AC#8 词级搜索行为完整保留。
func findInspectorMatchesByPos(content, query string) []searchMatchPos {
	return inspector.FindInspectorMatchesByPos(content, query)
}

// clearSearchState resets dashboard search-related fields. Used when leaving
// search context due to pane / mode change. Story 36-5 P-1.
//
// Story 38-5 PR11 Step 4(c)：SearchPlugin 共享字段重置委托至 SearchPlugin.Reset
// （含 Mode/Query/Matches/MatchIdx/Reverse/CrossLens/NoMatchExpireAt 7 字段）。
// cmd/rnix wrapper 仅保留 inspector-private 字段清理（SearchPos）。
func (m dashboardModel) clearSearchState() dashboardModel {
	m.search.Reset()
	m.inspector.SearchPos = nil
	return m
}

func (m dashboardModel) inspectorJumpSearchMatch(dir int) dashboardModel {
	// Story 38-5 PR11 Step 4(c)：索引环绕 + Reverse 翻转主体迁出至
	// SearchPlugin.JumpMatch · wrapper 保留 scrollInspectorToCurrentMatch 副作用.
	if !m.search.JumpMatch(dir) {
		return m
	}
	m.showInspectorContent() // the current match has its own color
	m.scrollInspectorToCurrentMatch()
	return m
}

func (m *dashboardModel) scrollInspectorToCurrentMatch() {
	if m.search.MatchIdx >= len(m.inspector.SearchPos) {
		return
	}
	row := inspector.WrappedRow(m.inspector.Contents[m.inspector.Lens],
		m.inspector.SearchPos[m.search.MatchIdx], m.inspectorWrapWidth())
	m.inspector.Viewports[m.inspector.Lens].SetYOffset(row)
}

func (m dashboardModel) inspectorWrapWidth() int { return max(m.width-2, 1) }

func (m dashboardModel) switchInspectorLens(lens inspectorLens) dashboardModel {
	m.inspector.Lens = lens
	// Story 36-6 fix (AC-6): when diff mode is active, recompute diff for the new
	// lens. Diff-line indices are lens-specific, so stale unfold keys must drop.
	if m.inspector.DiffMode {
		m.inspector.DiffUnfolded = make(map[int]bool)
		// Story 38-3 AC#7: refresh diff-mark cache for tab indicators.
		m.refreshInspectorDiffLensMarks()
	}
	if m.inspector.DiffMode || m.inspectorSearchActive() {
		// The diff and the matches belong to one lens.
		m.rebuildInspectorContents()
	} else if m.inspector.Stale[lens] || m.inspector.Contents[lens] == "" {
		vp := &m.inspector.Viewports[lens]
		offset := vp.YOffset()
		m.buildInspectorLens()
		vp.SetYOffset(offset) // each lens keeps its scroll position
	}
	return m
}

// inspectorPlainContent returns the whole content of the current lens (the diff
// in diff mode) as plain text for the clipboard and the pager: not shortened to
// what the lens shows, and without colors. ok is false before a step is loaded.
func (m dashboardModel) inspectorPlainContent() (content string, ok bool) {
	detail := m.inspector.Detail
	if detail == nil {
		return "", false
	}
	if m.inspector.DiffMode {
		if base := m.lookupDiffBaseDetail(); base != nil {
			return inspector.StripANSI(m.buildDiffLensContent(m.inspector.Lens, base, detail)), true
		}
	}
	switch m.inspector.Lens {
	case lensMeta:
		return inspector.StripANSI(m.buildMetaLens(detail)), true
	case lensRawJSON:
		data, err := json.MarshalIndent(detail, "", "  ")
		if err != nil {
			return fmt.Sprintf("JSON marshal error: %v", err), true
		}
		return string(data), true
	default:
		return m.buildFullLensContent(m.inspector.Lens, detail, nil), true
	}
}

// openInspectorInPager writes current lens full content to a temp file and opens $PAGER.
func (m dashboardModel) openInspectorInPager() (tea.Model, tea.Cmd) {
	detail := m.inspector.Detail
	if detail == nil {
		m.statusMsg = "No step data to open"
		m.statusMsgTTL = statusMsgDefaultTTL
		return m, nil
	}

	lensNames := [inspectorLensCount]string{"conversation", "system", "toolio", "meta", "rawjson", "raw"}
	content, _ := m.inspectorPlainContent()

	tmpFile := fmt.Sprintf("/tmp/rnix-step-%s-%d-%s.txt",
		m.inspector.UUID, m.inspector.Step, lensNames[m.inspector.Lens])

	if err := os.WriteFile(tmpFile, []byte(content), 0o600); err != nil {
		m.statusMsg = fmt.Sprintf("write error: %v", err)
		m.statusMsgTTL = statusMsgDefaultTTL
		return m, nil
	}

	// Split PAGER to support flags (e.g. "less -R")
	parts := strings.Fields(os.Getenv("PAGER"))
	if len(parts) == 0 {
		parts = []string{"less"}
	}
	args := append(parts[1:], tmpFile)
	c := exec.Command(parts[0], args...)
	return m, tea.ExecProcess(c, func(err error) tea.Msg {
		os.Remove(tmpFile) // clean up temp file after pager exits
		return execResultMsg{err: err}
	})
}

// renderInspectorHeader renders everything above the lens area. Every part ends
// with a newline.
func (m dashboardModel) renderInspectorHeader(w int) string {
	var b strings.Builder

	// Step Rail (top)
	b.WriteString(m.renderStepRail(w))
	b.WriteString("\n")

	// Story 38-3 AC#6: thumbnail bar (2 lines: glyph row + number row) only
	// when the terminal is tall enough; below 20 rows the legacy 4-line chrome
	// is preserved (no thumbnail).
	if m.height >= 20 {
		thumb := m.renderStepThumbnailBar(w)
		if thumb != "" {
			b.WriteString(thumb)
			b.WriteString("\n")
		}
	}

	// Lens Tabs
	b.WriteString(m.renderLensTabs(w))
	b.WriteString("\n")

	// Story 36-6: Diff base picker overlay — rendered above the content area
	if m.inspector.DiffPicker {
		b.WriteString(renderDiffBasePicker(m.inspector.Steps, m.inspector.DiffPickerCursor, w))
		b.WriteString("\n")
	}
	return b.String()
}

// renderStepInspector renders the full-screen Step Inspector overlay in h lines.
func (m dashboardModel) renderStepInspector(w, h int) string {
	var b strings.Builder
	b.WriteString(m.renderInspectorHeader(w))
	contentH := inspector.ContentHeight(h, m.inspectorChromeHeight(w))

	// Content area — current lens viewport
	lens := m.inspector.Lens
	content := m.inspector.Contents[lens]
	if content == "" && m.inspector.Detail == nil {
		if m.inspector.Fetching {
			content = "  (loading...)"
		} else if len(m.inspector.Steps) == 0 {
			content = "  No step data recorded for this process.\n  (Process may have failed before completing any reasoning step)"
		}
		// Set viewport content so it renders through viewport.View()
		if content != "" && m.inspector.Viewports[lens].Width() > 0 {
			m.inspector.Viewports[lens].SetContent(content)
		}
	}

	if m.inspector.Viewports[lens].Width() > 0 {
		m.inspector.Viewports[lens].SetHeight(contentH)
		b.WriteString(m.inspector.Viewports[lens].View())
	} else {
		wrapped := inspector.WrapContent(content, max(m.width-2, 1))
		b.WriteString(clipLines(wrapped, contentH))
	}

	// Footer
	b.WriteString("\n")
	b.WriteString(m.renderInspectorFooter())

	return b.String()
}

// renderStepRail renders the top step navigation rail.
//
// Story 38-3 AC#6 redesigns the rail into a single line of pipe-separated
// (`│` / ASCII `|`) field groups, each in a role-specific color:
//
//	Step Inspector | PID 12 | 14:32 | Step 5/12 | tool_call | ⧖42ms | ⇅3.2k→1.1k tok
//	  └── orange ──┘ └ dim ┘ └────┘ └─ accent ─┘ └─ green ──┘ └────┘ └─────────────┘
//
// Diff base badge (`vs #<n>` yellow) and Follow live (`● FOLLOW` red) append
// to the line when the corresponding mode is active. ASCII mode degrades the
// `│` separator and the `⧖`/`⇅`/`●` glyphs.
func (m dashboardModel) renderStepRail(w int) string {
	var b strings.Builder

	ascii := ui.IsASCIIMode()
	sep := " │ "
	if ascii {
		sep = " | "
	}

	titleStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(ui.ColorReplay)).Bold(true)
	dim := lipgloss.NewStyle().Foreground(lipgloss.Color(ui.ColorMuted))
	accent := lipgloss.NewStyle().Foreground(lipgloss.Color(ui.ColorReplay)).Bold(true)
	actionStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(ui.ColorSuccess))
	warn := lipgloss.NewStyle().Foreground(lipgloss.Color(ui.ColorWarning)).Bold(true)
	follow := lipgloss.NewStyle().Foreground(lipgloss.Color(ui.ColorError)).Bold(true)

	b.WriteString(" ")
	b.WriteString(titleStyle.Render("Step Inspector"))
	b.WriteString(sep)
	if m.inspector.PID == 0 && m.inspector.UUID != "" {
		b.WriteString(ui.ShortUUID(m.inspector.UUID))
	} else {
		b.WriteString(dim.Render("PID "))
		fmt.Fprintf(&b, "%d", m.inspector.PID)
	}

	// Wall clock (HH:MM only, sourced from process CreatedAt)
	for _, p := range m.processes {
		if p.PID == m.inspector.PID && (m.inspector.UUID == "" || p.UUID == m.inspector.UUID) {
			if !p.CreatedAt.IsZero() {
				b.WriteString(sep)
				b.WriteString(ui.FormatWallClockShort(p.CreatedAt))
			}
			break
		}
	}

	if m.inspector.Detail != nil {
		step := m.inspector.Step
		maxStep := m.inspector.StepMax
		b.WriteString(sep)
		b.WriteString(dim.Render("Step "))
		b.WriteString(accent.Render(fmt.Sprintf("%d", step)))
		b.WriteString(dim.Render(fmt.Sprintf("/%d", maxStep)))

		// Story 36-6: diff base badge
		if m.inspector.DiffMode {
			b.WriteString(" ")
			b.WriteString(warn.Render(fmt.Sprintf("vs #%d", m.inspector.DiffBase)))
		}

		if m.inspector.Detail.Action != "" {
			b.WriteString(sep)
			b.WriteString(actionStyle.Render(m.inspector.Detail.Action))
		}

		// Duration (from tool call)
		if m.inspector.Detail.ToolDurationMs > 0 {
			b.WriteString(sep)
			if ascii {
				fmt.Fprintf(&b, "%.0fms", m.inspector.Detail.ToolDurationMs)
			} else {
				fmt.Fprintf(&b, "⧖%.0fms", m.inspector.Detail.ToolDurationMs)
			}
		}

		// Token counts
		//
		// Spec step-inspector-data-fidelity 缺陷 3：优先用真实 Input/Output 拆分,
		// 退化时才用旧的 Request/Response（很可能是 0/total 误导值）。
		reqTok := m.inspector.Detail.InputTokens
		respTok := m.inspector.Detail.OutputTokens
		if reqTok == 0 && respTok == 0 {
			reqTok = m.inspector.Detail.RequestTokens
			respTok = m.inspector.Detail.ResponseTokens
		}
		cachedTok := m.inspector.Detail.CachedInputTokens
		if reqTok > 0 || respTok > 0 {
			b.WriteString(sep)
			if ascii {
				fmt.Fprintf(&b, "%s->%s tok", formatTokenCount(reqTok), formatTokenCount(respTok))
			} else {
				fmt.Fprintf(&b, "⇅%s→%s tok", formatTokenCount(reqTok), formatTokenCount(respTok))
			}
			if cachedTok > 0 {
				fmt.Fprintf(&b, " (cached %s)", formatTokenCount(cachedTok))
			}
		}
	}

	// Story 36-6: Follow live indicator
	if m.inspector.FollowLive {
		label := " ● FOLLOW"
		if ascii {
			label = " [FOLLOW]"
		}
		b.WriteString(follow.Render(label))
	}

	// Truncate to width.
	//
	// Story 38-3 review P19: prior implementation cast the full string
	// (including ANSI SGR sequences) to a rune slice and sliced at `w`
	// runes. When the cut landed inside an escape sequence the trailing
	// `m` byte was lost and colour leaked through to subsequent rail
	// content / thumbnail / tabs. truncateANSIRunes below tracks ANSI
	// state so cuts always land between visible runes, and emits an
	// `\x1b[0m` reset when an SGR was open at the cut.
	result := b.String()
	if w > 0 {
		result = truncateANSIRunes(result, w)
	}
	return result
}

// truncateANSIRunes — thin wrapper · 见 internal/dashboard/inspector.TruncateANSIRunes
//
// Story 38-5 PR11 Step 4(a-2): 主体迁出至 inspector 包。本端保留同名 wrapper
// 让 cmd/rnix 内部 caller（renderStepRail line 786）调用契约不变。
func truncateANSIRunes(s string, maxCols int) string {
	return inspector.TruncateANSIRunes(s, maxCols)
}

// renderStepThumbnailBar emits the two-line thumbnail strip below the Step
// Rail. Story 38-3 AC#6:
//
//	Line 1 — glyphs: ◆ for loaded steps, ◈ for the current diff base.
//	         The currently focused step uses ColorReplay orange + Bold;
//	         the others tint by step kind (error → red, tool → green,
//	         reasoning → blue, unknown → dim).
//	Line 2 — right-aligned 2-column step numbers (e.g. " 1", "10") with the
//	         current step highlighted in ColorReplay + Bold.
//
// Each thumbnail occupies a fixed 2-column slot so that the glyph row and
// number row stay column-aligned even when step numbers cross 1↔2 digits.
// Thumbnails are separated by a single space, giving 3 columns per slot
// (slot + separator). When the bar would exceed `w` columns, the trailing
// thumbnails are dropped so the row never wraps.
//
// When the loaded list exceeds 50 steps the bar collapses to a window of
// ~20-step head/tail with a centered current step (compressThumbnailWindow).
// The bar returns "" when the terminal is too short (handled by the caller
// via inspectorContentHeight branching on m.height ≥ 20) or when there are
// no steps loaded.
//
// ASCII mode: ◆/◇/◈ degrade to */./+.
//
// Story 38-3 code review fixes:
//   - P3: removed the misleading `case s.Step == 0 → unloaded` branch;
//     Step==0 is a valid first-step number, not a sentinel for not-loaded
//     (the sentinel is Step==-1, set by compressThumbnailWindow).
//   - P4: glyph row and number row are now padded to a uniform 2-column
//     slot so multi-digit steps don't shear the visual alignment.
//   - P10: the previously-discarded `w` parameter now caps how many
//     thumbnails are emitted, preventing the bar from overflowing narrow
//     terminals after compression (~41 visible thumbnails @ 50+ steps).
func (m dashboardModel) renderStepThumbnailBar(w int) string {
	if len(m.inspector.Steps) == 0 {
		return ""
	}
	ascii := ui.IsASCIIMode()
	cur := m.inspector.Step
	steps := m.inspector.Steps

	// Compress window for >50 steps (AC#6).
	if len(steps) > 50 {
		steps = compressThumbnailWindow(m.inspector.Steps, cur, 20)
	}

	// Cap visible thumbnails to fit width: leading space + N slots of 2 cols
	// each + (N-1) single-space separators ≤ w. Solve: 1 + 3N - 1 ≤ w ⇒
	// N ≤ w / 3. We keep N≥1 so the current step is always visible.
	if w > 3 && len(steps)*3 > w {
		maxSlots := max(w/3, 1)
		steps = trimThumbnailToWidth(steps, cur, maxSlots)
	}

	current := lipgloss.NewStyle().Foreground(lipgloss.Color(ui.ColorReplay)).Bold(true)
	red := lipgloss.NewStyle().Foreground(lipgloss.Color(ui.ColorError))
	green := lipgloss.NewStyle().Foreground(lipgloss.Color(ui.ColorSuccess))
	blue := lipgloss.NewStyle().Foreground(lipgloss.Color(ui.ColorAgent))
	muted := lipgloss.NewStyle().Foreground(lipgloss.Color(ui.ColorMuted))
	warn := lipgloss.NewStyle().Foreground(lipgloss.Color(ui.ColorWarning))

	loaded := "◆"
	diff := "◈"
	if ascii {
		loaded = "*"
		diff = "+"
	}

	var glyphRow strings.Builder
	var numRow strings.Builder
	glyphRow.WriteString(" ")
	numRow.WriteString(" ")

	for i, s := range steps {
		if i > 0 {
			glyphRow.WriteString(" ")
			numRow.WriteString(" ")
		}
		// Compression sentinel (Step==-1) inserted by compressThumbnailWindow.
		if s.Step == -1 {
			glyphRow.WriteString(muted.Render("… "))
			numRow.WriteString("  ")
			continue
		}

		isCurrent := s.Step == cur
		isDiffBase := m.inspector.DiffMode && s.Step == m.inspector.DiffBase

		// Glyph color (current > diff > kind). Each glyph is followed by a
		// trailing space so the slot occupies exactly 2 columns (matching
		// the 2-column right-aligned step number below).
		var glyph string
		switch {
		case isCurrent:
			glyph = current.Render(loaded)
		case isDiffBase:
			glyph = warn.Render(diff)
		case s.HasError:
			glyph = red.Render(loaded)
		case s.ToolPath != "":
			glyph = green.Render(loaded)
		default:
			glyph = blue.Render(loaded)
		}
		glyphRow.WriteString(glyph + " ")

		// Number row: 2-column right-aligned, current highlighted.
		numStr := fmt.Sprintf("%2d", s.Step)
		if isCurrent {
			numRow.WriteString(current.Render(numStr))
		} else {
			numRow.WriteString(muted.Render(numStr))
		}
	}

	return glyphRow.String() + "\n" + numRow.String()
}

// trimThumbnailToWidth — thin wrapper · 见 internal/dashboard/inspector.TrimThumbnailToWidth
// Story 38-5 PR11 Step 4(a-2): 主体迁出至 inspector 包。
func trimThumbnailToWidth(steps []ipc.StepSummaryWire, cur, maxSlots int) []ipc.StepSummaryWire {
	return inspector.TrimThumbnailToWidth(steps, cur, maxSlots)
}

// compressThumbnailWindow — thin wrapper · 见 internal/dashboard/inspector.CompressThumbnailWindow
// Story 38-5 PR11 Step 4(a-2): 主体迁出至 inspector 包。Story 38-3 review P14 的
// "current 缺失返回最近 tail + 前置 sentinel" 边界行为完整保留。
func compressThumbnailWindow(all []ipc.StepSummaryWire, cur, side int) []ipc.StepSummaryWire {
	return inspector.CompressThumbnailWindow(all, cur, side)
}

// stripANSIApprox — thin wrapper · 见 internal/dashboard/inspector.StripANSIApprox
//
// Story 38-5 PR11 Step 4(a-2): 主体迁出至 inspector 包。
// 本 wrapper 必须保留：dashboard_inspector_visual_test.go 在 ~30 处调用此
// 函数作为 ANSI byte 比较的 normalizer（38-3 视觉契约 profile-tolerant 测试）。
func stripANSIApprox(s string) string {
	return inspector.StripANSIApprox(s)
}

// renderLensTabs renders the lens selector tabs.
//
// Story 38-3 AC#7 visual changes:
//   - Inactive tabs keep the numeric prefix (was just label) so 1-5 stays
//     visible regardless of focus.
//   - Tab separator widened from 1 → 2 spaces to reduce visual crowding.
//   - When `inspectorDiffMode` is active, lenses whose content differs
//     between current and base step append a yellow `*` to the label.
//     The marks are pre-computed in `inspectorDiffLensMarks` and refreshed
//     only on lens / base / current transitions to keep render cost flat.
//
// ASCII mode: numeric prefix degrades from ❶❷❸❹❺ to 1-5; `*` marker stays as
// is. Active tab keeps its `[label]` brackets + Bold.
func (m dashboardModel) renderLensTabs(w int) string {
	ascii := ui.IsASCIIMode()

	type lensInfo struct {
		key   string
		label string
	}

	var lenses []lensInfo
	if ascii {
		lenses = []lensInfo{
			{"1", "1 Conv"},
			{"2", "2 Sys"},
			{"3", "3 Tool"},
			{"4", "4 Meta"},
			{"5", "5 JSON"},
			{"6", "6 Raw"},
		}
	} else {
		lenses = []lensInfo{
			{"1", "❶ Conversation"},
			{"2", "❷ System"},
			{"3", "❸ Tool I/O"},
			{"4", "❹ Meta"},
			{"5", "❺ Raw JSON"},
			{"6", "❻ Raw I/O"},
		}
	}

	activeBold := lipgloss.NewStyle().Bold(true)
	dimStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(ui.ColorMuted))
	warn := lipgloss.NewStyle().Foreground(lipgloss.Color(ui.ColorWarning)).Bold(true)

	var b strings.Builder
	b.WriteString(" ")
	for i, l := range lenses {
		label := l.label
		var tab string
		if inspectorLens(i) == m.inspector.Lens {
			tab = activeBold.Render("[" + label + "]")
		} else {
			tab = dimStyle.Render(" " + label + " ")
		}
		b.WriteString(tab)
		// Story 38-3 AC#7 diff change marker
		if m.inspector.DiffMode && m.inspector.DiffLensMarks[i] {
			b.WriteString(warn.Render("*"))
		}
		// Story 38-3 AC#7 widened separator (2 spaces)
		if i < len(lenses)-1 {
			b.WriteString("  ")
		}
	}

	result := b.String()
	_ = w
	return result
}

// refreshInspectorDiffLensMarks recomputes the per-lens diff marker cache
// (Story 38-3 AC#7). Called by `switchInspectorLens`, `enterInspectorDiff`,
// `slideDiffBase`, and `handleDiffPickerKey` so renderLensTabs can read the
// pre-computed booleans rather than rebuilding lens content on every frame.
//
// Performance guard: when a lens content exceeds 100KB the diff is skipped
// (mark stays `false`) to keep the dashboard responsive on huge prompts.
func (m *dashboardModel) refreshInspectorDiffLensMarks() {
	for i := range inspectorLensCount {
		m.inspector.DiffLensMarks[i] = false
	}
	if !m.inspector.DiffMode || m.inspector.Detail == nil {
		return
	}
	baseDetail := m.lookupDiffBaseDetail()
	if baseDetail == nil {
		return
	}
	for i := range inspectorLensCount {
		// Story 38-3 review P2: build both sides with prevDetail=nil so neither
		// side renders a "⚠ changed from step N" header (which depends on the
		// prior step, not on the diff base). Without this, the System lens
		// would erroneously mark `*` whenever current ≠ prev *even when*
		// base.SystemPrompt == current.SystemPrompt — the header itself
		// differed between sides.
		baseContent := m.buildLensContent(inspectorLens(i), baseDetail, nil)
		curContent := m.buildLensContent(inspectorLens(i), m.inspector.Detail, nil)
		if len(baseContent) > 100*1024 || len(curContent) > 100*1024 {
			continue
		}
		m.inspector.DiffLensMarks[i] = baseContent != curContent
	}
}

// renderInspectorFooter renders the bottom shortcut hints.
func (m dashboardModel) renderInspectorFooter() string {
	dimStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#888888"))
	// Story 36-5: search overlay takes over the footer while active.
	if m.search.Mode {
		prefix := "/"
		if m.search.Reverse {
			prefix = "?"
		}
		return fmt.Sprintf(" Search: %s%s_", prefix, m.search.Query)
	}
	// Story 36-6: diff-mode status line
	if m.inspector.DiffMode {
		return dimStyle.Render(fmt.Sprintf(" Diff: step %d vs %d (dd to pick base, Esc/d to exit)", m.inspector.Step, m.inspector.DiffBase))
	}
	// Story 36-6: show Match X/Y counter when a search is active
	if m.search.Query != "" && len(m.search.Matches) > 0 {
		return dimStyle.Render(fmt.Sprintf(" /%s  Match %d/%d  n/N next/prev · Esc clear",
			m.search.Query, m.search.MatchIdx+1, len(m.search.Matches)))
	}
	// Story 36-6: show "No matches" TTL notice
	if !m.search.NoMatchExpireAt.IsZero() && time.Now().Before(m.search.NoMatchExpireAt) && m.search.Query != "" {
		return dimStyle.Render(fmt.Sprintf(" /%s  No matches · Esc clear", m.search.Query))
	}
	return dimStyle.Render(" h/l step · 1-6 lens · j/k scroll · / ? search · d diff · F follow · y copy · o open · Esc back")
}

// rebuildInspectorContents renders the current lens after the step, the diff or
// the search changed. The other lenses are rendered when they are opened: a step
// can hold megabytes, and most lenses are never looked at.
func (m *dashboardModel) rebuildInspectorContents() {
	for i := range m.inspector.Stale {
		m.inspector.Stale[i] = true
	}
	m.buildInspectorLens()
}

// buildInspectorLens renders the current lens and scrolls it to the top, or to
// the current match while a search is active.
func (m *dashboardModel) buildInspectorLens() {
	lens, detail := m.inspector.Lens, m.inspector.Detail

	// Spec step-inspector-data-fidelity 缺陷 4 修复：System lens 的 prev detail 应该是
	// "current step - 1"（时间上的前一步）,而不是 m.inspector.PrevDetail（用户上次浏览
	// 过的 step）。反向浏览 step 2 → 1 时,m.inspector.PrevDetail 指向 step 2,导致 step 1
	// 显示 "unchanged from step 2" 违和。改从 timeline.StepDetailCache 中查 step-1。
	var prevDetail *ipc.GetStepDetailResponse
	if detail != nil && detail.Step > 1 {
		prevDetail = m.timeline.StepDetailCache[detail.Step-1]
	}
	var baseDetail *ipc.GetStepDetailResponse
	if m.inspector.DiffMode {
		baseDetail = m.lookupDiffBaseDetail()
	}

	var content string
	switch {
	case baseDetail != nil:
		content = m.buildDiffLensContent(lens, baseDetail, detail)
	case detail != nil && m.inspectorSearchActive():
		content = m.buildFullLensContent(lens, detail, prevDetail)
	default:
		content = m.buildLensContent(lens, detail, prevDetail)
	}
	m.inspector.Contents[lens] = content
	m.inspector.Stale[lens] = false
	if m.inspectorSearchActive() {
		m.refreshInspectorSearchMatches()
	}
	m.showInspectorContent()
	m.inspector.Viewports[lens].GotoTop()
	if m.inspectorSearchActive() {
		m.scrollInspectorToCurrentMatch()
	}
}

// showInspectorContent puts the content of the current lens into its viewport.
//
// Story 38-3 AC#8: matches are highlighted word by word, the current one in
// ColorWarning and the others in ColorMuted, both in reverse video.
func (m *dashboardModel) showInspectorContent() {
	content := m.inspector.Contents[m.inspector.Lens]
	if m.inspectorSearchActive() {
		curStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(ui.ColorWarning)).Reverse(true)
		otherStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(ui.ColorMuted)).Reverse(true)
		content = applyWordLevelHighlight(content, m.inspector.SearchPos, m.search.Matches, m.search.MatchIdx, curStyle, otherStyle)
	}
	m.inspector.Viewports[m.inspector.Lens].SetContent(inspector.WrapContent(content, m.inspectorWrapWidth()))
}

// applyWordLevelHighlight — thin wrapper · 见 internal/dashboard/inspector.ApplyWordLevelHighlight
// Story 38-5 PR11 Step 4(a-2): 主体迁出至 inspector 包。Story 38-3 AC#8 词级高亮行为完整保留。
func applyWordLevelHighlight(content string, positions []searchMatchPos, searchMatches []int, matchIdx int, curStyle, otherStyle lipgloss.Style) string {
	return inspector.ApplyWordLevelHighlight(content, positions, searchMatches, matchIdx, curStyle, otherStyle)
}

// buildLensContent builds display content for a specific lens.
func (m dashboardModel) buildLensContent(lens inspectorLens, detail, prevDetail *ipc.GetStepDetailResponse) string {
	if detail == nil {
		return "  (loading...)"
	}
	switch lens {
	case lensConversation:
		return m.buildConversationLens(detail)
	case lensSystem:
		return m.buildSystemLens(detail, prevDetail)
	case lensToolIO:
		return m.buildToolIOLens(detail)
	case lensMeta:
		return m.buildMetaLens(detail)
	case lensRawJSON:
		return m.buildRawJSONLens(detail)
	case lensRaw:
		return m.buildRawLens(detail.Step)
	default:
		return ""
	}
}

// buildFullLensContent builds FULL (non-truncated) content for pager output.
func (m dashboardModel) buildFullLensContent(lens inspectorLens, detail, prevDetail *ipc.GetStepDetailResponse) string {
	if detail == nil {
		return ""
	}
	switch lens {
	case lensConversation:
		return m.buildConversationLensFull(detail)
	case lensSystem:
		return detail.SystemPrompt
	case lensToolIO:
		if full := m.buildToolIOLensFull(detail); full != "" {
			return full
		}
		return "No tool information for this step."
	case lensMeta:
		return m.buildMetaLens(detail)
	case lensRawJSON:
		return m.buildRawJSONLens(detail)
	case lensRaw:
		return m.buildRawLens(detail.Step)
	default:
		return ""
	}
}

// buildConversationLens builds Lens ❶: full message flow with explicit truncation.
func (m dashboardModel) buildConversationLens(detail *ipc.GetStepDetailResponse) string {
	if len(detail.Messages) == 0 {
		dimStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#888888"))
		return dimStyle.Render("No message history available.\n\n" +
			"CLI driver processes manage their conversation history internally.\n" +
			"For native-driver processes, this lens shows the complete message flow.")
	}

	var b strings.Builder
	toolCallNames := buildToolCallNameMap(detail.Messages)
	sepW := min(70, max(m.width-2, 10))
	separator := lipgloss.NewStyle().Foreground(lipgloss.Color("#888888")).Render(strings.Repeat("─", sepW))

	for i, msg := range detail.Messages {
		if i > 0 {
			b.WriteString(separator + "\n")
		}
		roleTag := formatRoleTag(msg, toolCallNames)
		b.WriteString(roleTag + "\n")

		content := msg.Content
		totalLen := utf8.RuneCountInString(content)
		if totalLen > inspectorTruncateThreshold {
			runes := []rune(content)
			content = string(runes[:inspectorTruncateThreshold])
			b.WriteString(content)
			b.WriteString(renderTruncationNotice(inspectorTruncateThreshold, totalLen))
		} else {
			b.WriteString(content)
		}
		b.WriteString("\n\n")
	}

	return b.String()
}

// buildConversationLensFull builds full (non-truncated) conversation for pager.
func (m dashboardModel) buildConversationLensFull(detail *ipc.GetStepDetailResponse) string {
	if len(detail.Messages) == 0 {
		return "No message history available."
	}
	var b strings.Builder
	for i, msg := range detail.Messages {
		if i > 0 {
			b.WriteString(strings.Repeat("─", min(70, max(m.width-2, 10))) + "\n")
		}
		b.WriteString("[" + msg.Role + "]\n")
		b.WriteString(msg.Content)
		b.WriteString("\n\n")
	}
	return b.String()
}

// buildSystemLens builds Lens ❷: system prompt with diff indication.
//
// Story 38-3 AC#3 adds a third visual state alongside the pre-existing
// unchanged-collapsed / unchanged-expanded states:
//
//   - **changed**: when prevDetail.SystemPrompt != detail.SystemPrompt the
//     lens prepends a yellow `⚠ changed from step N (+/-X chars)` header,
//     where X = utf8.RuneCountInString(current) - utf8.RuneCountInString(prev),
//     friendly-formatted via formatCharCount. The full prompt is shown
//     immediately (no expand action required).
//
// ASCII fallback: the `⚠` glyph degrades to `!` so the warning remains visible
// in `RNIX_ASCII=1` terminals. The unchanged paths preserve their pre-Story
// 38-3 wording verbatim so 27-4 regression assertions stay green.
func (m dashboardModel) buildSystemLens(detail, prevDetail *ipc.GetStepDetailResponse) string {
	var b strings.Builder

	// Spec step-inspector-data-fidelity 缺陷 4 修复：
	// "前一步"语义必须严格 = current step - 1（时间上的前一步）,而不是 m.inspector.PrevStep
	// （用户上次浏览过的 step,反向浏览时会指向"未来"的 step）。当 prevDetail nil(cache
	// 未命中或 step==1 首步)时退化为 first-step 模式。
	if prevDetail == nil || detail == nil || detail.Step <= 1 {
		if detail == nil {
			return ""
		}
		return renderSystemPromptBody(detail.SystemPrompt)
	}
	prevStepNum := detail.Step - 1

	isUnchanged := prevDetail.SystemPrompt == detail.SystemPrompt

	if isUnchanged && !m.inspector.SystemExpanded {
		dimStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#888888"))
		b.WriteString(dimStyle.Render(fmt.Sprintf("unchanged from step %d [press Enter to expand]", prevStepNum)))
		b.WriteString("\n")
		return b.String()
	}

	if isUnchanged {
		dimStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#888888"))
		b.WriteString(dimStyle.Render(fmt.Sprintf("(unchanged from step %d)", prevStepNum)))
		b.WriteString("\n\n")
		b.WriteString(renderSystemPromptBody(detail.SystemPrompt))
		return b.String()
	}

	// Story 38-3 AC#3: changed path with `⚠ changed from step N (+/-X chars)` header.
	delta := utf8.RuneCountInString(detail.SystemPrompt) - utf8.RuneCountInString(prevDetail.SystemPrompt)
	warnStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(ui.ColorWarning)).Bold(true)
	icon := "⚠"
	if ui.IsASCIIMode() {
		icon = "!"
	}
	b.WriteString(warnStyle.Render(fmt.Sprintf("%s changed from step %d (%s chars)", icon, prevStepNum, formatSignedCharCount(delta))))
	b.WriteString("\n\n")
	b.WriteString(renderSystemPromptBody(detail.SystemPrompt))
	return b.String()
}

// formatSignedCharCount — thin wrapper · 见 internal/dashboard/inspector.FormatSignedCharCount.
//
// Story 38-5 PR11 Step 4(c)：System lens 共享纯 helper 迁至 inspector 包
// （0 dashboardModel 依赖 · 与 box.go::formatCharCount/RenderTruncationNotice/
// TruncateThreshold 同位 · 续 PR11 Step 4(a-2) inspector 系列 helpers 节奏）·
// cmd/rnix wrapper 仅保留旧名让 1 处 callsite（buildSystemLens）零修改通过。
//
// Story 38-3 AC#3 sign 行为契约（非零 delta 显式 +/- · 0 → "+0"）保留。
func formatSignedCharCount(delta int) string {
	return inspector.FormatSignedCharCount(delta)
}

// renderSystemPromptBody — thin wrapper · 见 internal/dashboard/inspector.RenderSystemPromptBody.
//
// Story 38-5 PR11 Step 4(c)：与 formatSignedCharCount 同 commit 迁出（System
// lens 共享 truncation + "═══ System Prompt (X chars) ═══" header 格式 ·
// cohesion 一并迁入 inspector 包）· cmd/rnix wrapper 仅保留旧名让 3 处 callsite
// （buildSystemLens 内 first-step / unchanged / changed 三分支）零修改通过。
func renderSystemPromptBody(prompt string) string {
	return inspector.RenderSystemPromptBody(prompt)
}

// buildToolIOLens builds Lens ❸: tool call details.
//
// Story 38-3 AC#2: Input / Result / Error are framed by box-drawing borders
// (`┌─ Input ──┐ … └─┘`) using `renderBoxedSection`. The Error box uses
// ColorError red for both border and content. Box width auto-shrinks for
// narrow terminals via `min(70, m.width-4)`. ASCII mode degrades to
// `+`/`|`/`-`. The pre-Story-38-3 contract for the no-tool case is preserved:
// when `Action=="" && ToolPath==""`, the lens still shows
// `No tool information for this step.`
//
// Spec step-inspector-data-fidelity 修复缺陷 1：当 detail.ToolCalls 非空时,渲染
// 全部 N 个 parallel calls(每个一个标题 [i/N] <name> + 各自 box)；为空时退化到旧
// 单 call 渲染路径,确保旧 steps.jsonl 兼容显示。
func (m dashboardModel) buildToolIOLens(detail *ipc.GetStepDetailResponse) string {
	dimStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#888888"))
	nameStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(ui.ColorSuccess)).Bold(true)
	ascii := ui.IsASCIIMode()

	// Parallel tool calls 路径：渲染所有 N 个 calls。
	if len(detail.ToolCalls) > 0 {
		return m.buildToolIOLensMultiCall(detail, dimStyle, nameStyle, ascii)
	}

	if detail.Action == "" && detail.ToolPath == "" {
		return dimStyle.Render("No tool information for this step.")
	}

	boxWidth := inspectorBoxWidth(m.width)

	var b strings.Builder

	// Header: "<ToolName> — <summary>" + ⧖<duration>ms (separate line, AC#2).
	// Story 38-3 review D2=b: drop the previous "Duration:" label so the
	// header strictly matches spec L48 `<ToolName> — <summary> + ⧖<ms>ms`.
	if detail.Action != "" {
		b.WriteString(nameStyle.Render(detail.Action))
		if detail.Summary != "" {
			b.WriteString(" — " + dimStyle.Render(detail.Summary))
		}
		b.WriteString("\n")
	}
	if detail.ToolDurationMs > 0 {
		if ascii {
			fmt.Fprintf(&b, "%.0fms\n", detail.ToolDurationMs)
		} else {
			fmt.Fprintf(&b, "⧖%.0fms\n", detail.ToolDurationMs)
		}
	}
	if detail.ToolPath != "" {
		b.WriteString(dimStyle.Render("Path: ") + detail.ToolPath + "\n")
	}
	b.WriteString("\n")

	if detail.ToolInput != "" {
		b.WriteString(renderBoxedSection("Input", truncateBoxContent(detail.ToolInput), ui.ColorMuted, false, boxWidth))
		b.WriteString("\n")
	}

	if detail.ToolResult != "" {
		b.WriteString(renderBoxedSection("Result", truncateBoxContent(detail.ToolResult), ui.ColorMuted, false, boxWidth))
		b.WriteString("\n")
	}

	if detail.ToolError != "" {
		b.WriteString(renderBoxedSection("Error", truncateBoxContent(detail.ToolError), ui.ColorError, true, boxWidth))
		b.WriteString("\n")
	}

	// text/complete action: show LLM text response from RawResponse
	if detail.ToolInput == "" && detail.ToolResult == "" && detail.RawResponse != "" {
		text := extractRawResponseText(detail.RawResponse)
		if text != "" {
			b.WriteString(renderBoxedSection("Response", truncateBoxContent(text), ui.ColorMuted, false, boxWidth))
			b.WriteString("\n")
		}
	}

	return b.String()
}

// buildToolIOLensMultiCall 渲染一个 reasonStep 内 N 个 parallel tool calls。
//
// Spec step-inspector-data-fidelity 缺陷 1 修复：原来同 step 多 call 只显示末尾一条;
// 现在 IPC 返回完整 ToolCalls 数组,本函数遍历渲染每个 call 的独立 box。
//
// 渲染格式（boxWidth 自适应终端宽度）:
//
//	Step N — 15 tool calls in parallel:
//
//	[1/15] /dev/fs — 12ms
//	┌─ Input ──┐
//	│ ...      │
//	└──────────┘
//	┌─ Result ─┐
//	│ ...      │
//	└──────────┘
//
//	[2/15] ...
//
// ASCII 模式下 box 边框自动降级,与单 call 路径同模式。
func (m dashboardModel) buildToolIOLensMultiCall(detail *ipc.GetStepDetailResponse, dimStyle, nameStyle lipgloss.Style, ascii bool) string {
	boxWidth := inspectorBoxWidth(m.width)
	var b strings.Builder

	n := len(detail.ToolCalls)
	fmt.Fprintf(&b, "%s %d %s\n\n",
		dimStyle.Render("Step"),
		detail.Step,
		dimStyle.Render(fmt.Sprintf("— %d tool calls in parallel:", n)))

	for i, c := range detail.ToolCalls {
		// 标题: [i/N] <name>
		header := nameStyle.Render(fmt.Sprintf("[%d/%d] %s", i+1, n, c.Name))
		if c.Path != "" && c.Path != c.Name {
			header += " " + dimStyle.Render(c.Path)
		}
		b.WriteString(header)
		if c.DurationMs > 0 {
			durLabel := fmt.Sprintf("%.0fms", c.DurationMs)
			if ascii {
				fmt.Fprintf(&b, "  %s", durLabel)
			} else {
				fmt.Fprintf(&b, "  ⧖%s", durLabel)
			}
		}
		b.WriteString("\n")

		if c.Input != "" {
			b.WriteString(renderBoxedSection("Input", truncateBoxContent(c.Input), ui.ColorMuted, false, boxWidth))
			b.WriteString("\n")
		}
		if c.Result != "" {
			b.WriteString(renderBoxedSection("Result", truncateBoxContent(c.Result), ui.ColorMuted, false, boxWidth))
			b.WriteString("\n")
		}
		if c.Error != "" {
			b.WriteString(renderBoxedSection("Error", truncateBoxContent(c.Error), ui.ColorError, true, boxWidth))
			b.WriteString("\n")
		}
		if i < n-1 {
			b.WriteString("\n")
		}
	}

	// step-04 review patch：multicall 路径下若顶层 ToolError 非空（来自旧 reader 兼容
	// 字段或某些边缘 callsite),且 ToolCalls 数组内 entries 都没填 Error,补一段 box
	// 避免错误信息悄悄丢失。
	anyEntryHasError := false
	for _, c := range detail.ToolCalls {
		if c.Error != "" {
			anyEntryHasError = true
			break
		}
	}
	if !anyEntryHasError && detail.ToolError != "" {
		b.WriteString("\n")
		b.WriteString(renderBoxedSection("Step Error", truncateBoxContent(detail.ToolError), ui.ColorError, true, boxWidth))
		b.WriteString("\n")
	}

	return b.String()
}

// inspectorBoxWidth — thin wrapper · 见 internal/dashboard/inspector.BoxWidth
// Story 38-5 PR11 Step 4(a-2): 主体迁出至 inspector 包。
func inspectorBoxWidth(mWidth int) int {
	return inspector.BoxWidth(mWidth)
}

// truncateBoxContent — thin wrapper · 见 internal/dashboard/inspector.TruncateBoxContent
// Story 38-5 PR11 Step 4(a-2): 主体迁出至 inspector 包。
func truncateBoxContent(content string) string {
	return inspector.TruncateBoxContent(content)
}

// renderBoxedSection — thin wrapper · 见 internal/dashboard/inspector.RenderBoxedSection
// Story 38-5 PR11 Step 4(a-2): 主体迁出至 inspector 包（含 BoxChar / ChunkRunes / StripANSIApprox
// 内部使用）。boxChar 与 chunkRunes 在 cmd/rnix 端无外部 caller，已随主体迁移一并删除。
func renderBoxedSection(title, content, color string, colorBody bool, width int) string {
	return inspector.RenderBoxedSection(title, content, color, colorBody, width)
}

// buildToolIOLensFull builds full (non-truncated) tool I/O for pager.
func (m dashboardModel) buildToolIOLensFull(detail *ipc.GetStepDetailResponse) string {
	var b strings.Builder

	if detail.Action != "" {
		b.WriteString("Action: " + detail.Action + "\n")
	}
	if detail.Summary != "" {
		b.WriteString("Summary: " + detail.Summary + "\n")
	}
	if len(detail.ToolCalls) > 0 {
		stepErrorShown := false
		for i, c := range detail.ToolCalls {
			fmt.Fprintf(&b, "\n[%d/%d] %s\n", i+1, len(detail.ToolCalls), c.Name)
			if c.Path != "" && c.Path != c.Name {
				b.WriteString("Path: " + c.Path + "\n")
			}
			if c.DurationMs > 0 {
				fmt.Fprintf(&b, "Duration: %.0fms\n", c.DurationMs)
			}
			if c.Input != "" {
				b.WriteString("\nInput:\n" + c.Input + "\n")
			}
			if c.Result != "" {
				b.WriteString("\nResult:\n" + c.Result + "\n")
			}
			if c.Error != "" {
				stepErrorShown = true
				b.WriteString("\nError:\n" + c.Error + "\n")
			}
		}
		if !stepErrorShown && detail.ToolError != "" {
			b.WriteString("\nStep Error:\n" + detail.ToolError + "\n")
		}
		return b.String()
	}
	if detail.ToolPath != "" {
		b.WriteString("Path: " + detail.ToolPath + "\n")
	}
	if detail.ToolInput != "" {
		b.WriteString("\nInput:\n" + detail.ToolInput + "\n")
	}
	if detail.ToolResult != "" {
		b.WriteString("\nResult:\n" + detail.ToolResult + "\n")
	}
	if detail.ToolError != "" {
		b.WriteString("\nError:\n" + detail.ToolError + "\n")
	}
	if detail.ToolInput == "" && detail.ToolResult == "" && detail.RawResponse != "" {
		text := extractRawResponseText(detail.RawResponse)
		if text != "" {
			b.WriteString("\nResponse:\n" + text + "\n")
		}
	}
	if detail.ToolDurationMs > 0 {
		fmt.Fprintf(&b, "\nDuration: %.0fms\n", detail.ToolDurationMs)
	}

	return b.String()
}

// extractRawResponseText extracts the text content from a RawResponse string.
// RawResponse is typically JSON with a "content" field (e.g. {"content":"..."}).
// Falls back to the raw string if not valid JSON.
func extractRawResponseText(rawResp string) string {
	var parsed struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(rawResp), &parsed); err == nil && parsed.Content != "" {
		return parsed.Content
	}
	return rawResp
}

// buildMetaLens builds Lens ❹: metadata.
//
// Story 38-3 AC#4 reorganizes the metadata into three labeled sections:
//
//	── Tokens ──    Request / Response / Total + a 20-char █░ bar chart
//	── Action ──    Action / Summary / Tool Path / Duration (when populated)
//	── Counts ──    Messages / Step (now with `<step> / <max>` form)
//
// When all three token counts are zero, the Tokens section collapses to a
// single `Tokens: (no data)` line to avoid misleading 0-bars. ASCII mode
// degrades the bar runes `█` → `#`, `░` → `.` while preserving labels and
// numerics. Existing 27-4 assertions on token counts (e.g. `1500`, `800`)
// remain satisfied because the integer counts are still printed.
func (m dashboardModel) buildMetaLens(detail *ipc.GetStepDetailResponse) string {
	var b strings.Builder
	dimStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(ui.ColorMuted))

	// Resolve dynamic context window: IPC detail → prefix lookup → 200k fallback
	modelName := ""
	modelEffort := ""
	var modelProvider string
	var driverMeta map[string]string
	for _, p := range m.processes {
		// 与 dashboard_title / detail card 的选中进程查找保持一致：PID>0 用 PID
		// 匹配（并校验 UUID 防 PID 复用串号），否则按 UUID 回退。历史(已 reap)进程
		// 的 PID 被置 0（proc_query.go），单用 p.PID==selectedPID(0==0) 会误命中
		// 第一个历史进程，导致 Model 段错配到无关进程（review 发现）。
		match := false
		if m.selectedPID > 0 {
			match = p.PID == m.selectedPID && (m.selectedUUID == "" || p.UUID == m.selectedUUID)
		} else if m.selectedUUID != "" {
			match = p.UUID == m.selectedUUID
		}
		if match {
			modelName = p.Model
			modelProvider = p.Provider
			modelEffort = p.ReasoningEffort
			driverMeta = p.DriverMeta
			break
		}
	}
	ctxWindow := inspector.ResolveContextWindow(modelName, detail.ContextWindow)

	// ── Model ──（dashboard-model-info）：进程级 Provider/Model/Driver + 完整
	// DriverMeta 运行时诊断。放在 Tokens 段之前——先交代"这步用什么模型算的"。
	headerWidth := metaSectionHeaderWidth(m.width)
	b.WriteString(renderMetaSectionHeader("Model", headerWidth))
	b.WriteString("\n")
	for _, ln := range inspector.RenderModelSectionLines(modelProvider, modelName, modelEffort, detail.DriverType, driverMeta) {
		b.WriteString(ln)
		b.WriteString("\n")
	}
	b.WriteString("\n")

	// ── Tokens ──
	//
	// Spec step-inspector-data-fidelity 缺陷 3 修复:
	//   - 优先用真实 Input/Output/CachedInput 拆分（driver 已上报）。
	//   - 旧文件 / 未上报拆分时退化到 Request/Response/Total 旧字段(此时旧的
	//     "Request: 0 / Response: <total>" 误导问题仍存,但至少不再加重）。
	b.WriteString(renderMetaSectionHeader("Tokens", headerWidth))
	b.WriteString("\n")
	hasSplit := detail.InputTokens > 0 || detail.OutputTokens > 0 || detail.CachedInputTokens > 0 || detail.CacheCreationInputTokens > 0 || detail.ReasoningTokens > 0
	switch {
	case hasSplit:
		// A CLI driver reports the sum over all turns of its session, which says
		// nothing about how full the context window is.
		isCLI := inspector.IsCLIDriver(detail.DriverType)
		tokenLine := func(label string, count int) {
			if isCLI {
				b.WriteString(inspector.RenderTokenCount(label, count, ""))
			} else {
				b.WriteString(renderTokenLine(label, count, ctxWindow, false))
			}
			b.WriteString("\n")
		}
		rateOf := "of input"
		if inspector.InputExcludesCache(detail.DriverType) {
			rateOf = "of (input + cached)"
		}
		rate, prompt := inspector.ComputeCacheHitRate(detail.DriverType, detail.InputTokens, detail.CachedInputTokens)

		tokenLine("Input:", detail.InputTokens)
		if detail.CachedInputTokens > 0 {
			if prompt > 0 {
				suffix := rateOf
				if rateOf == "of input" && !isCLI {
					suffix += fmt.Sprintf("  (/ %s context)", inspector.FormatThousands(ctxWindow))
				}
				b.WriteString(inspector.RenderRateLine("Cached:", detail.CachedInputTokens, prompt, suffix))
				b.WriteString("\n")
			} else {
				tokenLine("Cached:", detail.CachedInputTokens)
			}
		}
		// Story 74.1 AC3: Cache Create 行（Cached 之后、Cache Hit 之前）。
		// 仅 >0 渲染（NFR5：旧数据 0 值不显示），复用 renderTokenLine 同形态。
		if detail.CacheCreationInputTokens > 0 {
			tokenLine("Cache Create:", detail.CacheCreationInputTokens)
		}
		// Story 41.2 AC#1 + #5: 注入 Cache Hit 行（位于 Cached 之后、Output 之前）。
		if prompt > 0 {
			hitLine := inspector.RenderRateLine("Cache Hit:", detail.CachedInputTokens, prompt, rateOf)
			if detail.Step <= 1 && !isCLI {
				label := "[first step · prefix shared]"
				if rate <= inspector.FirstStepWarmHitRateThreshold {
					label = "[first step · cold start]"
				}
				hitLine = dimStyle.Render(hitLine + "  " + label)
			}
			b.WriteString(hitLine + "\n")
		}
		tokenLine("Output:", detail.OutputTokens)
		// Story 79.6: provider-reported reasoning tokens, only when > 0 (old
		// rows and providers without a count show nothing). Informational:
		// not part of the total below.
		if detail.ReasoningTokens > 0 {
			tokenLine("Reasoning:", detail.ReasoningTokens)
		}
		total := detail.TokenCount
		if inspector.InputExcludesCache(detail.DriverType) {
			total = detail.InputTokens + detail.CachedInputTokens + detail.CacheCreationInputTokens + detail.OutputTokens
		}
		if total == 0 {
			total = detail.InputTokens + detail.OutputTokens
		}
		if total == 0 && detail.CachedInputTokens > 0 {
			total = detail.CachedInputTokens
		}
		if isCLI {
			b.WriteString(inspector.RenderTokenCount("Total:", total, "(all turns of the CLI session)"))
		} else {
			b.WriteString(renderTokenLine("Total:", total, ctxWindow, true))
		}
		b.WriteString("\n")
	case detail.RequestTokens == 0 && detail.ResponseTokens == 0 && detail.TokenCount == 0:
		b.WriteString("Tokens: (no data)\n")
	default:
		b.WriteString(renderTokenLine("Request:", detail.RequestTokens, ctxWindow, false))
		b.WriteString("\n")
		b.WriteString(renderTokenLine("Response:", detail.ResponseTokens, ctxWindow, false))
		b.WriteString("\n")
		b.WriteString(renderTokenLine("Total:", detail.TokenCount, ctxWindow, true))
		b.WriteString("\n")
	}
	b.WriteString("\n")

	// ── Action ──
	if detail.Action != "" || detail.Summary != "" || detail.ToolPath != "" || detail.ToolDurationMs > 0 {
		b.WriteString(renderMetaSectionHeader("Action", headerWidth))
		b.WriteString("\n")
		actionStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(ui.ColorSuccess))
		if detail.Action != "" {
			fmt.Fprintf(&b, "%s %s\n", dimStyle.Render("Action:"), actionStyle.Render(detail.Action))
		}
		if detail.Summary != "" {
			fmt.Fprintf(&b, "%s %s\n", dimStyle.Render("Summary:"), detail.Summary)
		}
		if detail.ToolPath != "" {
			fmt.Fprintf(&b, "%s %s\n", dimStyle.Render("Tool Path:"), detail.ToolPath)
		}
		if detail.ToolDurationMs > 0 {
			fmt.Fprintf(&b, "%s %.0fms\n", dimStyle.Render("Duration:"), detail.ToolDurationMs)
		}
		b.WriteString("\n")
	}

	// ── Counts ──
	b.WriteString(renderMetaSectionHeader("Counts", headerWidth))
	b.WriteString("\n")
	fmt.Fprintf(&b, "%s %d\n", dimStyle.Render("Messages:"), detail.MessageCount)
	if m.inspector.StepMax > 0 {
		fmt.Fprintf(&b, "%s %d / %d\n", dimStyle.Render("Step:"), detail.Step, m.inspector.StepMax)
	} else {
		fmt.Fprintf(&b, "%s %d\n", dimStyle.Render("Step:"), detail.Step)
	}
	// Story 27-4 regression: keep the legacy "Message Count: <n>" literal so the
	// existing assertion (TestInspector_MetaLensContainsMessageCount-like) sees
	// the same string as before. Same data, dual label, minor footprint.
	fmt.Fprintf(&b, "%s %d\n", dimStyle.Render("Message Count:"), detail.MessageCount)

	return b.String()
}

// renderMetaSectionHeader returns "── <title> ────...───" padded to width.
// Used by Meta lens to delimit the three sections.
//
// Story 38-5 PR11 Step 4(c)：thin wrapper 委托 internal/dashboard/inspector.RenderMetaSectionHeader
// （行为 1:1 等价 · 包内 4 项契约测试覆盖含 utf8 rune count + min fill 3 + CJK title）.
func renderMetaSectionHeader(title string, width int) string {
	return inspector.RenderMetaSectionHeader(title, width)
}

// metaSectionHeaderWidth returns the dynamic width for the Meta lens section
// dividers. Story 38-3 review P11: previously the three callsites passed a
// fixed `70` literal which overflowed sub-70-col terminals. Cap at 70 cols
// for readability and shrink to `m.width-2` (allowing for the inspector's
// 1-col left padding) on narrower terminals.
//
// Story 38-5 PR11 Step 4(c)：thin wrapper 委托 internal/dashboard/inspector.MetaSectionHeaderWidth
// （行为 1:1 等价 · 包内 4 项契约测试覆盖 zero/cap/shrink/floor）.
func metaSectionHeaderWidth(mWidth int) int {
	return inspector.MetaSectionHeaderWidth(mWidth)
}

// renderTokenLine emits a single Tokens-section row. See
// internal/dashboard/inspector.RenderTokenLine for the full behavior contract
// （Story 38-3 AC#4 + review fixes P7/P8/P13/P20 全部保留）.
//
// Story 38-5 PR11 Step 4(c)：thin wrapper 委托 · 包内 4 项契约测试覆盖
// Tokens / Total 双形态 + ZeroTotal + LabelRightAligned.
func renderTokenLine(label string, count, total int, totalLine bool) string {
	return inspector.RenderTokenLine(label, count, total, totalLine)
}

// formatThousands / renderTokenBar wrapper 已自然消解 — RenderTokenLine 内部
// 直接调用 inspector.FormatThousands / RenderTokenBar，不再需要 cmd/rnix 端
// thin wrapper（与 PR2 estimateExpandedLines / PR9 ComputeCtxPercent 把
// ClampPercent 自然消解同模式）.

// buildRawJSONLens builds Lens ❺: raw JSON with 2-space indent.
//
// Story 38-3 AC#5 adds 5-token syntax highlighting:
//
//	keys                ColorAgent  blue
//	string values       ColorSuccess green
//	numbers             ColorWarning yellow
//	booleans / null     ColorReplay  orange
//	punctuation { } [ ] , :  default ColorMuted via lipgloss reset
//
// Implementation uses 4 RE2-safe regexes applied in a fixed order to the
// json.MarshalIndent output. ANSI escape codes from earlier passes are skipped
// by later passes because the regex anchors (`"\w_-"`, `\b`) won't match
// across the inserted `\x1b[...m` sequences.
//
// Performance guard: when the marshaled JSON exceeds 100KB the highlighter is
// bypassed entirely and the raw indented JSON is returned (Story 38-3 AC#5).
// This keeps very large step details responsive at the cost of plain text.
// buildRawLens builds Lens ❻ (Story 56.4 · CAP-3 路②): the raw LLM request/
// response for a step. Data is lazily fetched into RawByStep via
// fetchInspectorRawCmd; this wrapper delegates rendering to the shared
// inspector.RenderRawLens pure helper (the same helper strace --raw uses,
// keeping the三路 render convergent · AC#4). A cache miss / negative hit renders
// the helper's nil placeholder.
//
// step selects which cached record to render: in diff mode the base/current
// sides pass their own detail.Step so the two sides differ (56.4 review
// decision 3→1); outside diff mode callers pass the focused step. A malformed-
// line count (>0) is appended as a hint line so the lens surfaces skipped lines
// like strace --raw (56.4 review decision 1→a).
func (m dashboardModel) buildRawLens(step int) string {
	var rc *vfs.RawCapture
	if m.inspector.RawByStep != nil {
		rc = m.inspector.RawByStep[step]
	}
	// CLI driver（claude/cursor/codex/qwen）整个会话只 exec 一次，原始请求记录仅
	// 落在 step 1。对非 step-1 的缓存缺失，泛化的 "(no raw capture for this step)"
	// 易被误读为功能损坏——改给 CLI 专属文案引导用户回看 step 1。
	if rc == nil && step > 1 && m.inspector.Detail != nil &&
		inspector.IsCLIDriver(m.inspector.Detail.DriverType) {
		return inspector.RenderRawCLIStepHint()
	}
	out := inspector.RenderRawLens(rc, m.width)
	if m.inspector.RawParseErrByStep != nil {
		if n := m.inspector.RawParseErrByStep[step]; n > 0 {
			glyph := "⚠"
			if ui.IsASCIIMode() {
				glyph = "!"
			}
			out += fmt.Sprintf("\n\n%s %d line(s) skipped (malformed)", glyph, n)
		}
	}
	return out
}

func (m dashboardModel) buildRawJSONLens(detail *ipc.GetStepDetailResponse) string {
	data, err := json.MarshalIndent(detail, "", "  ")
	if err != nil {
		return fmt.Sprintf("JSON marshal error: %v", err)
	}
	raw := string(data)
	if len(raw) > 100*1024 {
		return raw
	}
	return highlightJSON(raw)
}

// highlightJSON applies the single-pass JSON syntax highlighter. Story 38-3
// AC#5 covers all 5 token classes:
//
//	keys                ColorAgent   blue
//	string values       ColorSuccess green
//	numbers             ColorWarning yellow
//	booleans / null     ColorReplay  orange
//	punctuation { } [ ] , :  ColorMuted dim
//
// Implementation walks `raw` as a byte stream, classifying tokens by their
// leading character. This avoids the prior 4-regex pipeline's nested-coloring
// bug (Story 38-3 review P1): a `\b(true|false|null)\b` Pass 4 would match
// inside already-coloured string values like `"the truth is true"`, injecting
// a stray `\x1b[0m` that prematurely terminated the green span and
// miscoloured a substring. The forward scan keeps per-token colouring
// strictly local to each lexical token, so ANSI sequences from one token
// never affect classification of the next.
//
// Exported as a package-private helper so tests can exercise it directly
// without a full dashboardModel.
func highlightJSON(raw string) string {
	keyStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(ui.ColorAgent))
	stringStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(ui.ColorSuccess))
	numberStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(ui.ColorWarning))
	boolStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(ui.ColorReplay))
	punctStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(ui.ColorMuted))

	var b strings.Builder
	b.Grow(len(raw))

	i := 0
	for i < len(raw) {
		c := raw[i]
		switch {
		case c == '"':
			// String literal — find the unescaped closing quote.
			end := i + 1
			for end < len(raw) {
				if raw[end] == '\\' && end+1 < len(raw) {
					end += 2
					continue
				}
				if raw[end] == '"' {
					end++
					break
				}
				end++
			}
			// A string is treated as a key when followed (after optional
			// whitespace) by a colon — this is what JSON.MarshalIndent always
			// emits for object keys. Any other string is a value.
			j := end
			for j < len(raw) && (raw[j] == ' ' || raw[j] == '\t') {
				j++
			}
			text := raw[i:end]
			if j < len(raw) && raw[j] == ':' {
				b.WriteString(keyStyle.Render(text))
			} else {
				b.WriteString(stringStyle.Render(text))
			}
			i = end

		case c == '-' || (c >= '0' && c <= '9'):
			// Numeric literal: optional sign, integer, optional fractional /
			// exponent.
			end := i
			if c == '-' {
				end++
			}
			for end < len(raw) && raw[end] >= '0' && raw[end] <= '9' {
				end++
			}
			if end < len(raw) && raw[end] == '.' {
				end++
				for end < len(raw) && raw[end] >= '0' && raw[end] <= '9' {
					end++
				}
			}
			if end < len(raw) && (raw[end] == 'e' || raw[end] == 'E') {
				end++
				if end < len(raw) && (raw[end] == '+' || raw[end] == '-') {
					end++
				}
				for end < len(raw) && raw[end] >= '0' && raw[end] <= '9' {
					end++
				}
			}
			b.WriteString(numberStyle.Render(raw[i:end]))
			i = end

		case c == 't' || c == 'f' || c == 'n':
			// bool/null. Read a contiguous lowercase identifier and check for
			// the three reserved literals. Anything else is emitted verbatim.
			end := i
			for end < len(raw) && raw[end] >= 'a' && raw[end] <= 'z' {
				end++
			}
			word := raw[i:end]
			if word == "true" || word == "false" || word == "null" {
				b.WriteString(boolStyle.Render(word))
			} else {
				b.WriteString(word)
			}
			i = end

		case c == '{' || c == '}' || c == '[' || c == ']' || c == ',' || c == ':':
			b.WriteString(punctStyle.Render(string(c)))
			i++

		default:
			// Whitespace, newlines, or any other byte the JSON encoder might
			// emit — preserve verbatim.
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

// renderTruncationNotice — thin wrapper · 见 internal/dashboard/inspector.RenderTruncationNotice
//
// Story 38-5 PR11 Step 4(a-2): 主体迁出至 inspector 包。本端保留 wrapper 让
// cmd/rnix 内部 caller（System/Conv lens 截断 notice）调用契约不变。
func renderTruncationNotice(shown, total int) string {
	return inspector.RenderTruncationNotice(shown, total)
}

// findStepIndex finds the index of a step number in inspectorSteps, or -1 if not found.
func (m dashboardModel) findStepIndex(step int) int {
	for i, s := range m.inspector.Steps {
		if s.Step == step {
			return i
		}
	}
	return -1
}

// buildToolCallNameMap — thin wrapper · 见 internal/dashboard/inspector.BuildToolCallNameMap.
//
// Story 38-5 PR11 Step 4(c)：纯 ID→Name 收集主体迁出至 inspector 包
// （0 dashboardModel 依赖 · 仅 ipc.MessageWire 入参）· cmd/rnix wrapper 保留
// 旧名让 ATDD 27-4 / 36.1-AC9 测试 grep 字符串通过.
func buildToolCallNameMap(msgs []ipc.MessageWire) map[string]string {
	return inspector.BuildToolCallNameMap(msgs)
}
