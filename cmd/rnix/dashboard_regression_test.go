package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/rnixai/rnix/debug"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/internal/ui"
	"github.com/rnixai/rnix/ipc"
	"github.com/rnixai/rnix/vfs"
)

// dashDaemon answers the dashboard's requests from fixed data and records them.
type dashDaemon struct {
	mu       sync.Mutex
	procs    []vfs.ProcInfo
	steps    int
	events   []ipc.SyscallEventWire
	requests map[string][]string

	// override answers a request instead of answer when it returns non-nil. An
	// error value is sent as a failed response.
	override func(method string, payload json.RawMessage) any
}

func (d *dashDaemon) setProcs(p ...vfs.ProcInfo) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.procs = p
}

func (d *dashDaemon) takeRequests() map[string][]string {
	d.mu.Lock()
	defer d.mu.Unlock()
	r := d.requests
	d.requests = map[string][]string{}
	return r
}

func (d *dashDaemon) answer(method string, payload json.RawMessage) any {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.requests[method] = append(d.requests[method], string(payload))
	if d.override != nil {
		if r := d.override(method, payload); r != nil {
			return r
		}
	}
	switch method {
	case "list_all_procs", "list_procs":
		var w []ipc.ProcInfoWire
		for _, p := range d.procs {
			if method == "list_all_procs" || p.State != types.StateDead {
				w = append(w, ipc.ProcInfoToWire(p))
			}
		}
		return ipc.ListProcsResponse{Processes: w, Total: len(w)}
	case "list_steps":
		var r ipc.ListStepsRequest
		_ = json.Unmarshal(payload, &r)
		var out []ipc.StepSummaryWire
		for i := r.AfterStep + 1; i <= d.steps; i++ {
			out = append(out, ipc.StepSummaryWire{Step: i, Action: "tool_call", Summary: "s", ToolPath: "/dev/shell"})
		}
		return ipc.ListStepsResponse{Steps: out, Total: d.steps}
	case "get_step_detail":
		var r struct {
			Step int `json:"step"`
		}
		_ = json.Unmarshal(payload, &r)
		var msgs []ipc.MessageWire
		for i := 1; i <= 50; i++ {
			msgs = append(msgs, ipc.MessageWire{Role: "user", Content: fmt.Sprintf("LINE-%03d", i)})
		}
		return ipc.GetStepDetailResponse{Step: r.Step, Messages: msgs}
	case "list_events":
		return ipc.ListEventsResponse{Events: d.events}
	case "ctx_profile":
		return debug.CtxProfileResult{TotalTokens: 100}
	case "get_proc_detail":
		// Like the real server, report the original PID of a reaped process.
		var r struct {
			UUID string `json:"uuid"`
		}
		_ = json.Unmarshal(payload, &r)
		for _, p := range d.procs {
			if p.UUID == r.UUID {
				return ipc.GetProcDetailResponse{PID: 37, UUID: p.UUID, State: p.State.String(), Intent: p.Intent, Provider: "prov-x"}
			}
		}
		return ipc.GetProcDetailResponse{}
	case "topology_query":
		return json.RawMessage(`{"nodes":[],"edges":[]}`)
	default:
		return map[string]any{}
	}
}

func isError(v any) bool { _, ok := v.(error); return ok }

func startDashDaemon(t *testing.T, steps int, procs ...vfs.ProcInfo) *dashDaemon {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir, err := os.MkdirTemp("", "dash")
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", filepath.Join(dir, "s.sock"))
	if err != nil {
		t.Fatal(err)
	}
	d := &dashDaemon{procs: procs, steps: steps, requests: map[string][]string{}}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				sc := bufio.NewScanner(c)
				sc.Buffer(nil, 1<<24)
				for sc.Scan() {
					var req ipc.Request
					if json.Unmarshal(sc.Bytes(), &req) != nil {
						return
					}
					var resp ipc.Response
					if answer := d.answer(string(req.Method), req.Payload); isError(answer) {
						resp.Error = &ipc.ErrorPayload{Code: "ERROR", Message: answer.(error).Error()}
					} else {
						resp.OK = true
						resp.Payload, _ = json.Marshal(answer)
					}
					line, _ := json.Marshal(resp)
					if _, err := c.Write(append(line, '\n')); err != nil {
						return
					}
				}
			}()
		}
	}()
	saved := ipc.SocketPathOverride
	ipc.SocketPathOverride = ln.Addr().String()
	t.Cleanup(func() {
		ln.Close()
		ipc.SocketPathOverride = saved
		os.RemoveAll(dir)
	})
	return d
}

