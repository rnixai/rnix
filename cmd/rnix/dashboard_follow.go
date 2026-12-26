package main

import (
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/internal/ui"
	"github.com/rnixai/rnix/vfs"
)

// followQuiet is how long the selected process must be silent before following
// moves on, so that agents running in parallel do not take turns every second.
const followQuiet = 5 * time.Second

// registerFollowKey binds A, which switches following on and off.
func registerFollowKey(l *ui.KeyLayer) {
	toggle := func(_ tea.KeyPressMsg, ctx ui.KeyContext) (bool, ui.KeyContext, tea.Cmd) {
		m := ctx.(dashboardModel)
		if m.replayMode || m.timeline.StepFilterMode {
			return false, m, nil
		}
		m.tree.Follow = !m.tree.Follow
		m.statusMsg = "Follow: off"
		if m.tree.Follow {
			m.statusMsg = "Follow: on, selects the most active process until you select one"
		}
		m.statusMsgTTL = statusMsgDefaultTTL
		return true, m, nil
	}
	l.Bindings["A"] = toggle
	l.Bindings["shift+A"] = toggle
	l.Docs["A"] = ui.KeyDoc{Key: "A", Description: "Follow the most active process on/off"}
}

// followActive selects the process that was active last, if following is on.
func (m dashboardModel) followActive(now time.Time) dashboardModel {
	if !m.tree.Follow || (m.viewMode != viewDefault && m.viewMode != viewExpanded) ||
		m.confirmKill || m.helpOverlay || m.timelineSearchInput() || m.tree.SearchMode || m.tree.SearchQuery != "" {
		return m
	}
	running := func(p vfs.ProcInfo) bool {
		return p.PID > 0 && !p.IsPaused && (p.State == types.StateRunning || p.State == types.StateCreated)
	}
	// A process that waits for a child has a heartbeat too, but the child works.
	parents := map[types.PID]bool{}
	for _, p := range m.processes {
		if running(p) {
			parents[p.PPID] = true
		}
	}

	best := -1
	var bestTime time.Time
	for i, row := range m.tree.Rows {
		p := row.Proc
		if !running(p) || parents[p.PID] {
			continue
		}
		last := m.tree.LastEventByPID[p.PID]
		if p.UUID == m.selectedUUID && now.Sub(last) < followQuiet {
			return m
		}
		if best < 0 || last.After(bestTime) {
			best, bestTime = i, last
		}
	}
	if best < 0 || m.tree.Rows[best].Proc.UUID == m.selectedUUID {
		return m
	}
	m.tree.Cursor = best
	if lines := m.dashboardVisibleLines(); best < m.tree.Offset || best >= m.tree.Offset+lines {
		m.tree.Offset = max(best-lines/2, 0)
	}
	return selectProcess(m, m.tree.Rows[best])
}
