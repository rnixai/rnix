package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	rnix "github.com/rnixai/rnix"
	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

// typeKeys feeds each rune as a key press and fails if any returns a command
// (quit, resume, pause and kill all do).
func typeKeys(t *testing.T, m dashboardModel, text string) dashboardModel {
	t.Helper()
	for _, r := range text {
		msg := tea.KeyPressMsg{Code: r, Text: string(r)}
		if r >= 'A' && r <= 'Z' {
			msg = tea.KeyPressMsg{Code: r + 'a' - 'A', ShiftedCode: r, Mod: tea.ModShift, Text: string(r)}
		}
		next, cmd := m.dashboardKey(msg)
		m = next.(dashboardModel)
		if cmd != nil {
			t.Fatalf("typing %q in %q ran a command", r, text)
		}
		if m.confirmKill {
			t.Fatalf("typing %q opened the kill prompt", r)
		}
	}
	return m
}

func searchModel(t *testing.T) dashboardModel {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	return newTestDashboardModel([]vfs.ProcInfo{{PID: 1, UUID: "u1", State: types.StateRunning}, {PID: 2, UUID: "u2", State: types.StateDead}})
}

const awkwardQuery = "quit repKill zsp 1?["

func TestDashboard_TimelineSearchTakesEveryKey(t *testing.T) {
	m := searchModel(t)
	m.activePane = paneTimeline
	m.selectedPID, m.selectedUUID = 2, "u2"
	m.search.EnterSearchMode(false)
	m = typeKeys(t, m, awkwardQuery)
	if m.search.Query != awkwardQuery || m.activePane != paneTimeline {
		t.Fatalf("query = %q pane = %v", m.search.Query, m.activePane)
	}
	if s := m.renderDashboardStatus(); !strings.Contains(s, "/"+awkwardQuery+"_") {
		t.Errorf("status bar does not show the query: %q", s)
	}
	next, _ := m.dashboardKey(tea.KeyPressMsg{Code: tea.KeyEscape})
	if m = next.(dashboardModel); m.search.Mode || m.search.Query != "" {
		t.Errorf("esc did not leave search: %+v", m.search)
	}
}

func TestDashboard_TreeSearchTakesEveryKey(t *testing.T) {
	m := searchModel(t)
	m.viewMode, m.expandedPane, m.activePane = viewExpanded, paneTree, paneTree
	m.selectedPID, m.selectedUUID = 1, "u1"
	m.tree.SearchMode = true
	m = typeKeys(t, m, awkwardQuery)
	if m.tree.SearchQuery != awkwardQuery || !m.tree.SearchMode {
		t.Errorf("query = %q", m.tree.SearchQuery)
	}
}

func TestDashboard_CtrlCStillQuitsWhileSearching(t *testing.T) {
	m := searchModel(t)
	m.activePane = paneTimeline
	m.search.EnterSearchMode(false)
	if _, cmd := m.dashboardKey(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}); cmd == nil {
		t.Error("ctrl+c must still quit")
	}
}

// From a project subdirectory, install writes to the project root, so the
// scopes every skill command reads must be the project root's as well.
func TestSkillScopes_SubdirectoryUsesProjectRoot(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	sub := filepath.Join(root, "a", "b")
	for _, d := range []string{filepath.Join(root, ".rnix"), sub} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	w, err := resolveWriteScope(sub, false, false)
	if err != nil {
		t.Fatal(err)
	}
	scopes, _ := resolveSkillScopesAndPaths(sub)
	if len(scopes) == 0 || scopes[0] != w {
		t.Errorf("scopes = %+v, want %+v first", scopes, w)
	}
}

// Files edited between `rnix init` and the daemon's first sync must survive it.
func TestInitGlobal_EditsSurviveDaemonSync(t *testing.T) {
	dir := t.TempDir()
	if err := initGlobal(dir); err != nil {
		t.Fatal(err)
	}
	var target string
	_ = filepath.WalkDir(filepath.Join(dir, "agents"), func(p string, d os.DirEntry, _ error) error {
		if target == "" && filepath.Base(p) == "instructions.md" {
			target = p
		}
		return nil
	})
	if target == "" {
		t.Fatal("no built-in agent extracted")
	}
	if err := os.WriteFile(target, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		config.ExtractEmbeddedSmart(rnix.EmbeddedAgents, "lib/agents", filepath.Join(dir, "agents"))
	}
	if data, _ := os.ReadFile(target); string(data) != "mine" {
		t.Errorf("user edit overwritten: %.60q", data)
	}
}
