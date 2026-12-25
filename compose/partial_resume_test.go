package compose

import (
	"context"
	"strings"
	"testing"

	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/internal/xsync"
)

// Resuming one of two branches must not run the node that joins them as if the
// other branch had succeeded, nor nodes that do not depend on the resumed one.
func TestExecuteFromNode_MissingOtherBranch(t *testing.T) {
	spec := &ComposeSpec{Version: "1.0", Intent: "x", Agents: map[string]*AgentSpec{
		"a": {Intent: "a"}, "b": {Intent: "b"},
		"c": {Intent: "c", DependsOn: map[string]string{"a": "completed", "b": "completed"}},
		"d": {Intent: "d", DependsOn: map[string]string{"b": "completed"}},
	}}
	ks := newMockKernelSpawnerWithSeeder()
	e, err := NewEngine(spec, ks, nil)
	if err != nil {
		t.Fatal(err)
	}
	results, _ := e.ExecuteFromNode(context.Background(), "a", HistoricalNodeResult{PID: 100, Output: "A"}, nil)
	var joined error
	for _, r := range results {
		switch r.Name {
		case "c":
			joined = r.Err
		case "d":
			t.Error("d ran although it does not depend on a")
		}
	}
	if joined == nil || !strings.Contains(joined.Error(), `"b"`) {
		t.Errorf("c: err = %v, want one that names b", joined)
	}
}

func TestBuildUpstreamPrompt_LimitsOutput(t *testing.T) {
	spec := newLinearSpec_ABC()
	ks := newMockKernelSpawnerWithSeeder()
	e, err := NewEngine(spec, ks, nil)
	if err != nil {
		t.Fatal(err)
	}
	ks.SeedHistorical(7, strings.Repeat("语", maxUpstreamRunes+5), 0, "")
	pids := xsync.NewSyncMap[string, types.PID]()
	pids.Store("node-A", 7)
	got := e.buildUpstreamPrompt("node-B", pids)
	if n := strings.Count(got, "语"); n != maxUpstreamRunes || !strings.Contains(got, "truncated") {
		t.Errorf("prompt holds %d characters of the output", n)
	}
}
