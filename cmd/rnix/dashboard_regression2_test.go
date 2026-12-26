package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"

	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/internal/ui"
	"github.com/rnixai/rnix/ipc"
	"github.com/rnixai/rnix/vfs"
)

func reaped(p vfs.ProcInfo) vfs.ProcInfo {
	p.PID = 0 // how reaped processes are listed
	return p
}

func dashText(m dashboardModel) string { return strings.Join(dashLines(m), "\n") }

func dashExpand(m dashboardModel, pane paneType) dashboardModel {
	m.activePane, m.expandedPane, m.viewMode = pane, pane, viewExpanded
	return m
}

func dashSelect(m dashboardModel, uuid string) dashboardModel {
	for i, row := range m.tree.Rows {
		if row.Proc.UUID == uuid {
			m.tree.Cursor = i
			m = selectProcess(m, row)
		}
	}
	return dashTicks(m, 1)
}

func dashInspect(t *testing.T, detail func(step int) ipc.GetStepDetailResponse) (*dashDaemon, dashboardModel) {
	t.Helper()
	d := startDashDaemon(t, 3, dashProc(1, "x"))
	d.override = func(method string, payload json.RawMessage) any {
		if method != "get_step_detail" {
			return nil
		}
		var r ipc.GetStepDetailRequest
		_ = json.Unmarshal(payload, &r)
		resp := detail(r.Step)
		resp.Step = r.Step
		return resp
	}
	m := startDashboard(t)
	nm, cmd := m.enterStepInspector()
	return d, dashRun(nm.(dashboardModel), cmd)
}

func enter(m dashboardModel) dashboardModel { return dashSend(m, tea.KeyPressMsg{Code: tea.KeyEnter}) }

// With more than 100 steps the timeline groups them, so the position of the
// cursor in the step list is not the row it is drawn on.
func TestDashboard_LongTimelineFollowsTheCursor(t *testing.T) {
	d := startDashDaemon(t, 300, dashProc(1, "x"))
	d.override = func(method string, payload json.RawMessage) any {
		if method != "get_step_detail" {
			return nil
		}
		var r ipc.GetStepDetailRequest
		_ = json.Unmarshal(payload, &r)
		return ipc.GetStepDetailResponse{Step: r.Step, Action: "tool_call", ToolPath: "/dev/shell",
			ToolInput: fmt.Sprintf("INPUT-OF-%d", r.Step), ToolResult: "r"}
	}
	m := dashExpand(startDashboard(t), paneTimeline)
	m = dashTicks(m, 2)
	marked := func() string {
		var rows []string
		for _, l := range dashLines(m) {
			if strings.Contains(l, "▸") {
				rows = append(rows, l)
			}
		}
		return strings.Join(rows, "\n")
	}
	for i := range 240 {
		key := tea.KeyUp
		if i >= 120 {
			key = tea.KeyDown
		}
		m = dashSend(m, tea.KeyPressMsg{Code: key})
		if marked() == "" {
			t.Fatalf("cursor %d is not on the screen:\n%s", m.timeline.StepCursor, dashText(m))
		}
	}
	m = dashType(m, "v")
	if s := dashText(m); !strings.Contains(s, "INPUT-OF-") {
		t.Errorf("v does not show the detail of the selected step:\n%s", s)
	}
}

// list_all_procs is paged, oldest history included; a running process can be
// beyond the loaded pages.
func TestDashboard_ActiveProcessBeyondFirstPageIsShown(t *testing.T) {
	old, active := reaped(failed(dashProc(3, "old job"), "x")), dashProc(9, "ACTIVE-JOB")
	d := startDashDaemon(t, 1, old, active)
	d.override = func(method string, _ json.RawMessage) any {
		if method == "list_all_procs" {
			return ipc.ListProcsResponse{Processes: []ipc.ProcInfoWire{ipc.ProcInfoToWire(old)}, Total: 500, HasMore: true}
		}
		return nil
	}
	m := startDashboard(t)
	if s := dashText(m); !strings.Contains(s, "ACTIVE-JOB") {
		t.Errorf("running process missing from the tree:\n%s", s)
	}
}