// dashRun feeds the messages produced by cmd back into the model. The tick timer
// is dropped, so the test decides when a tick happens.
func dashRun(m dashboardModel, cmd tea.Cmd) dashboardModel {
	if cmd == nil {
		return m
	}
	switch msg := cmd().(type) {
	case nil, tickMsg:
		return m
	case tea.BatchMsg:
		for _, c := range msg {
			m = dashRun(m, c)
		}
		return m
	default:
		nm, next := m.Update(msg)
		return dashRun(nm.(dashboardModel), next)
	}
}

func dashSend(m dashboardModel, msg tea.Msg) dashboardModel {
	nm, cmd := m.Update(msg)
	if _, ok := msg.(tickMsg); ok {
		// The first command of a tick is the timer of the next one.
		batch, ok := cmd().(tea.BatchMsg)
		if !ok {
			return nm.(dashboardModel)
		}
		m = nm.(dashboardModel)
		for _, c := range batch[1:] {
			m = dashRun(m, c)
		}
		return m
	}
	return dashRun(nm.(dashboardModel), cmd)
}

func dashTicks(m dashboardModel, n int) dashboardModel {
	for range n {
		m = dashSend(m, tickMsg(time.Now()))
	}
	return m
}

func dashType(m dashboardModel, keys string) dashboardModel {
	for _, r := range keys {
		m = dashSend(m, tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	return m
}

func startDashboard(t *testing.T) dashboardModel {
	t.Helper()
	c, err := ipc.Dial(ipc.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	m := newDashboardModel(c)
	m.width, m.height = 160, 50
	return dashTicks(m, 2)
}

func dashLines(m dashboardModel) []string {
	return strings.Split(ui.StripAnsi(m.View().Content), "\n")
}

func dashProc(pid types.PID, intent string) vfs.ProcInfo {
	return vfs.ProcInfo{
		PID: pid, UUID: fmt.Sprintf("019f0001-0000-7000-8000-%012d", pid), State: types.StateRunning, Intent: intent,
		CreatedAt: time.Now().Add(-time.Minute), ContextWindow: 200000, ContextBudget: 180000, LastInputTokens: 1000,
	}
}

func failed(p vfs.ProcInfo, result string) vfs.ProcInfo {
	p.State, p.ExitCode, p.ExitCodeSet, p.Result, p.DeadAt = types.StateDead, 1, true, result, time.Now()
	return p
}

func TestDashboard_StatusBarStaysOnScreen(t *testing.T) {
	long := strings.Repeat("a line of the task\n", 15)
	for name, p := range map[string]vfs.ProcInfo{
		"short intent":      dashProc(1, "review the code"),
		"multi-line intent": dashProc(1, long),
		"multi-line result": failed(dashProc(1, long), "error: one\ntwo\n\tthree\nfour"),
	} {
		t.Run(name, func(t *testing.T) {
			startDashDaemon(t, 20, p)
			base := startDashboard(t)
			inspect := func(m dashboardModel) dashboardModel {
				nm, cmd := m.enterStepInspector()
				return dashRun(nm.(dashboardModel), cmd)
			}
			// Do not run the command: it follows the live event stream.
			debugView, _ := base.Update(tea.KeyPressMsg{Code: 'd', Text: "d"})
			views := map[string]dashboardModel{
				"default":   base,
				"inspector": inspect(base),
				"debug":     debugView.(dashboardModel),
			}
			for _, pane := range []paneType{paneTree, paneTimeline, paneHeatmap, paneDetail, paneIntent, paneSecurity, paneTrace, paneEval} {
				m := base
				m.activePane, m.expandedPane, m.viewMode = pane, pane, viewExpanded
				views[fmt.Sprintf("expanded pane %d", pane)] = m
			}
			for view, m := range views {
				for _, size := range [][2]int{{80, 24}, {100, 18}, {120, 40}, {200, 60}} {
					m := dashSend(m, tea.WindowSizeMsg{Width: size[0], Height: size[1]})
					if got := len(dashLines(m)); got > size[1] {
						t.Errorf("%s at %dx%d renders %d lines", view, size[0], size[1], got)
					}
					m.confirmKill, m.confirmPID = true, 1
					lines := dashLines(m)
					if last := lines[len(lines)-1]; !strings.Contains(last, "Kill PID 1?") {
						t.Errorf("%s at %dx%d: last line is %q, want the kill prompt", view, size[0], size[1], last)
					}
				}
			}
		})
	}
}

func TestDashboard_InspectorFooterAndLastLineVisible(t *testing.T) {
	for _, height := range []int{18, 24, 40} {
		t.Run(fmt.Sprint(height), func(t *testing.T) {
			startDashDaemon(t, 3, dashProc(1, "x"))
			m := dashSend(startDashboard(t), tea.WindowSizeMsg{Width: 120, Height: height})
			nm, cmd := m.enterStepInspector()
			m = dashRun(nm.(dashboardModel), cmd)
			screen := func() string {
				lines := dashLines(m)
				return strings.Join(lines[:min(len(lines), height)], "\n")
			}
			if s := screen(); !strings.Contains(s, "h/l step") || !strings.Contains(s, "LINE-001") {
				t.Fatalf("footer or content missing:\n%s", s)
			}
			for range 300 {
				m = dashType(m, "j")
			}
			if s := screen(); !strings.Contains(s, "LINE-050") {
				t.Errorf("last content line cannot be scrolled into view:\n%s", s)
			}
			m = dashType(m, "/LINE")
			if s := screen(); !strings.Contains(s, "Search: /LINE_") {
				t.Errorf("search input not visible:\n%s", s)
			}
		})
	}
}

func TestDashboard_AlertStripCoversAllProcesses(t *testing.T) {
	p1, p2 := dashProc(1, "selected"), dashProc(2, "other")
	p2.CreatedAt = p1.CreatedAt // the newer process would be selected first
	d := startDashDaemon(t, 3, p1, p2)
	m := startDashboard(t)
	if m.selectedPID != 1 || len(m.alertStrip.Events) != 0 {
		t.Fatalf("selected PID %d with %d alerts, want PID 1 without alerts", m.selectedPID, len(m.alertStrip.Events))
	}
	p2.LastInputTokens = 175000
	d.setProcs(p1, p2)
	m = dashTicks(m, 1)
	d.setProcs(p1, failed(p2, "boom: provider 500"))
	m = dashTicks(m, 1)
	var kinds []string
	for _, ev := range m.alertStrip.Events {
		if ev.PID == 2 {
			kinds = append(kinds, ev.Type)
		}
	}
	if !slices.Contains(kinds, EventBudget) || !slices.Contains(kinds, EventExit) {
		t.Errorf("alerts for the other process = %v, want budget and exit", kinds)
	}
	if m.selectedPID != 1 {
		t.Errorf("selection moved to PID %d", m.selectedPID)
	}
	for _, ev := range m.unifiedEvents {
		if ev.PID == 2 {
			t.Errorf("timeline of PID 1 shows an event of PID 2: %s", ev.Summary)
		}
	}
}

func TestDashboard_HistoricalProcessDetailLoads(t *testing.T) {
	p := failed(dashProc(37, "old job"), "x")
	p.PID = 0 // how reaped processes are listed
	startDashDaemon(t, 1, p)
	m := startDashboard(t)
	if out := m.renderDetailPane(110, 30); strings.Contains(out, "Loading") || !strings.Contains(out, "prov-x") {
		t.Errorf("detail not shown:\n%s", out)
	}
	m.selectedUUID = "another-process"
	if out := m.renderDetailPane(110, 30); !strings.Contains(out, "Loading") {
		t.Errorf("detail of another process shown:\n%s", out)
	}
}

func compactEvents(outcome map[string]any, errText string) []ipc.SyscallEventWire {
	outcome["step"], outcome["pre_tokens"] = 2.0, 160000.0
	return []ipc.SyscallEventWire{
		{TimestampMs: 5000, PID: 1, Syscall: "Compact", Args: map[string]any{"step": 2.0, "phase": "started", "pre_tokens": 160000.0}},
		// Same millisecond as the started event: a compaction can fail at once.
		{TimestampMs: 5000, PID: 1, Syscall: "Compact", Error: errText, Args: outcome},
	}
}

func TestDashboard_CompactEvents(t *testing.T) {
	for _, c := range []struct {
		name, errText string
		args          map[string]any
		row, card     string
	}{
		{"completed", "", map[string]any{"post_tokens": 60000.0}, "COMPACT 160K→60K", "Compact: 1× (avg 62%)"},
		{"failed", "timed out", map[string]any{"post_tokens": 159000.0, "failure_kind": "timeout"}, "COMPACT failed (timeout) 160K→159K", "Compact: 0×, 1 failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p1, p2 := dashProc(1, "a very long intent "+strings.Repeat("word ", 60)), dashProc(2, "other")
			d := startDashDaemon(t, 3, p1, p2)
			d.events = compactEvents(c.args, c.errText)
			m := dashTicks(startDashboard(t), 4)
			check := func(when string) {
				t.Helper()
				var rows []string
				for _, ev := range m.unifiedEvents {
					if ev.Type == EventCompact {
						rows = append(rows, ev.Summary)
					}
				}
				if len(rows) != 2 || !strings.Contains(strings.Join(rows, "|"), c.row) || !strings.Contains(strings.Join(rows, "|"), "COMPACT started 160K") {
					t.Errorf("%s: timeline rows = %q", when, rows)
				}
				if out := ui.StripAnsi(m.View().Content); !strings.Contains(out, c.card) {
					t.Errorf("%s: card does not show %q:\n%s", when, c.card, out)
				}
			}
			check("first view")
			selectPID := func(pid types.PID) {
				for i, row := range m.tree.Rows {
					if row.Proc.PID == pid {
						m.tree.Cursor = i
						m = selectProcess(m, row)
					}
				}
				m = dashTicks(m, 6)
			}
			d.mu.Lock()
			saved := d.events
			d.events = nil
			d.mu.Unlock()
			selectPID(2)
			d.mu.Lock()
			d.events = saved
			d.mu.Unlock()
			selectPID(1)
			check("after switching away and back")
		})
	}
}

func TestDashboard_TicksFetchIncrementally(t *testing.T) {
	const ticks = 10
	t.Run("running", func(t *testing.T) {
		d := startDashDaemon(t, 300, dashProc(1, "x"))
		m := startDashboard(t)
		d.takeRequests()
		d.mu.Lock()
		d.steps = 301
		d.mu.Unlock()
		m = dashTicks(m, ticks)
		reqs := d.takeRequests()
		for i, r := range reqs["list_steps"] {
			if want := fmt.Sprintf(`"after_step":%d`, min(300+i, 301)); !strings.Contains(r, want) {
				t.Errorf("list_steps request %d = %s, want %s", i, r, want)
			}
		}
		if len(m.timeline.StepEntries) != 301 {
			t.Errorf("timeline has %d steps, want 301", len(m.timeline.StepEntries))
		}
		// Empty results count as loaded and are refreshed every 5 ticks.
		for _, method := range []string{"trace_list", "immune_status", "ctx_profile"} {
			if n := len(reqs[method]); n != ticks/5 {
				t.Errorf("%s requested %d times in %d ticks, want %d", method, n, ticks, ticks/5)
			}
		}
	})
	t.Run("exited", func(t *testing.T) {
		p := dashProc(1, "x")
		d := startDashDaemon(t, 5, p)
		m := dashTicks(startDashboard(t), 5)
		d.setProcs(failed(p, "x"))
		d.takeRequests()
		m = dashTicks(m, ticks)
		if n := len(d.takeRequests()["ctx_profile"]); n != 1 {
			t.Errorf("ctx_profile requested %d times after exit, want 1", n)
		}
		if m.heatmap.Profile == nil {
			t.Error("no profile loaded")
		}
	})
	t.Run("eval subviews refresh", func(t *testing.T) {
		d := startDashDaemon(t, 1, dashProc(1, "x"))
		m := startDashboard(t)
		m.activePane, m.rightPane = paneEval, paneEval
		for key, method := range map[string]string{"@": "topology_query", "#": "synergy_list"} {
			m = dashType(m, key)
			d.takeRequests()
			m = dashTicks(m, ticks)
			if n := len(d.takeRequests()[method]); n != ticks/5 {
				t.Errorf("%s requested %d times in %d ticks, want %d", method, n, ticks, ticks/5)
			}
		}
	})
}

func TestDashboard_ResultsOfPreviousProcessAreDropped(t *testing.T) {
	// Both are historical: PID 0, told apart by UUID only.
	a, b := failed(dashProc(1, "a"), "x"), failed(dashProc(2, "b"), "x")
	a.PID, b.PID = 0, 0
	d := startDashDaemon(t, 3, a, b)
	m := startDashboard(t)
	old := b.UUID
	if m.selectedUUID == old {
		old = a.UUID
	}
	m.timeline.StepDetailCache = map[int]*ipc.GetStepDetailResponse{}

	fetch := func(uuid string) dashboardModel { return dashRun(m, fetchStepDetailCmd(0, uuid, 1)) }
	if got := fetch(old).timeline.StepDetailCache; len(got) != 0 {
		t.Errorf("detail of the previous process cached: %v", got)
	}
	if got := fetch(m.selectedUUID).timeline.StepDetailCache[1]; got == nil {
		t.Error("detail of the selected process not cached")
	}

	m.heatmap.Profile = nil
	if dashRun(m, fetchHeatmapCmd(0, old)).heatmap.Profile != nil {
		t.Error("profile of the previous process accepted")
	}
	if dashRun(m, fetchHeatmapCmd(0, m.selectedUUID)).heatmap.Profile == nil {
		t.Error("profile of the selected process dropped")
	}

	// An incremental list issued before the user left and came back.
	m.timeline.StepEntries, m.timeline.LastFetchedStep = nil, 0
	d.mu.Lock()
	d.steps = 6
	d.mu.Unlock()
	if n := len(dashRun(m, fetchStepsCmd(m.selectedUUID, 0, 3)).timeline.StepEntries); n != 0 {
		t.Errorf("list starting after step 3 applied to an empty timeline: %d entries", n)
	}
}

func TestDashboard_ReplayCanBeQuit(t *testing.T) {
	quits := func(m dashboardModel, key tea.KeyPressMsg) bool {
		_, cmd := m.Update(key)
		if cmd == nil {
			return false
		}
		_, ok := cmd().(tea.QuitMsg)
		return ok
	}
	m := newTestReplayDashboardModel(t)
	if !quits(m, tea.KeyPressMsg{Code: 'q', Text: "q"}) {
		t.Error("q does not quit")
	}
	ctrlC := tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}
	if !quits(m, ctrlC) {
		t.Error("Ctrl+C does not quit")
	}
	m.activePane, m.search.Mode = paneTimeline, true
	if quits(m, tea.KeyPressMsg{Code: 'q', Text: "q"}) {
		t.Error("q typed into the search box quits")
	}
	if !quits(m, ctrlC) {
		t.Error("Ctrl+C does not quit while searching")
	}
}
