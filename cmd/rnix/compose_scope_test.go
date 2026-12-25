package main

import (
	"testing"
	"time"

	"github.com/rnixai/rnix/compose"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/kernel"
	"github.com/rnixai/rnix/vfs"
)

func TestComposeScope_Owns(t *testing.T) {
	s := composeScope{file: "/p/a.yaml", projectDir: "/p"}
	for name, tc := range map[string]struct {
		p    vfs.ProcInfo
		want bool
	}{
		"same file":             {vfs.ProcInfo{ComposeNode: "n", ComposeFile: "/p/a.yaml", ProjectDir: "/p"}, true},
		"other file in project": {vfs.ProcInfo{ComposeNode: "n", ComposeFile: "/p/b.yaml", ProjectDir: "/p"}, false},
		"old process":           {vfs.ProcInfo{ComposeNode: "n", ProjectDir: "/p"}, true},
		"old, other project":    {vfs.ProcInfo{ComposeNode: "n", ProjectDir: "/q"}, false},
		"not compose":           {vfs.ProcInfo{ProjectDir: "/p"}, false},
	} {
		if got := s.owns(tc.p); got != tc.want {
			t.Errorf("%s: owns = %v, want %v", name, got, tc.want)
		}
	}
}

func TestComposeProcSucceeded(t *testing.T) {
	for name, tc := range map[string]struct {
		p    vfs.ProcInfo
		want bool
	}{
		"completed":       {vfs.ProcInfo{State: types.StateDead, ExitReason: "completed", ExitCodeSet: true}, true},
		"failed":          {vfs.ProcInfo{State: types.StateDead, ExitReason: "killed", ExitCode: 1, ExitCodeSet: true}, false},
		"daemon crashed":  {vfs.ProcInfo{State: types.StateDead, ExitReason: "interrupted"}, false},
		"still suspended": {vfs.ProcInfo{State: types.StateSuspended, ExitCodeSet: true}, false},
	} {
		if got := composeProcSucceeded(tc.p); got != tc.want {
			t.Errorf("%s: succeeded = %v, want %v", name, got, tc.want)
		}
	}
}

// `compose down` must also stop suspended nodes, and must not go by the intent.
func TestMatchComposeProcesses_SuspendedAndSameIntent(t *testing.T) {
	spec := &compose.ComposeSpec{Agents: map[string]*compose.AgentSpec{"a": {Intent: "work"}}}
	running, completed := matchComposeProcesses([]vfs.ProcInfo{
		{PID: 1, State: types.StateSuspended, ComposeNode: "a", Intent: "work"},
		{PID: 2, State: types.StateRunning, Intent: "work"},
	}, spec)
	if len(running) != 1 || running[0].PID != 1 || len(completed) != 0 {
		t.Errorf("running = %+v, completed = %+v, want only PID 1 running", running, completed)
	}
}

func TestBuildHistoricalUpstream_OtherBranch(t *testing.T) {
	spec := &compose.ComposeSpec{Agents: map[string]*compose.AgentSpec{
		"a": {Intent: "a"}, "b": {Intent: "b"},
		"c": {Intent: "c", DependsOn: map[string]string{"a": "completed", "b": "completed"}},
	}}
	procs := []vfs.ProcInfo{{ComposeNode: "b", State: types.StateDead, ExitReason: "completed", ExitCodeSet: true, Result: "B"}}
	got, err := buildHistoricalUpstream(spec, procs, "a")
	if err != nil || got["b"].Output != "B" {
		t.Errorf("upstream = %+v, %v; want the result of b, which c needs too", got, err)
	}
	if got, err = buildHistoricalUpstream(spec, nil, "a"); err != nil || len(got) != 0 {
		t.Errorf("upstream = %+v, %v; a missing other branch must not block the resume", got, err)
	}
}

func TestParseIntentLimits(t *testing.T) {
	got, warnings := parseIntentLimits(map[string]any{"timeout": "2h", "max_steps": 0, "max_tokens": 7, "history_max": 0, "max_attempts": 1})
	if want := (intentLimits{Timeout: 2 * time.Hour, MaxTokens: 7, MaxAttempts: 1}); got != want || len(warnings) != 0 {
		t.Errorf("limits = %+v, warnings %v, want %+v", got, warnings, want)
	}
	got, warnings = parseIntentLimits(map[string]any{"timeout": 5, "max_steps": -1, "max_tokens": "x", "history_max": -1, "max_attempts": 0})
	if got != defaultIntentLimits() || len(warnings) != 5 {
		t.Errorf("limits = %+v, warnings %v, want the defaults and 5 warnings", got, warnings)
	}
}

func TestExitIsPermanent(t *testing.T) {
	for name, tc := range map[string]struct {
		es   kernel.ExitStatus
		want bool
	}{
		"steps":     {kernel.ExitStatus{Code: 1, Reason: "max steps exceeded"}, true},
		"suspended": {kernel.ExitStatus{Code: kernel.ExitSuspended, Reason: "budget_exhausted"}, true},
		"context":   {kernel.ExitStatus{Code: kernel.ExitContextFull}, true},
		"error":     {kernel.ExitStatus{Code: 1, Reason: "llm error"}, false},
	} {
		if got := exitIsPermanent(tc.es); got != tc.want {
			t.Errorf("%s: permanent = %v, want %v", name, got, tc.want)
		}
	}
}