func TestDashboard_FailedDetailIsNotRequestedInALoop(t *testing.T) {
	d := startDashDaemon(t, 3, dashProc(1, "x"))
	fail := true
	d.override = func(method string, _ json.RawMessage) any {
		if method == "get_step_detail" && fail {
			return errors.New("record is damaged")
		}
		return nil
	}
	m := startDashboard(t)
	m = dashExpand(m, paneTimeline)
	m = dashType(m, "E") // show every detail
	d.takeRequests()
	m = dashTicks(m, 20)
	if n := len(d.takeRequests()["get_step_detail"]); n == 0 || n > 20 {
		t.Errorf("%d detail requests in 20 ticks, want a few retries", n)
	}
	d.mu.Lock()
	fail = false
	d.mu.Unlock()
	m = dashTicks(m, 70)
	if len(m.timeline.StepDetailCache) != 3 {
		t.Errorf("%d of 3 details loaded after the daemon recovered", len(m.timeline.StepDetailCache))
	}
}

func TestDashboard_DebugViewFollowsHistoricalSelection(t *testing.T) {
	a, b := reaped(failed(dashProc(3, "FIRST-JOB"), "x")), reaped(failed(dashProc(4, "SECOND-JOB"), "x"))
	d := startDashDaemon(t, 1, a, b)
	d.override = func(method string, payload json.RawMessage) any {
		if method != "list_events" {
			return nil
		}
		var r ipc.ListEventsRequest
		_ = json.Unmarshal(payload, &r)
		return ipc.ListEventsResponse{Events: []ipc.SyscallEventWire{{TimestampMs: 1000, Syscall: "Sys" + r.UUID[len(r.UUID)-1:]}}}
	}
	m := dashSelect(startDashboard(t), a.UUID)
	m = dashType(m, "ds")
	if s := dashText(m); !strings.Contains(s, "Sys3") || !strings.Contains(s, "FIRST-JOB") {
		t.Fatalf("debug view of the first process:\n%s", s)
	}
	m = dashTicks(dashSelect(m, b.UUID), 2)
	s := dashText(m)
	if strings.Contains(s, "Sys3") || !strings.Contains(s, "Sys4") {
		t.Errorf("events of the previous process are still shown:\n%s", s)
	}
	if strings.Contains(s, "PID 0") {
		t.Errorf("title names PID 0:\n%s", s)
	}
}

func TestDashboard_MetaLensCacheRateOfClaudeCLI(t *testing.T) {
	_, m := dashInspect(t, func(int) ipc.GetStepDetailResponse {
		return ipc.GetStepDetailResponse{DriverType: "claude-cli", InputTokens: 100, CachedInputTokens: 899900,
			CacheCreationInputTokens: 1000, OutputTokens: 500, TokenCount: 600}
	})
	s := dashText(dashType(m, "4"))
	if strings.Contains(s, ">100%") || !strings.Contains(s, "100.0%  (899.9k / 900.0k of (input + cached))") {
		t.Errorf("cache rate:\n%s", s)
	}
	// The counts cover a whole session: they are no share of the context window.
	if strings.Contains(s, "context") || !strings.Contains(s, "Total: 901500") {
		t.Errorf("session totals are compared with the context window:\n%s", s)
	}
}

func TestDashboard_MetaLensCacheRateOfAnthropic(t *testing.T) {
	_, m := dashInspect(t, func(int) ipc.GetStepDetailResponse {
		return ipc.GetStepDetailResponse{DriverType: "anthropic", InputTokens: 1000, CachedInputTokens: 9000, OutputTokens: 500, TokenCount: 1500}
	})
	s := dashText(dashType(m, "4"))
	if strings.Count(s, "90.0%  (9.0k / 10.0k of (input + cached))") != 2 || !strings.Contains(s, "10500 of 200,000 context") {
		t.Errorf("Meta lens:\n%s", s)
	}
}

func TestDashboard_InspectorSearch(t *testing.T) {
	long := strings.Repeat("中文 and more words ", 40) // several screen rows
	body := long + "\n" + strings.Repeat("filler\n", 100) + strings.Repeat("y", 11000) + "\nNEEDLE one\n" +
		strings.Repeat("filler\n", 100) + long + "NEEDLE two"
	_, m := dashInspect(t, func(int) ipc.GetStepDetailResponse {
		return ipc.GetStepDetailResponse{Messages: []ipc.MessageWire{{Role: "user", Content: body}}}
	})
	if strings.Contains(m.inspector.Contents[lensConversation], "NEEDLE") {
		t.Fatal("the lens is not shortened, so this test proves nothing")
	}
	m = enter(dashType(m, "/needle"))
	s := dashText(m)
	if !strings.Contains(s, "Match 1/2") || !strings.Contains(s, "NEEDLE one") {
		t.Fatalf("first match is not on the screen:\n%s", s)
	}
	m = dashType(m, "n")
	if s := dashText(m); !strings.Contains(s, "Match 2/2") || !strings.Contains(s, "NEEDLE two") {
		t.Errorf("second match is not on the screen:\n%s", s)
	}
	// The other steps are searched as well.
	m = dashType(m, "l")
	if s := dashText(m); len(m.search.Matches) != 2 || !strings.Contains(s, "NEEDLE") {
		t.Errorf("after changing the step: %d matches\n%s", len(m.search.Matches), s)
	}
}

