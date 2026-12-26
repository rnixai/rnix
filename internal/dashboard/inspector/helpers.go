// Package inspector — helpers.go (Story 38-5 PR11 Step 4(a-2))
//
// 纯 ANSI / Rune 字符串处理 helpers，迁出自 cmd/rnix/dashboard_inspector.go：
//   - StripANSIApprox       （原 stripANSIApprox · 测试 ANSI 剥离）
//   - TruncateANSIRunes     （原 truncateANSIRunes · 按可见列截断 + SGR 关闭）
//   - ChunkRunes            （原 chunkRunes · 按显示宽度切块 + SGR 跨块续色）
//
// 这些函数完全纯（不依赖 dashboardModel / InspectorState），因此独立可测可迁。
// cmd/rnix 端保留同名小写 wrapper 以兼容现有 dashboard_inspector_visual_test.go
// （该测试文件在 stripANSIApprox 上有 ~30+ 个调用点，是 38-3 视觉契约的关键证据）。
//
// 设计与 PR2 helpers / PR3 segmentColor / PR11 timeline pure helpers 同模式。
package inspector

import (
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/lipgloss"
	"github.com/mattn/go-runewidth"
)

// StripANSIApprox 移除字符串中的所有 ANSI 转义序列，返回纯文本。
//
// 实现：状态机扫描 — 检测 0x1b（ESC），进入 inEsc 状态后吞掉所有字符直到 'm'。
// 不严格识别 CSI / OSC 等高级序列，只针对 dashboard 中常见的 SGR 着色码足够用，
// 故名 "Approx"。已被 dashboard_inspector_visual_test.go 大量使用作为 ANSI byte
// 比较的 normalizer（profile-tolerant 视觉测试）。
//
// 性能：O(n) 单次扫描；无分配（仅内部 strings.Builder）。
func StripANSIApprox(s string) string {
	var b strings.Builder
	inEsc := false
	for _, r := range s {
		if r == 0x1b {
			inEsc = true
			continue
		}
		if inEsc {
			if r == 'm' {
				inEsc = false
			}
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// TruncateANSIRunes cuts s to maxCols terminal columns without splitting an ANSI
// sequence or a wide character, and resets the color if one was open at the cut.
// Returns "" for maxCols <= 0.
func TruncateANSIRunes(s string, maxCols int) string {
	if maxCols <= 0 {
		return ""
	}
	if chunks := ChunkRunes(s, maxCols); len(chunks) > 1 {
		return chunks[0]
	} else if openSGR(s, "") != "" {
		return s + "\x1b[0m"
	}
	return s
}

// WrapContent breaks lines longer than maxWidth terminal columns.
//
// Control characters that would move the cursor are removed and tabs become
// spaces: the terminal would draw them in a way the width does not account for.
func WrapContent(content string, maxWidth int) string {
	if maxWidth <= 0 {
		return content
	}
	var b strings.Builder
	first := true
	for line := range strings.SplitSeq(content, "\n") {
		for _, chunk := range ChunkRunes(displayLine(line), maxWidth) {
			if !first {
				b.WriteByte('\n')
			}
			first = false
			b.WriteString(chunk)
		}
	}
	return b.String()
}

// WrappedRow returns the row on which the match starts after WrapContent.
func WrappedRow(content string, match SearchMatchPos, maxWidth int) int {
	if match.ByteStart < 0 || match.ByteStart >= len(content) {
		return 0
	}
	_, size := utf8.DecodeRuneInString(content[match.ByteStart:])
	return strings.Count(WrapContent(content[:match.ByteStart+size], maxWidth), "\n")
}

// displayLine drops the control characters of a line, except for color
// sequences, and expands its tabs.
func displayLine(line string) string {
	if strings.IndexFunc(line, func(r rune) bool { return r < 0x20 || r == 0x7f }) < 0 {
		return line
	}
	var b strings.Builder
	for i := 0; i < len(line); {
		switch c := line[i]; {
		case c == 0x1b:
			n := escapeLen(line[i:])
			if seq := line[i : i+n]; isSGR(seq) {
				b.WriteString(seq)
			}
			i += n
		case c == '\t':
			b.WriteString("    ")
			i++
		case c < 0x20 || c == 0x7f:
			i++
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

// escapeLen returns the length of the ANSI escape sequence at the start of s,
// which begins with ESC.
func escapeLen(s string) int {
	if len(s) < 2 {
		return 1
	}
	switch s[1] {
	case '[':
		for i := 2; i < len(s); i++ {
			if s[i] >= 0x40 && s[i] <= 0x7e {
				return i + 1
			}
			if s[i] < 0x20 || s[i] > 0x7e {
				return i // not a sequence after all
			}
		}
		return len(s)
	case ']':
		for i := 2; i < len(s); i++ {
			if s[i] == 0x07 {
				return i + 1
			}
			if s[i] == 0x1b {
				if i+1 < len(s) && s[i+1] == '\\' {
					return i + 2
				}
				return i
			}
		}
		return len(s)
	}
	if s[1] >= 0x20 && s[1] <= 0x7e {
		return 2
	}
	return 1
}

func isSGR(seq string) bool {
	return strings.HasPrefix(seq, "\x1b[") && strings.HasSuffix(seq, "m")
}

// openSGR returns the color sequence in effect after s, given the one in effect
// before it ("" = none).
func openSGR(s, open string) string {
	for {
		i := strings.IndexByte(s, 0x1b)
		if i < 0 {
			return open
		}
		n := escapeLen(s[i:])
		if seq := s[i : i+n]; isSGR(seq) {
			open = seq
			if seq == "\x1b[0m" || seq == "\x1b[m" {
				open = ""
			}
		}
		s = s[i+n:]
	}
}

// StripANSI removes all ANSI escape sequences.
func StripANSI(s string) string {
	if strings.IndexByte(s, 0x1b) < 0 {
		return s
	}
	var b strings.Builder
	for {
		i := strings.IndexByte(s, 0x1b)
		if i < 0 {
			b.WriteString(s)
			return b.String()
		}
		b.WriteString(s[:i])
		s = s[i+escapeLen(s[i:]):]
	}
}

// ChunkRunes splits s into pieces of at most maxCols terminal columns. A color
// that is open at a break is closed there and opened again in the next piece. A
// character wider than maxCols gets a piece of its own.
func ChunkRunes(s string, maxCols int) []string {
	if maxCols <= 0 || lipgloss.Width(s) <= maxCols {
		return []string{s}
	}
	var out []string
	var cur strings.Builder
	cols := 0
	open := "" // color sequence in effect
	flush := func() {
		if open != "" {
			cur.WriteString("\x1b[0m")
		}
		out = append(out, cur.String())
		cur.Reset()
		cols = 0
	}
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			n := escapeLen(s[i:])
			seq := s[i : i+n]
			cur.WriteString(seq)
			open = openSGR(seq, open)
			i += n
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		w := runewidth.RuneWidth(r)
		if cols > 0 && cols+w > maxCols {
			flush()
			cur.WriteString(open)
		}
		cur.WriteString(s[i : i+size])
		cols += w
		i += size
	}
	if cols > 0 || len(out) == 0 {
		flush()
	} else {
		out[len(out)-1] += cur.String()
	}
	return out
}
