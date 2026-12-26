package inspector

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
)

const red, reset = "\x1b[31m", "\x1b[0m"

func TestChunkRunes_WideCharactersStayInside(t *testing.T) {
	for _, s := range []string{strings.Repeat("中", 20), "a" + strings.Repeat("中文 x", 20), red + "a" + strings.Repeat("中", 20) + reset} {
		for width := 2; width < 15; width++ {
			chunks := ChunkRunes(s, width)
			for _, c := range chunks {
				if w := lipgloss.Width(c); w > width {
					t.Fatalf("width %d: chunk %q has %d columns", width, c, w)
				}
			}
			if got := StripANSI(strings.Join(chunks, "")); got != StripANSI(s) {
				t.Fatalf("width %d: text changed to %q", width, got)
			}
		}
	}
}

func TestRenderBoxedSection_BorderIsStraight(t *testing.T) {
	box := RenderBoxedSection("结果", "中文内容"+strings.Repeat("宽a", 40)+"\n\tif x {\r\n\x1b[2Jplain\x1b[32mgreen", "1", false, 40)
	for line := range strings.SplitSeq(box, "\n") {
		if w := lipgloss.Width(line); w != 40 {
			t.Errorf("%d columns: %q", w, line)
		}
	}
	if strings.ContainsAny(box, "\t\r") || strings.Contains(box, "\x1b[2J") {
		t.Errorf("control characters reach the terminal: %q", box)
	}
}

func TestTruncateANSIRunes_CountsColumns(t *testing.T) {
	if got := TruncateANSIRunes(red+"中文中文"+reset, 5); got != red+"中文"+reset {
		t.Errorf("got %q", got)
	}
}

func TestFindInspectorMatchesByPos_IgnoresColor(t *testing.T) {
	content := "first\n" + red + "31 nee" + reset + "dle" + red + " x"
	got := FindInspectorMatchesByPos(content, "NEEDLE")
	if len(got) != 1 || got[0].LineIdx != 1 || content[got[0].ByteStart:got[0].ByteEnd] != "nee"+reset+"dle" {
		t.Fatalf("matches = %+v", got)
	}
	if n := len(FindInspectorMatchesByPos(content, "31")); n != 1 {
		t.Errorf("%d matches of 31, want only the one in the text", n)
	}
	out := ApplyWordLevelHighlight(red+"a needle b"+reset, FindInspectorMatchesByPos(red+"a needle b"+reset, "needle"), []int{0}, 0,
		lipgloss.NewStyle(), lipgloss.NewStyle())
	if want := red + "a needle" + red + " b" + reset; out != want {
		t.Errorf("the color after a match is lost: %q, want %q", out, want)
	}
}

func TestWrappedRow(t *testing.T) {
	content := strings.Repeat("中", 15) + "\n\n" + red + strings.Repeat("ab ", 10) + "NEEDLE" + reset
	for width := 3; width < 60; width++ {
		row := WrappedRow(content, FindInspectorMatchesByPos(content, "needle")[0], width)
		rows := strings.Split(StripANSI(WrapContent(content, width)), "\n")
		if !strings.Contains(rows[row], "N") {
			t.Errorf("width %d: row %d is %q", width, row, rows[row])
		}
	}
}

func TestComputeLineDiff_LongCommonParts(t *testing.T) {
	var base, cur []string
	for i := range 5000 {
		base = append(base, fmt.Sprint("line ", i))
	}
	cur = slices.Clone(base)
	cur[2500] = "changed"
	allocs := testing.AllocsPerRun(1, func() { ComputeLineDiff(base, cur) })
	if allocs > 50 {
		t.Errorf("%v allocations: the unchanged lines went through the table", allocs)
	}
	var changes []DiffLine
	for _, l := range ComputeLineDiff(base, cur) {
		if l.Kind != DiffEqual {
			changes = append(changes, l)
		}
	}
	if want := []DiffLine{{DiffDel, "line 2500"}, {DiffAdd, "changed"}}; !slices.Equal(changes, want) {
		t.Errorf("changes = %+v", changes)
	}
}