// With colors on, the text of the JSON lens is interrupted by color sequences.
func TestDashboard_InspectorSearchInColoredText(t *testing.T) {
	lipgloss.SetColorProfile(termenv.ANSI256)
	t.Cleanup(func() { lipgloss.SetColorProfile(termenv.Ascii) })
	_, m := dashInspect(t, func(int) ipc.GetStepDetailResponse {
		return ipc.GetStepDetailResponse{Action: "tool_call", Messages: []ipc.MessageWire{{Role: "user", Content: "38"}}}
	})
	m = enter(dashType(m, "5/\"content\": \"38"))
	if len(m.search.Matches) != 1 {
		t.Fatalf("%d matches, want 1", len(m.search.Matches))
	}
	content := m.View().Content
	if !strings.Contains(content, "\x1b[7;38;5;") && !strings.Contains(content, "\x1b[7m") {
		t.Errorf("no highlight on the screen: %q", content)
	}
	if s := dashText(m); !strings.Contains(s, "\"content\": \"38\"") {
		t.Errorf("highlighting damaged the text:\n%s", s)
	}
	// Digits inside color sequences are not text.
	m = enter(dashType(dashSend(m, tea.KeyPressMsg{Code: tea.KeyEsc}), "/38;5"))
	if len(m.search.Matches) != 0 {
		t.Errorf("matched %d color sequences", len(m.search.Matches))
	}
}

func TestDashboard_InspectorCopiesEverything(t *testing.T) {
	lipgloss.SetColorProfile(termenv.ANSI256)
	t.Cleanup(func() { lipgloss.SetColorProfile(termenv.Ascii) })
	long := strings.Repeat("字", 12000)
	_, m := dashInspect(t, func(int) ipc.GetStepDetailResponse {
		return ipc.GetStepDetailResponse{SystemPrompt: long + "END-OF-PROMPT", Action: "tool_call", ToolInput: "second",
			Messages: []ipc.MessageWire{{Role: "user", Content: long + "END-OF-MESSAGE"}},
			ToolCalls: []ipc.ToolCallDetailWire{
				{Name: "Read", Input: "first", Result: long + "END-OF-FIRST"},
				{Name: "Bash", Input: "second", Error: "END-OF-SECOND"},
			}}
	})
	for lens, want := range map[string][]string{
		"1": {"END-OF-MESSAGE"},
		"2": {"END-OF-PROMPT"},
		"3": {"Read", "END-OF-FIRST", "Bash", "END-OF-SECOND"},
		"4": {"tool_call"},
		"5": {"END-OF-MESSAGE", "END-OF-FIRST"},
	} {
		nm, cmd := dashType(m, lens).Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
		if cmd == nil {
			t.Fatalf("lens %s: nothing copied", lens)
		}
		copied := fmt.Sprint(cmd())
		for _, w := range want {
			if !strings.Contains(copied, w) {
				t.Errorf("lens %s: %q is missing from the copy", lens, w)
			}
		}
		if strings.Contains(copied, "\x1b[") {
			t.Errorf("lens %s: the copy contains color sequences", lens)
		}
		if plain, _ := nm.(dashboardModel).inspectorPlainContent(); plain != copied {
			t.Errorf("lens %s: the pager gets other text than the clipboard", lens)
		}
	}
}

