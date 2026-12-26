package ui

import (
	"strings"
	"time"
	"unicode"

	"github.com/mattn/go-runewidth"

	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

// SingleLine replaces control characters (newlines, tabs, ...) with spaces, so
// that free text such as an intent cannot add lines to a table row.
func SingleLine(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

// TruncateWidth cuts s to at most width terminal columns, ending it with tail
// when something was cut. Wide characters are never split.
func TruncateWidth(s string, width int, tail string) string {
	if width <= 0 {
		return ""
	}
	if DisplayWidth(tail) >= width {
		tail = ""
	}
	return runewidth.Truncate(s, width, tail)
}

// PadRight pads s with spaces to width terminal columns. fmt's %-*s counts
// runes, which misaligns every column after a wide character.
func PadRight(s string, width int) string {
	if pad := width - DisplayWidth(s); pad > 0 {
		return s + strings.Repeat(" ", pad)
	}
	return s
}

// ProcElapsed returns how long a process has been running, without the time it
// spent paused. The clock stops when the process exits or while it is paused.
func ProcElapsed(p vfs.ProcInfo, now time.Time) time.Duration {
	end := now
	switch {
	case p.DeadAt.After(p.CreatedAt):
		end = p.DeadAt
	case p.IsPaused && !p.PausedAt.IsZero():
		end = p.PausedAt
	case (p.State == types.StateDead || p.State == types.StateZombie) && p.LastHeartbeat.After(p.CreatedAt):
		// Exited, but the exit time was not recorded (being reaped, or loaded
		// after a daemon crash): the last sign of life is the best estimate.
		end = p.LastHeartbeat
	}
	return max(end.Sub(p.CreatedAt)-p.PausedTotal, 0)
}

// asciiGlyphs maps the symbols the UI draws with to ASCII of the same width, so
// that replacing them in a finished screen moves nothing.
var asciiGlyphs = strings.NewReplacer(
	"⚠\xef\xb8\x8f", "!!", // with the emoji variation selector it is 2 columns wide
	"─", "-", "━", "-", "╌", "-", "═", "=", "│", "|", "┃", "|", "┊", ":", "║", "|",
	"┌", "+", "┐", "+", "└", "+", "┘", "+", "├", "+", "┤", "+", "┬", "+", "┴", "+", "┼", "+",
	"╭", "+", "╮", "+", "╰", "+", "╯", "+",
	"█", "#", "▓", "#", "▒", "=", "░", "-",
	"←", "<", "→", ">", "↑", "^", "↓", "v", "↲", "<", "↳", ">", "↻", "~", "⟳", "~", "⇅", "%",
	"▶", ">", "▷", ">", "▸", ">", "►", ">", "▼", "v", "▾", "v",
	"●", "*", "○", "o", "◆", "*", "◈", "*", "★", "*", "•", "*", "·", ".", "⊘", "/",
	"✓", "+", "✕", "x", "✗", "x", "×", "x", "⚠", "!", "⏸", "=", "⏱", "@", "⧖", "@", "⌥", "M", "‖", "=",
	"❶", "1", "❷", "2", "❸", "3", "❹", "4", "❺", "5", "❻", "6",
	"—", "-", "–", "-", "…", "~", "⋯", "~", "≤", "<", "µ", "u",
	"✨", "* ", "❓", "? ", "💭", "~ ", "🔗", "& ", "🔧", "% ", "🔴", "! ", "🟡", "S ", "🟢", "R ", "🛡", "I",
)

// ASCIIGlyphs replaces the symbols the UI draws with (borders, arrows, marks,
// bars) by ASCII characters of the same width. Other text, such as Chinese,
// is left alone.
func ASCIIGlyphs(s string) string {
	return asciiGlyphs.Replace(s)
}

// Sym returns a symbol or a piece of fixed UI text for this terminal: as is, or
// in ASCII when Unicode is off. Do not pass user content through it.
func (r *Renderer) Sym(s string) string {
	if r.Profile.IsUnicode {
		return s
	}
	switch s {
	case "→":
		return "->"
	case "←":
		return "<-"
	}
	return ASCIIGlyphs(s)
}
