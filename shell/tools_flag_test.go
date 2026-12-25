package shell

import (
	"context"
	"slices"
	"strings"
	"testing"
)

type toolsSpawner struct {
	calls map[string][]string // by intent
}

func (s *toolsSpawner) SpawnAndWait(_ context.Context, req SpawnRequest) (string, int, int, error) {
	intent := req.Intent[strings.LastIndex(req.Intent, "\n")+1:]
	s.calls[intent] = req.Tools
	if strings.HasPrefix(intent, "fail") {
		return "", 1, 0, nil
	}
	return "ok", 0, 0, nil
}

func (s *toolsSpawner) Wait(context.Context, int) (int, error) { return 0, nil }

func TestToolsFlag_ReachesEverySpawn(t *testing.T) {
	script, err := ParseScript(`export t=Read,Grep
spawn "a" --tools=$t
spawn "p1" --tools=Read | spawn "p2" --tools=Grep,Glob
fail_out = spawn "fail1" --tools=Read on-error spawn "handler" --tools=Bash
parallel
  spawn "q" --tools=$t
end
spawn "free"
`)
	if err != nil {
		t.Fatal(err)
	}
	s := &toolsSpawner{calls: map[string][]string{}}
	if _, err := NewScriptExecutor(s, NewEnvironment()).Execute(context.Background(), script); err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"a": {"Read", "Grep"}, "p1": {"Read"}, "p2": {"Grep", "Glob"}, "fail1": {"Read"},
		"handler": {"Bash"}, "q": {"Read", "Grep"}, "free": nil,
	}
	for intent, tools := range want {
		got, ok := s.calls[intent]
		if !ok || !slices.Equal(got, tools) {
			t.Errorf("%s: tools = %v (spawned: %v), want %v", intent, got, ok, tools)
		}
	}
}

// A list that turns out empty must not become "no limit".
func TestToolsFlag_EmptyIsAnError(t *testing.T) {
	if _, err := ParsePipeline(`spawn "a" --tools=`); err == nil {
		t.Error("--tools= was accepted")
	}
	for _, line := range []string{`spawn "a" --tools=$t`, `spawn "a" --tools=$t | spawn "b"`} {
		script, err := ParseScript("export t=\"\"\n" + line)
		if err != nil {
			t.Fatal(err)
		}
		s := &toolsSpawner{calls: map[string][]string{}}
		if _, err := NewScriptExecutor(s, NewEnvironment()).Execute(context.Background(), script); err == nil {
			t.Errorf("%s ran without a limit: %v", line, s.calls)
		}
	}
}