func TestDashboard_EventLogIsReadOnce(t *testing.T) {
	p := dashProc(1, "x")
	d := startDashDaemon(t, 1, p)
	d.override = func(method string, payload json.RawMessage) any {
		if method != "list_events" {
			return nil
		}
		var r ipc.ListEventsRequest
		_ = json.Unmarshal(payload, &r)
		events := compactEvents(map[string]any{"post_tokens": 60000.0}, "")
		return ipc.ListEventsResponse{Events: events[min(r.SinceOffset/100, 2):], NextOffset: 200}
	}
	m := dashTicks(startDashboard(t), 9)
	reqs := d.takeRequests()["list_events"]
	if len(reqs) < 2 || strings.Contains(reqs[0], "since_offset") {
		t.Fatalf("requests = %v", reqs)
	}
	for _, r := range reqs[1:] {
		if !strings.Contains(r, `"since_offset":200`) {
			t.Errorf("the log was read from the start again: %s", r)
		}
	}
	compacts := func() (n int) {
		for _, ev := range m.unifiedEvents {
			if ev.Type == EventCompact {
				n++
			}
		}
		return n
	}
	if n := compacts(); n != 2 {
		t.Errorf("%d compact events, want 2", n)
	}
	d.setProcs(failed(p, "x"))
	m = dashTicks(m, 6)
	d.takeRequests()
	m = dashTicks(m, 12)
	if reqs := d.takeRequests()["list_events"]; len(reqs) != 0 {
		t.Errorf("the log of an exited process is still polled: %v", reqs)
	}
}

func TestDashboard_DetailPaneScrolls(t *testing.T) {
	p := dashProc(1, "x")
	d := startDashDaemon(t, 1, p)
	d.override = func(method string, _ json.RawMessage) any {
		if method != "get_proc_detail" {
			return nil
		}
		r := ipc.GetProcDetailResponse{PID: 1, UUID: p.UUID, State: "running", Intent: "x"}
		for i := range 40 {
			r.AllowedDevices = append(r.AllowedDevices, fmt.Sprintf("/dev/d%02d", i))
			r.FDTable = append(r.FDTable, ipc.FDEntryWire{FD: types.FD(i), DevicePath: fmt.Sprintf("/dev/fd%02d", i)})
		}
		return r
	}
	m := dashSend(startDashboard(t), tea.WindowSizeMsg{Width: 100, Height: 20})
	m = dashTicks(dashExpand(m, paneDetail), 6)
	seen := dashText(m)
	if strings.Contains(seen, "/dev/fd39") {
		t.Fatal("everything fits, so this test proves nothing")
	}
	m = dashType(m, "k") // up, not Kill
	if m.confirmKill {
		t.Fatal("k in the Detail pane asks to kill the process")
	}
	for range 60 {
		m = dashType(m, "j")
		seen += dashText(m)
	}
	if !strings.Contains(seen, "/dev/fd39") {
		t.Errorf("the last line cannot be reached:\n%s", dashText(m))
	}
	if n := len(dashLines(m)); n > 20 {
		t.Errorf("%d lines on a screen of 20", n)
	}
}

func TestDashboard_HelpFitsAndScrolls(t *testing.T) {
	startDashDaemon(t, 1, dashProc(1, "x"))
	base := startDashboard(t)
	for _, size := range [][2]int{{80, 24}, {120, 30}, {50, 18}} {
		m := dashType(dashSend(base, tea.WindowSizeMsg{Width: size[0], Height: size[1]}), "?")
		var seen strings.Builder
		for range 200 {
			if n := len(dashLines(m)); n > size[1] {
				t.Fatalf("%v: help has %d lines", size, n)
			}
			seen.WriteString(dashText(m))
			m = dashType(m, "j")
		}
		for _, l := range m.helpLines(size[0]) {
			if l = strings.TrimSpace(ui.StripAnsi(l)); !strings.Contains(seen.String(), l) {
				t.Errorf("%v: line %q is never shown", size, l)
			}
		}
		if m = dashType(m, "?"); m.helpOverlay {
			t.Error("? does not close the help")
		}
	}
}

func TestDashboard_ForkKeyInTreePane(t *testing.T) {
	d := startDashDaemon(t, 1, reaped(failed(dashProc(3, "old"), "x")))
	m := startDashboard(t)
	m.activePane = paneTree
	dashType(m, "f")
	if len(d.takeRequests()[string(ipc.MethodResume)]) == 0 {
		t.Error("f on an exited process in the Tree pane does not fork it")
	}
	m.activePane = paneTimeline
	if m = dashType(m, "f"); !m.timeline.StepFilterMode {
		t.Error("f in the Timeline pane does not open the filter")
	}
}

func TestDashboard_ASCIIMode(t *testing.T) {
	t.Setenv("RNIX_ASCII", "1")
	startDashDaemon(t, 5, dashProc(1, "x"), failed(dashProc(2, "y"), "boom"))
	base := startDashboard(t)
	nm, cmd := base.enterStepInspector()
	views := map[string]dashboardModel{"default": base, "inspector": dashRun(nm.(dashboardModel), cmd), "help": dashType(base, "?")}
	for _, pane := range []paneType{paneTree, paneTimeline, paneHeatmap, paneDetail, paneIntent, paneSecurity, paneTrace, paneEval} {
		views[fmt.Sprintf("pane %d", pane)] = dashTicks(dashExpand(base, pane), 3)
	}
	for name, m := range views {
		for _, l := range dashLines(m) {
			if i := strings.IndexFunc(l, func(r rune) bool { return r > 126 }); i >= 0 {
				t.Errorf("%s: %q", name, l)
				break
			}
		}
	}
}

