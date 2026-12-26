package ui

import (
	"fmt"
	"strings"

	"github.com/mattn/go-runewidth"
)

// RenderResult outputs a result box with a double-line border.
// Border color is success green; width adapts to min(termWidth, 120).
// Long content (>20 lines) is truncated with a line count indicator.
func RenderResult(r *Renderer, title string, content string) {
	if r.OutputMode == ModeQuiet || r.OutputMode == ModeJSON {
		return
	}

	maxWidth := max(min(r.Profile.Width, 120), 20)

	// Build top border: ══ {title} ══...══
	bar := r.Sym("═")
	titlePart := fmt.Sprintf("%s %s %s", bar+bar, title, bar+bar)
	remaining := maxWidth - runeLen(titlePart)
	if remaining > 0 {
		titlePart += strings.Repeat(bar, remaining)
	}

	// Build bottom border
	bottomBorder := strings.Repeat(bar, maxWidth)

	// Truncate long content
	lines := strings.Split(content, "\n")
	const maxLines = 20
	truncated := false
	totalLines := len(lines)
	if totalLines > maxLines {
		lines = lines[:maxLines]
		truncated = true
	}

	// Indent content with 2 spaces
	var indented strings.Builder
	for _, line := range lines {
		indented.WriteString("  ")
		indented.WriteString(line)
		indented.WriteString("\n")
	}
	if truncated {
		hint := fmt.Sprintf("  ... (%d lines total, %d more omitted)\n", totalLines, totalLines-maxLines)
		indented.WriteString(hint)
	}

	if r.Profile.ColorLevel > 0 {
		fmt.Fprintf(r.Writer, "%s\n%s%s\n", SuccessStyle.Render(titlePart), indented.String(), SuccessStyle.Render(bottomBorder))
	} else {
		fmt.Fprintf(r.Writer, "%s\n%s%s\n", titlePart, indented.String(), bottomBorder)
	}
}

// DisplayWidth returns the terminal display width of a string, accounting
// for double-width CJK characters via go-runewidth.
func DisplayWidth(s string) int {
	return runewidth.StringWidth(s)
}

// runeLen is a package-internal alias for DisplayWidth.
func runeLen(s string) int {
	return DisplayWidth(s)
}
