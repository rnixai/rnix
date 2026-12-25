package shell

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// intentSpawner answers by intent: "bad" fails. Safe for parallel blocks.
type intentSpawner struct{ calls chan string }

func (s intentSpawner) SpawnAndWait(_ context.Context, req SpawnRequest) (string, int, int, error) {
	s.calls <- req.Intent
	if strings.HasPrefix(req.Intent, "bad") {
		return "", 3, 0, nil
	}
	return "out of " + req.Intent, 0, 0, nil
}
func (intentSpawner) Wait(context.Context, int) (int, error) { return 0, nil }

type mapReader map[string]string

func (m mapReader) ReadFile(path string) (string, error) {
	content, ok := m[filepath.Base(path)]
	if !ok {
		return "", fmt.Errorf("no file %q", path)
	}
	return content, nil
}

func runShell(t *testing.T, script string, files map[string]string) (*ScriptResult, []string) {
	t.Helper()
	parsed, err := ParseScript(script)
	if err != nil {
		t.Fatalf("parse %q: %v", script, err)
	}
	s := intentSpawner{calls: make(chan string, 50)}
	res, err := NewScriptExecutorWithReader(s, NewEnvironment(), mapReader(files)).Execute(context.Background(), parsed)
	if err != nil {
		t.Fatalf("run %q: %v", script, err)
	}
	close(s.calls)
	var calls []string
	for c := range s.calls {
		calls = append(calls, c)
	}
	return res, calls
}

func TestScript_FailureInBlockEndsScript(t *testing.T) {
	for name, script := range map[string]string{
		"for":      "for x in [1, 2]\nspawn \"bad\"\nend\nspawn \"next\"",
		"while":    "export GO=1\nwhile $GO == 1\nspawn \"bad\"\nend\nspawn \"next\"",
		"function": "fn f()\nspawn \"bad\"\nend\nf()\nspawn \"next\"",
		"source":   "source \"lib.ash\"\nspawn \"next\"",
		"nested":   "for x in [1, 2]\nif $x == 1\nspawn \"bad\"\nend\nend\nspawn \"next\"",
	} {
		res, calls := runShell(t, script, map[string]string{"lib.ash": "spawn \"bad\""})
		if res.LastExitCode != 3 || !slices.Equal(calls, []string{"bad"}) {
			t.Errorf("%s: exit code %d, ran %q; want 3 and nothing after the failure", name, res.LastExitCode, calls)
		}
	}
}

func TestScript_ParallelFailure(t *testing.T) {
	res, calls := runShell(t, "parallel\nspawn \"bad\"\nspawn \"good\"\nend\nfor x in [1, 2]\nspawn \"next\"\nend", nil)
	if res.LastExitCode != 3 {
		t.Errorf("exit code %d, want that of the failed task", res.LastExitCode)
	}
	if len(calls) != 4 {
		t.Errorf("ran %q; the script goes on after a parallel block", calls)
	}
	res, _ = runShell(t, "parallel\nr = spawn \"bad\"\nspawn \"good\"\nend", nil)
	if res.LastExitCode != 0 {
		t.Errorf("exit code %d for a failure the script handles through its variable", res.LastExitCode)
	}
}

func TestScript_ConditionRightHandSide(t *testing.T) {
	for cond, want := range map[string]bool{
		`$A == "two words"`:          true,
		`$A == 'two words'`:          true,
		`$A != "two words"`:          false,
		`$A == $B`:                   true,
		`$A == "${B}"`:               true,
		`$A == '$B'`:                 false,
		`$E == ""`:                   true,
		`$r.result == $q.result`:     true,
		`$r.exitcode == $q.exitcode`: true,
		`$r.result == "out of good"`: true,
		`$ONE == 1`:                  true,
	} {
		_, calls := runShell(t, "export A=\"two words\"\nexport B=\"two words\"\nexport ONE=1\nexport E=\"\"\n"+
			"r = spawn \"good\"\nq = spawn \"good\"\nif "+cond+"\nspawn \"yes\"\nend", nil)
		if got := slices.Contains(calls, "yes"); got != want {
			t.Errorf("%s: %v, want %v", cond, got, want)
		}
	}
	for _, cond := range []string{`$A == two words`, `$A == "open`, `$A == "a" b`} {
		if _, err := ParseScript("if " + cond + "\nspawn \"x\"\nend"); err == nil {
			t.Errorf("%s: parsed", cond)
		}
	}
}