func TestDashboard_SecurityCursorStaysVisible(t *testing.T) {
	d := startDashDaemon(t, 1, dashProc(1, "x"))
	d.override = func(method string, _ json.RawMessage) any {
		if method != "immune_status" {
			return nil
		}
		r := ipc.ImmuneStatusResponse{Running: true, SecurityStatus: "warning"}
		for i := range 30 {
			r.Alerts = append(r.Alerts, ipc.AlertWire{PID: uint64(100 + i), AgentTemplate: "模板", Type: "syscall_freq",
				Detail: "line one\nline two", Deviation: float64(100 - i), TimestampMs: time.Now().UnixMilli()})
		}
		return r
	}
	m := dashExpand(startDashboard(t), paneSecurity)
	m = dashSend(dashTicks(m, 6), tea.WindowSizeMsg{Width: 100, Height: 24})
	if len(m.security.Alerts) != 30 {
		t.Fatalf("%d alerts loaded", len(m.security.Alerts))
	}
	for i, key := range slices.Concat(slices.Repeat([]string{"j"}, 29), slices.Repeat([]string{"k"}, 29)) {
		m = dashType(m, key)
		s := dashText(m)
		pid := fmt.Sprintf("PID:%d", m.security.Alerts[m.security.Cursor].PID)
		if !strings.Contains(s, pid) {
			t.Fatalf("after %d keys the selected alert %s is not on the screen:\n%s", i+1, pid, s)
		}
	}
}

func TestDashboard_NarrowScreensDoNotPanic(t *testing.T) {
	d := startDashDaemon(t, 2, dashProc(1, "x"))
	d.override = func(method string, payload json.RawMessage) any {
		if method != "get_step_detail" {
			return nil
		}
		return ipc.GetStepDetailResponse{Step: 1, Action: "tool_call", ToolInput: "i", ToolResult: "r", SystemPrompt: "s",
			Messages: []ipc.MessageWire{{Role: "user", Content: "c"}}}
	}
	base := dashExpand(startDashboard(t), paneTimeline)
	base = dashTicks(dashType(base, "GV"), 2)
	if s := dashText(base); !strings.Contains(s, "Messages") {
		t.Fatalf("no step detail is open:\n%s", s)
	}
	for w := 1; w <= 40; w++ {
		m := dashSend(base, tea.WindowSizeMsg{Width: w, Height: 20})
		_ = dashText(m)
		m.viewMode, m.activePane = viewDefault, paneTimeline
		_ = dashText(m)
		_ = dashText(dashType(m, "?"))
		nm, cmd := m.enterStepInspector()
		_ = dashText(dashType(dashRun(nm.(dashboardModel), cmd), "123456"))
	}
}

func TestDashboard_BlankPagerVariable(t *testing.T) {
	t.Setenv("PAGER", "  ")
	_, m := dashInspect(t, func(int) ipc.GetStepDetailResponse {
		return ipc.GetStepDetailResponse{SystemPrompt: "x"}
	})
	if _, cmd := m.Update(tea.KeyPressMsg{Code: 'o', Text: "o"}); cmd == nil {
		t.Error("o does not open a pager")
	}
	os.Remove(fmt.Sprintf("/tmp/rnix-step-%s-1-conversation.txt", m.inspector.UUID))
}

func TestDashboard_InspectorDiffOfHugeStep(t *testing.T) {
	_, m := dashInspect(t, func(step int) ipc.GetStepDetailResponse {
		return ipc.GetStepDetailResponse{Messages: []ipc.MessageWire{{Role: "user", Content: strings.Repeat(fmt.Sprintf("line of %d\n", step), 60000)}}}
	})
	m = dashType(m, "ld")
	if !m.inspector.DiffMode || !strings.Contains(dashText(m), "too large to diff") {
		t.Fatalf("diff view:\n%s", dashText(m))
	}
	enter(m) // compared 60000 x 60000 lines before the limit applied here
}

