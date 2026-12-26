// Package inspector — search.go (Story 38-5 PR11 Step 4(a-2))
//
// Inspector 搜索 helpers，迁出自 cmd/rnix/dashboard_inspector.go：
//
//   - IsBackScrollKey         （原 isBackScrollKey · Follow Live 触发判定）
//   - FindInspectorMatchesByPos （原 findInspectorMatchesByPos · 词级搜索）
//   - ApplyWordLevelHighlight （原 applyWordLevelHighlight · 词级高亮）
//
// 全部纯函数（不依赖 dashboardModel / InspectorState），仅消费 string 输入和
// SearchMatchPos 类型（已在 state.go 中定义为公开类型）。Story 36-5/36-6/38-3
// AC#8 落地的搜索行为完整保留。
package inspector

import (
	"regexp"
	"strings"

	"github.com/charmbracelet/lipgloss"
)

// IsBackScrollKey 判断按键是否触发 viewport 向后（向上 / 早期内容）滚动，从而
// 触发 Story 36-6 AC-13 的 Follow Live 自动关闭。
//
// 列表与原 cmd/rnix.isBackScrollKey 等价：k / up / pgup / pageup / ctrl+u /
// ctrl+b / g。其它键（包括 j / down / pgdn / G）返回 false。
func IsBackScrollKey(key string) bool {
	switch key {
	case "k", "up", "pgup", "pageup", "ctrl+u", "ctrl+b", "g":
		return true
	}
	return false
}

// FindInspectorMatchesByPos locates every case-insensitive occurrence of query.
// It matches the text as it is displayed: color sequences are ignored, also in
// the middle of a match. The positions refer to content itself, so a range can
// contain such sequences. An empty query matches nothing.
func FindInspectorMatchesByPos(content, query string) []SearchMatchPos {
	if query == "" {
		return nil
	}
	re, err := regexp.Compile("(?i)" + regexp.QuoteMeta(query))
	if err != nil {
		return nil
	}
	var out []SearchMatchPos
	lineStart, lineIdx := 0, 0
	for line := range strings.SplitSeq(content, "\n") {
		plain, offsets := plainText(line)
		at := func(i int) int { // offset in content of byte i of plain
			if offsets != nil {
				i = offsets[i]
			}
			return lineStart + i
		}
		for _, m := range re.FindAllStringIndex(plain, -1) {
			out = append(out, SearchMatchPos{
				LineIdx:   lineIdx,
				ByteStart: at(m[0]),
				ByteEnd:   at(m[1]-1) + 1,
			})
		}
		lineStart += len(line) + 1
		lineIdx++
	}
	return out
}

// plainText returns line without escape sequences, and for each of its bytes the
// offset in line (nil when nothing was removed).
func plainText(line string) (string, []int) {
	if strings.IndexByte(line, 0x1b) < 0 {
		return line, nil
	}
	var b strings.Builder
	var offsets []int
	for i := 0; i < len(line); {
		if line[i] == 0x1b {
			i += escapeLen(line[i:])
			continue
		}
		b.WriteByte(line[i])
		offsets = append(offsets, i)
		i++
	}
	return b.String(), offsets
}

// ApplyWordLevelHighlight renders the matches at positions (in ascending order)
// with curStyle for the current match and otherStyle for the rest. The color of
// the text around a match is restored after it.
//
// searchMatches holds the line of each match and matchIdx the current one. If
// there is not one entry per position, every match on that line is current.
func ApplyWordLevelHighlight(content string, positions []SearchMatchPos, searchMatches []int, matchIdx int, curStyle, otherStyle lipgloss.Style) string {
	currentLine := -1
	if matchIdx >= 0 && matchIdx < len(searchMatches) {
		currentLine = searchMatches[matchIdx]
	}
	perMatch := len(searchMatches) == len(positions)

	var b strings.Builder
	done := 0
	color := ""
	for i, p := range positions {
		if p.ByteStart < done || p.ByteEnd > len(content) || p.ByteStart >= p.ByteEnd {
			continue
		}
		before, matched := content[done:p.ByteStart], content[p.ByteStart:p.ByteEnd]
		style := otherStyle
		if (perMatch && i == matchIdx) || (!perMatch && p.LineIdx == currentLine) {
			style = curStyle
		}
		color = openSGR(matched, openSGR(before, color))
		b.WriteString(before)
		b.WriteString(style.Render(StripANSI(matched)))
		b.WriteString(color)
		done = p.ByteEnd
	}
	b.WriteString(content[done:])
	return b.String()
}
