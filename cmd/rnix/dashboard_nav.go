// Package main — dashboard_nav.go (Story 38.1)
//
// 键位主入口。实际调度由 internal/ui/keylayer.go 的 3 层 Dispatcher 完成
// （Layer 0 Global / Layer 1 View / Layer 2 Pane）；Layer 2 Fallback 委托
// 给 dispatchPaneKey（dashboard_pane_dispatcher.go）。
// 见 dashboard_keylayers.go 各层 KeyLayer 注册。
// modal 守卫（confirmKill / helpOverlay / viewDebug 优先）在
// dashboard_modal_guards.go。
package main

import (
	tea "charm.land/bubbletea/v2"

	dashboardevent "github.com/rnixai/rnix/internal/dashboard/event"
	"github.com/rnixai/rnix/internal/ui"
)

// dashboardKey 是键位主入口。守卫顺序：
//
//	inspector → 搜索输入 → replay → modal guards → 3 层 Dispatcher
func (m dashboardModel) dashboardKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	// The terminal is in raw mode, so this is the only way out in every state.
	if msg.String() == "ctrl+c" {
		return m, tea.Quit
	}
	if m.viewMode == viewStepInspector {
		return m.inspectorKey(msg)
	}
	if mm, handled := m.handleSearchInput(msg.String()); handled {
		return mm, nil
	}
	if m.replayMode {
		return m.handleReplayKey(msg.String())
	}
	if mm, cmd, handled := m.applyModalGuards(msg); handled {
		return mm, cmd
	}
	// The filter owns its keys while it is open. The global and view layers bind
	// some of them too: `r` resumes a process there and Esc leaves the view.
	if m.timeline.StepFilterMode && dashboardevent.IsStepFilterKey(msg.String()) {
		m = m.handleStepFilterKey(msg.String())
		if m.viewMode == viewDebug {
			m.clampDebugCursor()
		}
		return m, nil
	}
	if m.dispatcher != nil {
		newCtx, cmd, consumed := m.dispatcher.Handle(msg, ui.ViewID(m.viewMode), ui.PaneID(m.activePane), m)
		if mm, ok := newCtx.(dashboardModel); ok {
			m = mm
		}
		if consumed {
			return m, cmd
		}
	}
	return m, nil
}

// timelineSearchInput 报告 Timeline 搜索框是否正在接收输入。
func (m dashboardModel) timelineSearchInput() bool {
	return m.search.Mode && m.activePane == paneTimeline
}

// handleSearchInput 在搜索输入态下接管全部按键（Ctrl+C 除外）。必须先于
// Dispatcher 执行：否则查询串里的 q 会退出、K 会弹出 kill 确认、数字会切换面板。
func (m dashboardModel) handleSearchInput(key string) (dashboardModel, bool) {
	if key == "ctrl+c" || m.confirmKill || m.helpOverlay {
		return m, false
	}
	if m.timelineSearchInput() {
		if key == "esc" {
			m.search.ExitSearchMode()
			return m, true
		}
		return m.handleTimelineSearchKey(key), true
	}
	if m.tree.SearchMode && m.viewMode == viewExpanded && m.expandedPane == paneTree {
		mm, _, handled := m.handleExpandedTreeKey(key)
		return mm, handled
	}
	return m, false
}
