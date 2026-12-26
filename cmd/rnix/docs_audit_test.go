package main

import (
	"bytes"
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	dashboardevent "github.com/rnixai/rnix/internal/dashboard/event"
	"github.com/rnixai/rnix/ipc"
)

// The filter shares keys with the global and view layers; while it is open they
// are the filter's.
func TestDashboard_FilterOwnsItsKeys(t *testing.T) {
	d := startDashDaemon(t, 3, reaped(failed(dashProc(3, "old"), "x")))
	for _, view := range []viewMode{viewDefault, viewExpanded} {
		m := startDashboard(t)
		m.activePane, m.viewMode, m.expandedPane = paneTimeline, view, paneTimeline
		m.timeline.StepFilterMode = true
		d.takeRequests()
		before := maps.Clone(m.timeline.StepFilters)
		m = dashType(m, "r")
		if n := len(d.takeRequests()[string(ipc.MethodResume)]); n != 0 {
			t.Errorf("view %v: r in the filter resumed a process", view)
		}
		want, _, _ := dashboardevent.ApplyStepFilterKey(before, true, "r")
		if !maps.Equal(m.timeline.StepFilters, want) {
			t.Errorf("view %v: r did not change the filter", view)
		}
		if m = dashType(m, "z"); m.viewMode != view {
			t.Errorf("view %v: z in the filter switched to view %v", view, m.viewMode)
		}
		m = dashSend(m, tea.KeyPressMsg{Code: tea.KeyEscape})
		if m.timeline.StepFilterMode || m.viewMode != view {
			t.Errorf("view %v: Esc: filter open %v, view %v", view, m.timeline.StepFilterMode, m.viewMode)
		}
	}
}

func TestReplayDashboard_SwitchesPanes(t *testing.T) {
	m := newTestReplayDashboardModel(t)
	m = dashType(m, "3")
	if m.activePane != paneHeatmap || m.rightPane != paneHeatmap {
		t.Errorf("3: active pane %v, right pane %v", m.activePane, m.rightPane)
	}
	if m = dashType(m, "1"); m.activePane != paneTree {
		t.Errorf("1: active pane %v", m.activePane)
	}
	if m = dashSend(m, tea.KeyPressMsg{Code: tea.KeyTab}); m.activePane != paneHeatmap {
		t.Errorf("Tab: active pane %v", m.activePane)
	}
}

func TestScriptEvents_PauseAndResume(t *testing.T) {
	for _, name := range []string{"ScriptStmtPaused", "ScriptStmtResumed"} {
		if !slices.Contains(scriptSyscalls, name) {
			t.Errorf("%s is not shown in the dashboard", name)
		}
	}
}

func TestGdb_QualityTextWithSpaces(t *testing.T) {
	for in, want := range map[string][]string{
		`quality --pattern "two words"`: {"quality", "--pattern", "two words"},
		`quality --eval has an example`: {"quality", "--eval", "has an example"},
		`quality --pattern one`:         {"quality", "--pattern", "one"},
		`syscall Open`:                  {"syscall", "Open"},
	} {
		if got := joinQualityText(strings.Fields(in)); !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}

func TestJSONFlag_WithoutDaemon(t *testing.T) {
	savedSock, savedJSON := ipc.SocketPathOverride, flagJSON
	ipc.SocketPathOverride, flagJSON = filepath.Join(t.TempDir(), "none.sock"), true
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Cleanup(func() { ipc.SocketPathOverride, flagJSON = savedSock, savedJSON })
	for _, c := range []struct {
		name string
		run  func(*bytes.Buffer) error
		key  string
	}{
		{"daemon status", func(b *bytes.Buffer) error { daemonStatusCmd.SetOut(b); return runDaemonStatus(daemonStatusCmd, nil) }, "status"},
		{"daemon stop", func(b *bytes.Buffer) error { daemonStopCmd.SetOut(b); return runDaemonStop(daemonStopCmd, nil) }, "stopped"},
		{"config show", func(b *bytes.Buffer) error { configShowCmd.SetOut(b); return runConfigShow(configShowCmd, nil) }, "feature_flags"},
	} {
		var b bytes.Buffer
		if err := c.run(&b); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var resp struct {
			OK   bool
			Data map[string]any
		}
		if err := json.Unmarshal(b.Bytes(), &resp); err != nil || !resp.OK || resp.Data[c.key] == nil {
			t.Errorf("%s --json: %q (%v)", c.name, b.String(), err)
		}
	}
}