func TestDashboard_InspectorRendersOnlyTheOpenLens(t *testing.T) {
	_, m := dashInspect(t, func(step int) ipc.GetStepDetailResponse {
		return ipc.GetStepDetailResponse{SystemPrompt: fmt.Sprintf("PROMPT-%d", step),
			Messages: []ipc.MessageWire{{Role: "user", Content: fmt.Sprintf("MESSAGE-%d\n", step) + strings.Repeat("x\n", 200)}}}
	})
	for i, c := range m.inspector.Contents {
		if (c != "") != (inspectorLens(i) == lensConversation) {
			t.Errorf("lens %d rendered = %v", i, c != "")
		}
	}
	m = dashType(m, "jjj")
	m = dashType(m, "2")
	if !strings.Contains(dashText(m), "PROMPT-1") {
		t.Errorf("system lens:\n%s", dashText(m))
	}
	m = dashType(m, "1")
	if got := m.inspector.Viewports[lensConversation].YOffset(); got != 3 {
		t.Errorf("scroll position of the first lens = %d, want 3", got)
	}
	m = dashType(m, "2l1")
	if s := m.inspector.Contents[lensConversation]; !strings.Contains(s, "MESSAGE-2") {
		t.Errorf("the lens still shows the previous step: %.80q", s)
	}
}

func TestDashboard_CardShowsRealExitCode(t *testing.T) {
	p := failed(dashProc(1, "x"), "boom")
	p.ExitCode = 137
	startDashDaemon(t, 1, p)
	if s := dashText(startDashboard(t)); !strings.Contains(s, "Failed (exit 137)") {
		t.Errorf("exit code:\n%s", s)
	}
}

func TestDashboard_FirstProcessIsReportedAsSpawned(t *testing.T) {
	old := reaped(failed(dashProc(9, "old job"), "x"))
	d := startDashDaemon(t, 1, old)
	m := startDashboard(t) // nothing is running
	d.setProcs(old, dashProc(1, "first job"))
	m = dashTicks(m, 2)
	spawned := func(events []UnifiedEvent) (n int) {
		for _, ev := range events {
			if ev.Type == EventSpawn && ev.PID == 1 {
				n++
			}
		}
		return n
	}
	if n := spawned(m.sysEvents); n != 1 {
		t.Errorf("%d SPAWN events recorded, want 1", n)
	}
	m = dashTicks(dashType(m, "g"), 2) // the running process is listed first
	if n := spawned(m.unifiedEvents); m.selectedPID != 1 || n != 1 {
		t.Errorf("%d SPAWN rows in the timeline, want 1", n)
	}
}

func TestDashboard_CtrlCQuitsEverywhere(t *testing.T) {
	startDashDaemon(t, 3, dashProc(1, "x"))
	base := startDashboard(t)
	nm, cmd := base.enterStepInspector()
	inspect := dashRun(nm.(dashboardModel), cmd)
	for name, m := range map[string]dashboardModel{
		"default": base, "help": dashType(base, "?"), "timeline search": dashType(base, "/a"),
		"inspector": inspect, "inspector search": dashType(inspect, "/a"), "diff picker": dashType(inspect, "dd"),
	} {
		_, cmd := m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
		if cmd == nil {
			t.Errorf("%s: ctrl+c does nothing", name)
		} else if _, ok := cmd().(tea.QuitMsg); !ok {
			t.Errorf("%s: ctrl+c does not quit", name)
		}
	}
}

func TestDashboard_ReapedProcessIsNamedByUUID(t *testing.T) {
	p := reaped(failed(dashProc(3, "old"), "x"))
	startDashDaemon(t, 1, p)
	m := startDashboard(t)
	nm, cmd := m.enterStepInspector()
	for name, m := range map[string]dashboardModel{"default": m, "inspector": dashRun(nm.(dashboardModel), cmd)} {
		if s := dashText(m); strings.Contains(s, "PID 0") {
			t.Errorf("%s names PID 0:\n%s", name, s)
		}
	}
}

func TestDashboard_ElapsedStopsWhilePaused(t *testing.T) {
	p := dashProc(1, "x")
	p.CreatedAt = time.Now().Add(-time.Hour)
	p.IsPaused, p.PausedAt, p.State = true, p.CreatedAt.Add(5*time.Minute), types.StateSuspended
	startDashDaemon(t, 1, p)
	if s := dashText(startDashboard(t)); strings.Contains(s, "01:00:00") || !strings.Contains(s, "00:05:00") || !strings.Contains(s, "5.0m") {
		t.Errorf("time of a process paused after 5 minutes:\n%s", s)
	}
}
