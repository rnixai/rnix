package ui

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/rnixai/rnix/compose"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

func TestRenderProcessTable_WideCharacters(t *testing.T) {
	profile := defaultTestProfile()
	profile.Width = 130
	InitStyles(profile)
	now := time.Now()
	procs := []vfs.ProcInfo{
		{PID: 1, State: types.StateRunning, Skills: []string{"a"}, Intent: "MARK ascii", CreatedAt: now},
		{PID: 2, State: types.StateRunning, Skills: []string{"代码审查", "测试工程师"}, Intent: "MARK " + strings.Repeat("重构", 60), CreatedAt: now},
		{PID: 3, State: types.StateDead, Skills: []string{"审"}, ExitReason: "第一行\n第二行", Intent: "MARK one\ntwo", CreatedAt: now},
	}
	for _, verbose := range []bool{false, true} {
		r, buf := testRenderer(profile, ModeDefault)
		RenderProcessTable(r, procs, verbose, false)
		out := buf.String()
		if !utf8.ValidString(out) {
			t.Errorf("verbose=%v: a character was cut in half: %q", verbose, out)
		}
		column := -1
		rows := 0
		for line := range strings.SplitSeq(out, "\n") {
			before, _, ok := strings.Cut(line, "MARK")
			if !ok {
				continue
			}
			rows++
			if w := DisplayWidth(before); column < 0 {
				column = w
			} else if w != column {
				t.Errorf("verbose=%v: INTENT starts at column %d instead of %d: %q", verbose, w, column, line)
			}
			if w := DisplayWidth(line); !verbose && w > profile.Width {
				t.Errorf("row is %d columns wide on a screen of %d: %q", w, profile.Width, line)
			}
		}
		if rows != len(procs) || strings.Contains(out, "\ntwo") || strings.Contains(out, "\n第二行") {
			t.Errorf("verbose=%v: free text broke the rows:\n%s", verbose, out)
		}
		if verbose && !strings.Contains(out, strings.Repeat("重构", 60)) {
			t.Error("-v shortens the intent")
		}
	}
}

func TestProcElapsed(t *testing.T) {
	now := time.Now()
	start := now.Add(-time.Hour)
	at := func(m int) time.Time { return start.Add(time.Duration(m) * time.Minute) }
	for name, c := range map[string]struct {
		p    vfs.ProcInfo
		want time.Duration
	}{
		"running":           {vfs.ProcInfo{}, time.Hour},
		"resumed":           {vfs.ProcInfo{PausedTotal: 20 * time.Minute}, 40 * time.Minute},
		"paused":            {vfs.ProcInfo{IsPaused: true, PausedAt: at(10)}, 10 * time.Minute},
		"exited":            {vfs.ProcInfo{State: types.StateDead, DeadAt: at(30), PausedTotal: 5 * time.Minute}, 25 * time.Minute},
		"no exit time":      {vfs.ProcInfo{State: types.StateDead, LastHeartbeat: at(15)}, 15 * time.Minute},
		"invalid exit time": {vfs.ProcInfo{DeadAt: start.Add(-time.Second)}, time.Hour},
	} {
		c.p.CreatedAt = start
		if got := ProcElapsed(c.p, now); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

func TestRenderComposeSummary_ParallelAgentsAreNotAddedUp(t *testing.T) {
	InitStyles(defaultTestProfile())
	start := time.Now()
	results := []compose.ScheduleResult{
		{Name: "审查员", PID: 1, StartedAt: start, Duration: time.Minute},
		{Name: "b", PID: 2, StartedAt: start, Duration: time.Minute},
		{Name: "c", PID: 3, StartedAt: start.Add(time.Minute), Duration: 30 * time.Second},
	}
	r, buf := testRenderer(defaultTestProfile(), ModeDefault)
	RenderComposeSummary(r, results, nil)
	if out := buf.String(); !strings.Contains(out, "Duration: 90.0s") {
		t.Errorf("total time of 60s in parallel and 30s after it:\n%s", out)
	}
	r, buf = testRenderer(defaultTestProfile(), ModeDefault)
	RenderComposeSummaryJSON(r, results, nil)
	if out := buf.String(); !json.Valid(buf.Bytes()) || !strings.Contains(out, "90000") || strings.Contains(out, "150000") {
		t.Errorf("JSON: %s", out)
	}
}

func TestASCIIProfileOutputIsASCII(t *testing.T) {
	profile := defaultTestProfile()
	profile.IsUnicode = false
	InitStyles(profile)
	var out bytes.Buffer
	r := &Renderer{Profile: profile, Writer: &out}
	RenderError(r, "dev", "reason", "impact", "suggestion")
	RenderResult(r, "Result", "content")
	RenderComposeSummary(r, []compose.ScheduleResult{{Name: "a", PID: 1, Duration: time.Second}}, nil)
	RenderIntentNodeEvent(r, "start", "n1", "detail", 1, ModeDefault)
	RenderIntentNodeEvent(r, "failed", "n1", "detail", 1, ModeDefault)
	out.WriteString(FormatTraceLine(r, types.SyscallEvent{Syscall: "Open", Duration: 2 * time.Second, Args: map[string]any{"path": "/dev/llm/x"}}, false))
	out.WriteString(FormatTraceLine(r, types.SyscallEvent{Syscall: "Open", Duration: 5 * time.Microsecond}, false))
	for line := range strings.Lines(out.String()) {
		if strings.IndexFunc(line, func(r rune) bool { return r > 126 }) >= 0 {
			t.Errorf("%q", line)
		}
	}
}

func TestTraceArgsKeepsCharactersWhole(t *testing.T) {
	for i := range 4 {
		got := traceArgs(map[string]any{"s": strings.Repeat("x", i) + strings.Repeat("中", 60), "l": []string{strings.Repeat("y", i) + strings.Repeat("文", 60)}}, false)
		if !utf8.ValidString(got) {
			t.Errorf("offset %d: %q", i, got)
		}
	}
}
