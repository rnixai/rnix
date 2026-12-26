package main

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/rnixai/rnix/internal/dashboard/tree"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/internal/ui"
	"github.com/rnixai/rnix/ipc"
	"github.com/rnixai/rnix/vfs"
	"github.com/spf13/cobra"
)

var topCmd = &cobra.Command{
	Use:   "top",
	Short: "Real-time process monitoring dashboard",
	Long:  "Interactive TUI showing process tree, status, and resource consumption in real-time.",
	Args:  cobra.NoArgs,
	RunE:  runTop,
}

// treeNode / flatRow are type aliases to internal/dashboard/tree (Story 38-5 PR2 Step 1).
// 字段公开（Proc/Children/Prefix/Depth/Collapsed），既支持 rnix top 也供 dashboard 共享。
type treeNode = tree.TreeNode

type flatRow = tree.FlatRow

// buildTree / flattenTree thin wrappers — 主体迁出至 internal/dashboard/tree (Story 38-5 PR2 Step 1)。
func buildTree(procs []vfs.ProcInfo) []*treeNode {
	return tree.BuildTree(procs)
}

func flattenTree(roots []*treeNode) []flatRow {
	return tree.FlattenTree(roots)
}

// topSummaryLine renders the top summary bar showing active count, total tokens, and uptime.
func topSummaryLine(procs []vfs.ProcInfo, uptime time.Duration) string {
	var active, zombie, totalTokens int
	for _, p := range procs {
		switch p.State {
		case types.StateRunning, types.StateCreated:
			active++
		case types.StateZombie:
			zombie++
		}
		totalTokens += p.TokensUsed
	}

	var b strings.Builder
	fmt.Fprintf(&b, "rnix top — %d active", active)
	if zombie > 0 {
		fmt.Fprintf(&b, ", %d zombie", zombie)
	}
	fmt.Fprintf(&b, " | Tokens: %s | Up: %s",
		ui.FormatTokens(totalTokens), ui.FormatDuration(uptime))
	return b.String()
}

// --- bubbletea Model ---

type tickMsg time.Time

type topModel struct {
	processes          []vfs.ProcInfo
	rows               []flatRow
	cursor             int
	offset             int       // index of the first visible row
	launchDashboardPID types.PID // Story 27-5: set by Enter to launch dashboard
	client             *ipc.Client
	width              int
	height             int
	startTime          time.Time
	connected          bool
	err                error
	statusMsg          string
	statusUntil        time.Time // when statusMsg disappears
}

// topStatusTime is how long the result of an action stays on screen.
const topStatusTime = 4 * time.Second

// visibleRows returns how many process rows fit on the screen, between the four
// header lines and the footer. An unknown height means no limit.
func (m topModel) visibleRows() int {
	if m.height <= 0 {
		return len(m.rows)
	}
	n := m.height - 6
	if m.statusMsg != "" {
		n--
	}
	return max(n, 1)
}

// scrollToCursor moves the visible part of the list so that it contains the cursor.
func (m *topModel) scrollToCursor() {
	n := m.visibleRows()
	m.offset = min(m.offset, m.cursor, max(len(m.rows)-n, 0))
	m.offset = max(m.offset, m.cursor-n+1, 0)
}

func newTopModel(client *ipc.Client) topModel {
	return topModel{
		client:    client,
		startTime: time.Now(),
		connected: client != nil,
	}
}

func (m topModel) Init() tea.Cmd {
	return tickCmd()
}

