package main

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/internal/ui"
)

// renderFixedPanel renders content inside a rigid bordered container.
// The panel never grows beyond the specified (width, height).
//
// Layout-First principle:
//  1. Each line is truncated to innerW (prevents wrapping → panel inflation)
//  2. Total lines are clipped to innerH (prevents overflow)
//  3. Height(innerH) is now an exact value (content ≤ innerH, no inflation)
//
// This replaces the previous pattern of style.Border().Width().Height().Render()
// where Height was only a minimum, causing panels to grow when content wrapped.
func renderFixedPanel(content string, width, height int, borderColor lipgloss.Color) string {
	innerW := max(width-2, 1)
	innerH := max(height-2, 1)

	// Step 1: truncate each line to innerW (prevent wrapping)
	//
	// Truncation appends an ellipsis so the cut is visible — a silent hard
	// clip can land mid-token and misrepresent data (e.g. "deepseek-v4-flash-free"
	// rendering as "deepseek-v4-flash", see investigations/dashboard-model-mismatch
	// Follow-up S4). MaxWidth is ANSI-safe; the marker inherits no style.
	ellipsis := "…"
	if ui.IsASCIIMode() {
		ellipsis = "..."
	}
	ellipsisW := lipgloss.Width(ellipsis)
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		if lipgloss.Width(line) > innerW {
			if innerW > ellipsisW {
				lines[i] = lipgloss.NewStyle().MaxWidth(innerW-ellipsisW).Render(line) + ellipsis
			} else {
				// Degenerate width: no room for a marker, fall back to a hard cut.
				lines[i] = lipgloss.NewStyle().MaxWidth(innerW).Render(line)
			}
		}
	}

	// Step 2: clip total lines to innerH (prevent overflow)
	if len(lines) > innerH {
		lines = lines[:innerH]
	}

	// Step 3: render in bordered style — Height is now exact (content ≤ innerH)
	style := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(borderColor).
		Width(innerW).
		Height(innerH)

	return style.Render(strings.Join(lines, "\n"))
}

// isStaleResult reports whether an async result was requested for a process that
// is no longer selected. Historical processes all have PID 0, so the UUID
// decides whenever the request carried one.
func (m dashboardModel) isStaleResult(pid types.PID, uuid string) bool {
	if uuid != "" {
		return uuid != m.selectedUUID
	}
	return pid != 0 && pid != m.selectedPID
}

// nonNil turns a nil slice into an empty one. The pane models read nil as "never
// loaded" and would refetch an empty result on every tick.
func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// alertReserve returns the lines taken by the alert strip including its border.
func (m dashboardModel) alertReserve() int {
	alertH := alertStripHeight(len(m.alertStrip.Events), m.alertStrip.Expanded)
	if alertH > 0 {
		return alertH + 1
	}
	return 0
}

// rightPaneInnerHeight returns the number of content lines of the right pane, or
// of the expanded pane. Mirrors renderDashboard and renderDefaultLayout.
func (m dashboardModel) rightPaneInnerHeight() int {
	h := m.height
	if h == 0 {
		h = 40
	}
	h = max(h-m.titleBarHeight()-1-m.alertReserve(), 3)
	if m.viewMode == viewDefault {
		h = max(h-3, 3) // detail cards
	}
	return max(h-2, 1)
}

// scrollKey applies a navigation key to a scroll offset over total lines of
// which page are visible. Returns handled=false for any other key.
func scrollKey(key string, offset, total, page int) (int, bool) {
	last := max(total-page, 0)
	offset = min(offset, last)
	if key == "space" || key == " " {
		key = "pgdown"
	}
	handled := ui.HandleListKey(key, nil, &offset, last+1, ui.ListNavOpts{PageSize: max(page-1, 1)})
	return offset, handled
}

// scrollLines returns the page of lines starting at offset, and its 1-based
// position ("3-12/40"), empty when everything fits.
func scrollLines(lines []string, offset, page int) ([]string, string) {
	if len(lines) <= page {
		return lines, ""
	}
	offset = max(0, min(offset, len(lines)-page))
	return lines[offset : offset+page], fmt.Sprintf("%d-%d/%d", offset+1, offset+page, len(lines))
}

// clipLines keeps at most n lines of s.
func clipLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) <= n {
		return s
	}
	return strings.Join(lines[:n], "\n")
}
