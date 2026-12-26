package shell

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func runScript(t *testing.T, src string, s KernelSpawner) (*ScriptResult, error) {
	t.Helper()
	script, err := ParseScript(src)
	if err != nil {
		t.Fatalf("ParseScript: %v", err)
	}
	return NewScriptExecutor(s, NewEnvironment()).Execute(context.Background(), script)
}

func intents(calls []mockCall) (out []string) {
	for _, c := range calls {
		out = append(out, c.intent)
	}
	return out
}

func TestForList_Items(t *testing.T) {
	for list, want := range map[string][]string{
		`["a.go", "b,c"]`:     {"a.go", "b,c"},
		`['x' , y z, "", $V]`: {"x", "y z", "", "v"},
		`[it's, b,]`:          {"it's", "b"},
		`"a b" c`:             {"a b", "c"},
		`a b`:                 {"a", "b"},
	} {
		s := &concurrentMockSpawner{}
		if _, err := runScript(t, "export V=v\nfor x in "+list+"\nspawn \"<$x>\"\nend", s); err != nil {
			t.Errorf("%s: %v", list, err)
			continue
		}
		var got []string
		for _, in := range intents(s.calls) {
			got = append(got, strings.Trim(in, "<>"))
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: items %q, want %q", list, got, want)
		}
	}
	for _, bad := range []string{`["a, b]`, `["a"b]`, `["a" b]`, `"a"b`, `[ , ]`} {
		if _, err := ParseScript("for x in " + bad + "\nspawn \"$x\"\nend"); err == nil {
			t.Errorf("for x in %s: no error", bad)
		}
	}
}

func TestEmptyStringArguments(t *testing.T) {
	s := &concurrentMockSpawner{}
	if _, err := runScript(t, "fn f(a, b)\nspawn \"[$a|$b]\"\nend\nf(\"\", \"x\")\nf(\"y\", '')\narr = [\"\", \"z\"]\nn = len(arr)\nspawn \"$n\"", s); err != nil {
		t.Fatal(err)
	}
	if got := intents(s.calls); !slices.Equal(got, []string{"[|x]", "[y|]", "2"}) {
		t.Errorf("intents = %q", got)
	}
}

func TestQuotedFlagValue(t *testing.T) {
	p, err := ParsePipeline(`spawn "a" --agent="code analyst" --model='m|1' | spawn --agent="x" "b"`)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := p.Commands[0], p.Commands[1]; a.Agent != "code analyst" || a.Model != "m|1" || a.Intent != "a" || b.Agent != "x" || b.Intent != "b" {
		t.Errorf("commands = %+v", p.Commands)
	}
	for _, bad := range []string{`spawn "a" --agent="x`, `spawn "a" --agent="x"y`} {
		if _, err := ParsePipeline(bad); err == nil {
			t.Errorf("%s: no error", bad)
		}
	}
}

func TestSpawnResultInBraces(t *testing.T) {
	s := &mockSpawner{results: []mockResult{{result: "out", exitCode: 3}, {}, {}}}
	if _, err := runScript(t, "r = spawn \"a\"\nspawn \"code ${r.exitcode}, got ${r.result}\"\nif ${r.exitcode} == 3\nspawn \"yes\"\nend", s); err != nil {
		t.Fatal(err)
	}
	if got := intents(s.calls); !slices.Equal(got, []string{"a", "code 3, got out", "yes"}) {
		t.Errorf("intents = %q", got)
	}
	s = &mockSpawner{results: []mockResult{{}}}
	if _, err := runScript(t, "r = spawn \"a\"\nspawn \"${r.nothing}\"", s); err == nil {
		t.Error("unknown property: no error")
	}
}

func TestParallel_PipelineOnError(t *testing.T) {
	s := &concurrentMockSpawner{results: map[string]mockResult{
		"a":   {exitCode: 1, tokens: 5},
		"fix": {result: "fixed\nlast", tokens: 7},
	}}
	res, err := runScript(t, "parallel\nspawn \"a\" | spawn \"b\" on-error spawn \"fix\" --result-last-line\nend", s)
	if err != nil {
		t.Fatal(err)
	}
	if got := intents(s.calls); !slices.Equal(got, []string{"a", "fix"}) {
		t.Errorf("intents = %q", got)
	}
	if res.LastExitCode != 0 || res.LastResult != "last" || res.TotalTokens != 12 {
		t.Errorf("result = %+v", res)
	}
}

func TestExpandDefined(t *testing.T) {
	env := NewEnvironment()
	env.Set("HOME", "/h")
	for in, want := range map[string]string{
		"fix $foo in $HOME":        "fix $foo in /h",
		"${bar} ${HOME} ${a.b} $5": "${bar} /h ${a.b} $5",
		`\$HOME`:                   "$HOME",
	} {
		if got := env.ExpandDefined(in); got != want {
			t.Errorf("ExpandDefined(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLooksLikeScript(t *testing.T) {
	for _, s := range []string{
		"spawn \"a\"\nspawn \"b\"",
		"#!/usr/bin/env rnix\n# c\nr = spawn 'a'\n",
		"spawn \"a\"\nspwan \"b\"",                // a typo is reported, not sent to an agent
		"for x in [a, b]\nspawn \"$x\"",           // missing end
		"attempts = 0\nwhile $attempts != 3\nend", // unsupported assignment
		"spawn \"a\" on-error spawn \"b\"\n",
		"source ./lib.ash\nf(1)",
		"export A=1\n",
	} {
		if !LooksLikeScript(s) {
			t.Errorf("not taken for a script: %q", s)
		}
	}
	for _, s := range []string{
		"Fix the login bug.\nAlso update the docs.",
		"# Title\n# Another",
		"# Bug\nIt fails:\nspawn \"x\"\n",
		"Fix this script:\nspawn \"a\"\nend",
		"if the tests fail, fix them\nthen commit",
		"export the data to CSV\nand mail it",
		"source code cleanup\n",
		"timeout = 5 is wrong\nuse 10",
		"for each file in src\nadd a header",
		"wait for the build\nthen deploy",
		"1. on-error handling\n2. docs",
	} {
		if LooksLikeScript(s) {
			t.Errorf("taken for a script: %q", s)
		}
	}
}
