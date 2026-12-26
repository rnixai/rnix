package compose

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/rnixai/rnix/agents"
	"github.com/rnixai/rnix/kernel"
)

func TestEngine_NodeWithSLAIsJudgedOnce(t *testing.T) {
	spec := &ComposeSpec{Version: "1.0", Intent: "x", Agents: map[string]*AgentSpec{
		"judged": {Intent: "a", SLA: &kernel.SLASpec{MaxTokens: 10}},
		"plain":  {Intent: "b"},
	}}
	loader := func(name string) (*agents.AgentInfo, error) {
		return &agents.AgentInfo{Manifest: agents.AgentManifest{Name: name}}, nil
	}
	for _, stores := range []bool{true, false} {
		mock := newMockKernelSpawner()
		var rep *kernel.ReputationStore
		if stores {
			rep = kernel.NewReputationStore(t.TempDir())
		}
		e, err := NewEngineWithReputation(spec, mock, loader, rep)
		if err != nil {
			t.Fatal(err)
		}
		if stores {
			e.SetSynergyMatrix(kernel.NewSynergyMatrix(t.TempDir()))
		}
		if _, err := e.Execute(context.Background()); err != nil {
			t.Fatal(err)
		}
		for _, s := range mock.spawned {
			// Without the stores nobody but the kernel can record the run.
			if want := stores && s.opts.ComposeNode == "judged"; s.opts.JudgedByCaller != want {
				t.Errorf("stores %v, node %s: JudgedByCaller = %v", stores, s.opts.ComposeNode, s.opts.JudgedByCaller)
			}
		}
	}
}

func TestEngine_ReportsNodesAsTheyEnd(t *testing.T) {
	spec := &ComposeSpec{Version: "1.0", Intent: "x", Agents: map[string]*AgentSpec{
		"fast":  {Intent: "a"},
		"slow":  {Intent: "b", DependsOn: map[string]string{"fast": "completed"}},
		"never": {Intent: "c", DependsOn: map[string]string{"slow": "completed"}},
	}}
	mock := newMockKernelSpawner()
	mock.results[2] = mockExecResult{exitCode: 1, reason: "boom", delay: 50 * time.Millisecond}
	e, err := NewEngine(spec, mock, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	e.SetOnNodeDone(func(r ScheduleResult) {
		mock.mu.Lock()
		defer mock.mu.Unlock()
		if r.Name == "fast" && len(mock.spawned) != 1 {
			t.Error("the first node was reported after the second had started")
		}
		got = append(got, r.Name+" "+r.Status())
	})
	_, _ = e.Execute(context.Background())
	if want := []string{"fast done", "slow failed", "never skipped"}; !slices.Equal(got, want) {
		t.Errorf("reported %q, want %q", got, want)
	}
}
