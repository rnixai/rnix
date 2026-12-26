package main

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

// activeProc was active the given time ago.
func activeProc(pid types.PID, ago time.Duration) vfs.ProcInfo {
	p := dashProc(pid, "work")
	p.LastHeartbeat = time.Now().Add(-ago)
	return p
}

func wantSelected(t *testing.T, m dashboardModel, what string, pid types.PID) {
	t.Helper()
	if m.selectedPID != pid || m.tree.Rows[m.tree.Cursor].Proc.PID != pid || m.timeline.AttachedPID != pid {
		t.Errorf("%s: selected PID %d, cursor on %d, timeline of %d; want %d", what,
			m.selectedPID, m.tree.Rows[m.tree.Cursor].Proc.PID, m.timeline.AttachedPID, pid)
	}
}

func TestDashboard_FollowIsOffByDefault(t *testing.T) {
	d := startDashDaemon(t, 0, activeProc(1, time.Second), activeProc(2, time.Second))
	m := startDashboard(t)
	m = dashSelect(m, dashProc(1, "").UUID)
	d.setProcs(activeProc(1, time.Minute), activeProc(2, 0))
	wantSelected(t, dashTicks(m, 2), "another process is active", 1)
	if strings.Contains(dashText(m), "[follow]") {
		t.Error("the title says follow")
	}
}

func TestDashboard_Follow(t *testing.T) {
	d := startDashDaemon(t, 0, activeProc(1, 0), activeProc(2, time.Minute), activeProc(3, time.Minute))
	m := dashSelect(startDashboard(t), dashProc(3, "").UUID)
	m = dashTicks(dashType(m, "A"), 1)
	wantSelected(t, m, "follow switched on", 1)
	if !strings.Contains(dashText(m), "[follow]") {
		t.Error("the title does not say follow")
	}

	d.setProcs(activeProc(1, 3*time.Second), activeProc(2, 0), activeProc(3, time.Minute))
	m = dashTicks(m, 1)
	wantSelected(t, m, "short silence", 1)

	d.setProcs(activeProc(1, 10*time.Second), activeProc(2, 0), activeProc(3, time.Minute))
	m.tree.LastEventByPID = map[types.PID]time.Time{}
	m = dashTicks(m, 1)
	wantSelected(t, m, "long silence", 2)

	// A parent that waits for its child still has a heartbeat.
	child := activeProc(4, time.Second)
	child.PPID = 2
	d.setProcs(activeProc(1, time.Minute), activeProc(2, 0), activeProc(3, time.Minute), child)
	m = dashTicks(m, 1)
	wantSelected(t, m, "child started", 4)

	child.State = types.StateDead
	d.setProcs(activeProc(1, time.Minute), activeProc(2, 0), activeProc(3, time.Minute), child)
	m = dashTicks(m, 1)
	wantSelected(t, m, "child ended", 2)

	// Selecting a process by hand ends it.
	m.activePane = paneTree
	m = dashSend(m, tea.KeyPressMsg{Code: tea.KeyEnd})
	picked := m.selectedPID
	if m.tree.Follow || picked == 2 {
		t.Fatalf("follow = %v, selected %d after End", m.tree.Follow, picked)
	}
	wantSelected(t, dashTicks(m, 2), "selected by hand", picked)
}

func TestDashboard_FollowWaitsForDialogs(t *testing.T) {
	startDashDaemon(t, 0, activeProc(1, time.Minute), activeProc(2, 0))
	base := dashSelect(startDashboard(t), dashProc(1, "").UUID)
	base.tree.Follow = true
	for name, open := range map[string]func(*dashboardModel){
		"kill":      func(m *dashboardModel) { m.confirmKill, m.confirmPID = true, 1 },
		"help":      func(m *dashboardModel) { m.helpOverlay = true },
		"inspector": func(m *dashboardModel) { m.viewMode = viewStepInspector },
	} {
		m := base
		open(&m)
		if m = dashTicks(m, 1); m.selectedPID != 1 {
			t.Errorf("%s: selection moved to %d", name, m.selectedPID)
		}
	}
	wantSelected(t, dashTicks(base, 1), "nothing open", 2)
}
