package compose

import (
	"context"
	"slices"
	"testing"
)

func TestCompose_ToolsPerAgentAndDefault(t *testing.T) {
	spec, err := ParseBytes([]byte(`
version: "1.0"
intent: "x"
tools: [Read]
agents:
  own:
    intent: "own list"
    tools: [Bash, Grep]
  default:
    intent: "default list"
`))
	if err != nil {
		t.Fatal(err)
	}
	ks := newMockKernelSpawner()
	engine, err := NewEngine(spec, ks, mockAgentLoader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Execute(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{"own": {"Bash", "Grep"}, "default": {"Read"}}
	for _, s := range ks.spawned {
		if !slices.Equal(s.opts.Tools, want[s.opts.ComposeNode]) {
			t.Errorf("%s: tools = %v, want %v", s.opts.ComposeNode, s.opts.Tools, want[s.opts.ComposeNode])
		}
	}
	for _, doc := range []string{"tools: []\nagents: {a: {intent: x}}", "agents: {a: {intent: x, tools: []}}"} {
		if _, err := ParseBytes([]byte("version: \"1.0\"\nintent: x\n" + doc)); err == nil {
			t.Errorf("empty tools list accepted: %s", doc)
		}
	}
}