func tickCmd() tea.Cmd {
	return tea.Tick(500*time.Millisecond, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
}

func (m topModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	switch msg := msg.(type) {
	case tickMsg:
		cmd = m.handleTick()

	case tea.KeyPressMsg:
		cmd = m.handleKey(msg)

	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
	}
	m.scrollToCursor()
	return m, cmd
}

func (m *topModel) handleTick() tea.Cmd {
	if time.Now().After(m.statusUntil) {
		m.statusMsg = ""
	}
	if m.client == nil {
		client, err := ipc.Dial(ipc.SocketPath())
		if err != nil {
			m.connected = false
			return tickCmd()
		}
		m.client = client
		m.connected = true
	}

	procs, err := m.client.ListProcs()
	if err != nil {
		m.client.Close()
		m.client = nil
		m.connected = false
		m.err = err
		return tickCmd()
	}

	m.err = nil
	m.connected = true
	m.processes = procs
	roots := buildTree(procs)
	m.rows = flattenTree(roots)

	if m.cursor >= len(m.rows) {
		m.cursor = max(0, len(m.rows)-1)
	}

	return tickCmd()
}

func (m *topModel) handleKey(msg tea.KeyPressMsg) tea.Cmd {
	key := msg.String()

	switch key {
	case "q", "ctrl+c":
		return tea.Quit
	case "up", "k":
		if m.cursor > 0 {
			m.cursor--
		}
	case "down", "j":
		if m.cursor < len(m.rows)-1 {
			m.cursor++
		}
	case "enter":
		if m.cursor < len(m.rows) {
			m.launchDashboardPID = m.rows[m.cursor].Proc.PID
			return tea.Quit
		}
	case "K":
		if m.cursor < len(m.rows) {
			m.killSelected(m.rows[m.cursor].Proc.PID)
		}
	}
	return nil
}

func (m *topModel) killSelected(pid types.PID) {
	if m.client == nil || pid == 0 {
		return
	}
	m.statusUntil = time.Now().Add(topStatusTime)
	if err := m.client.Kill(pid, types.SIGTERM, types.KillOriginTop); err != nil {
		m.statusMsg = fmt.Sprintf("✗ kill PID %d: %v", pid, err)
	} else {
		m.statusMsg = fmt.Sprintf("✓ signal sent to PID %d (SIGTERM)", pid)
	}
}

func (m topModel) View() tea.View {
	var b strings.Builder

	uptime := time.Since(m.startTime)
	summary := topSummaryLine(m.processes, uptime)
	if !m.connected {
		summary += " [disconnected]"
	}
	b.WriteString(summary)
	b.WriteString("\n")

	b.WriteString("\n")
	header := fmt.Sprintf("  %-5s %-5s %-9s %-15s %12s %8s", "PID", "PPID", "STATE", "SKILLS", "TOKENS", "ELAPSED")
	b.WriteString(header)
	b.WriteString("\n")
	b.WriteString("  " + strings.Repeat("─", 62))
	b.WriteString("\n")

	first := min(m.offset, len(m.rows))
	rows := m.rows[first:min(first+m.visibleRows(), len(m.rows))]
	for i, row := range rows {
		cursor := "  "
		if first+i == m.cursor {
			cursor = "▸ "
		}

		skills := "—"
		if len(row.Proc.Skills) > 0 {
			skills = ui.FormatSkills(row.Proc.Skills, 15, "—")
		}

		elapsed := ui.FormatDuration(elapsedDuration(row.Proc))
		var tokens string
		tokens = ui.FormatTokens(row.Proc.TokensUsed)
		if row.Proc.ContextBudget > 0 && row.Proc.LastInputTokens > 0 {
			pct := row.Proc.LastInputTokens * 100 / row.Proc.ContextBudget
			tokens = fmt.Sprintf("%s ctx:%d%%", tokens, pct)
			if pct >= 80 {
				tokens = ui.WarningStyle.Render(tokens)
			}
		}
		state := strings.ToLower(row.Proc.State.String())

		var line string
		if row.Prefix != "" {
			line = fmt.Sprintf("%s%s%-4d %-5d %-9s %-15s %12s %8s",
				cursor, row.Prefix,
				row.Proc.PID, row.Proc.PPID, state, skills, tokens, elapsed)
		} else {
			line = fmt.Sprintf("%s%-5d %-5d %-9s %-15s %12s %8s",
				cursor,
				row.Proc.PID, row.Proc.PPID, state, skills, tokens, elapsed)
		}
		b.WriteString(line)
		b.WriteString("\n")
	}

	for range m.visibleRows() - len(rows) {
		b.WriteString("\n")
	}
	if m.statusMsg != "" {
		b.WriteString("  ")
		b.WriteString(m.statusMsg)
		b.WriteString("\n")
	}
	b.WriteString("  [Enter: dashboard | K: kill | q: quit | ↑↓/jk: navigate]")
	if len(rows) < len(m.rows) {
		fmt.Fprintf(&b, " %d-%d of %d", first+1, first+len(rows), len(m.rows))
	}
	b.WriteString("\n")

	v := tea.NewView(b.String())
	v.AltScreen = true
	return v
}

// runTop is the cobra RunE handler for the "rnix top" command.
func runTop(_ *cobra.Command, _ []string) error {
	client, err := ipc.Dial(ipc.SocketPath())
	if err != nil {
		return fail(rootCmd.ErrOrStderr(), "top", "no rnix daemon running", "nothing to show",
			"start an agent first with: rnix -i \"intent\"")
	}

	model := newTopModel(client)
	p := tea.NewProgram(model)
	final, err := p.Run()
	if err != nil {
		client.Close()
		return fmt.Errorf("top: %w", err)
	}

	fm, ok := final.(topModel)
	if !ok {
		client.Close()
		return nil
	}

	if fm.launchDashboardPID > 0 {
		if fm.client != nil {
			fm.client.Close()
		} else {
			client.Close()
		}
		exe, err := os.Executable()
		if err != nil {
			return fmt.Errorf("top: cannot find rnix executable: %w", err)
		}
		return syscall.Exec(exe, []string{"rnix", "dashboard", fmt.Sprintf("--pid=%d", fm.launchDashboardPID)}, os.Environ())
	}

	if fm.client != nil {
		fm.client.Close()
	} else {
		client.Close()
	}
	return nil
}
