package compose

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rnixai/rnix/agents"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/kernel"
)

func parseSpec(t *testing.T, content string) *ComposeSpec {
	t.Helper()
	spec, err := ParseBytes([]byte("version: \"1.0\"\nintent: test\n" + content))
	if err != nil {
		t.Fatal(err)
	}
	return spec
}

func TestParse_BundledExamplesLoad(t *testing.T) {
	files, _ := filepath.Glob("testdata/*.yaml")
	if len(files) == 0 {
		t.Fatal("no examples found")
	}
	for _, f := range files {
		if _, err := ParseFile(f); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}

func TestParse_RejectsWhatWouldBeIgnored(t *testing.T) {
	for name, tc := range map[string]struct{ content, want string }{
		"misspelled agent field": {"agents:\n  a: {intent: x, depend_on: {b: completed}}\n", "depend_on"},
		"misspelled top field":   {"token_buget: 5\nagents:\n  a: {intent: x}\n", "token_buget"},
		"misspelled sla field":   {"agents:\n  a: {intent: x, sla: {max_token: 5}}\n", "max_token"},
		"former budget field":    {"agents:\n  a: {intent: x, context_budget: 5}\n", "use max_tokens"},
		"agent without content":  {"agents:\n  a:\n", "must have an intent"},
		"negative timeout":       {"agents:\n  a: {intent: x, timeout_ms: -1}\n", "timeout_ms"},
		"huge timeout":           {"agents:\n  a: {intent: x, timeout_ms: 9223372036854775807}\n", "timeout_ms"},
		"negative parallelism":   {"max_parallel: -1\nagents:\n  a: {intent: x}\n", "max_parallel"},
	} {
		_, err := ParseBytes([]byte("version: \"1.0\"\nintent: test\n" + tc.content))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want it to mention %q", name, err, tc.want)
		}
	}
}

func TestParse_ExtensionFieldsAndMergeKeys(t *testing.T) {
	spec := parseSpec(t, `x-base: &base
  provider: p
  timeout_ms: 5
agents:
  a:
    <<: *base
    intent: x
    x-note: hello
`)
	if a := spec.Agents["a"]; a.Provider != "p" || a.TimeoutMs != 5 || a.Intent != "x" {
		t.Errorf("agent = %+v", a)
	}
}

// gateSpawner ends a process only when told to.
type gateSpawner struct {
	*mockKernelSpawner
	mu      sync.Mutex
	pids    map[string]types.PID
	ends    map[types.PID]chan ComposeExitStatus
	killed  []types.PID
	started chan string
}

func newGateSpawner() *gateSpawner {
	return &gateSpawner{
		mockKernelSpawner: newMockKernelSpawner(),
		pids:              make(map[string]types.PID),
		ends:              make(map[types.PID]chan ComposeExitStatus),
		started:           make(chan string, 16),
	}
}

func (g *gateSpawner) Spawn(intent string, agent *agents.AgentInfo, opts ComposeSpawnOpts) (types.PID, error) {
	pid, err := g.mockKernelSpawner.Spawn(intent, agent, opts)
	g.mu.Lock()
	g.pids[opts.ComposeNode] = pid
	g.ends[pid] = make(chan ComposeExitStatus, 1)
	g.mu.Unlock()
	g.started <- opts.ComposeNode
	return pid, err
}

func (g *gateSpawner) Wait(pid types.PID) (ComposeExitStatus, error) {
	g.mu.Lock()
	ch := g.ends[pid]
	g.mu.Unlock()
	return <-ch, nil
}

func (g *gateSpawner) end(node string, code int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.ends[g.pids[node]] <- ComposeExitStatus{Code: code}
}

func (g *gateSpawner) Kill(pid types.PID) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.killed = append(g.killed, pid)
	g.ends[pid] <- ComposeExitStatus{Code: 1, Reason: "killed"}
	return nil
}

func (g *gateSpawner) nextStarted(t *testing.T) string {
	t.Helper()
	select {
	case name := <-g.started:
		return name
	case <-time.After(5 * time.Second):
		t.Fatal("no further node was started")
		return ""
	}
}

func run(t *testing.T, e *Engine) <-chan []ScheduleResult {
	out := make(chan []ScheduleResult, 1)
	go func() {
		results, err := e.Execute(context.Background())
		if err != nil {
			t.Errorf("Execute: %v", err)
		}
		out <- results
	}()
	return out
}

// A node waits for what it depends on, not for unrelated slow nodes.
func TestExecute_StartsWhenDependenciesAreDone(t *testing.T) {
	spec := parseSpec(t, `agents:
  fast: {intent: x}
  slow: {intent: x}
  after-fast: {intent: x, depends_on: {fast: completed}}
`)
	g := newGateSpawner()
	e, err := NewEngine(spec, g, nil)
	if err != nil {
		t.Fatal(err)
	}
	out := run(t, e)
	first := []string{g.nextStarted(t), g.nextStarted(t)}
	slices.Sort(first)
	if !slices.Equal(first, []string{"fast", "slow"}) {
		t.Fatalf("started first: %v", first)
	}
	g.end("fast", 0)
	if name := g.nextStarted(t); name != "after-fast" {
		t.Fatalf("started %s", name)
	}
	g.end("after-fast", 0)
	g.end("slow", 0)
	var names []string
	for _, r := range <-out {
		names = append(names, r.Name)
	}
	if !slices.Equal(names, []string{"fast", "slow", "after-fast"}) {
		t.Errorf("results = %v, want topological order", names)
	}
}

func TestExecute_MaxParallel(t *testing.T) {
	spec := parseSpec(t, "max_parallel: 1\nagents:\n  a: {intent: x}\n  b: {intent: x}\n")
	g := newGateSpawner()
	e, err := NewEngine(spec, g, nil)
	if err != nil {
		t.Fatal(err)
	}
	out := run(t, e)
	first := g.nextStarted(t)
	select {
	case name := <-g.started:
		t.Fatalf("%s was started next to %s", name, first)
	case <-time.After(50 * time.Millisecond):
	}
	g.end(first, 0)
	g.end(g.nextStarted(t), 0)
	if results := <-out; len(results) != 2 {
		t.Errorf("results = %+v", results)
	}
}

func TestExecute_TimeoutStopsNode(t *testing.T) {
	spec := parseSpec(t, `agents:
  a: {intent: x, timeout_ms: 20}
  b: {intent: x, depends_on: {a: completed}}
`)
	g := newGateSpawner()
	e, err := NewEngine(spec, g, nil)
	if err != nil {
		t.Fatal(err)
	}
	results := <-run(t, e)
	if len(g.killed) != 1 {
		t.Errorf("killed %v, want the node", g.killed)
	}
	if a := results[0]; !errors.Is(a.Err, ErrTimeout) || a.Status() != StatusFailed || a.ExitCode == 0 {
		t.Errorf("a = %+v", a)
	}
	if b := results[1]; b.Status() != StatusSkipped || !strings.Contains(b.Err.Error(), "a") {
		t.Errorf("b = %+v", b)
	}
}

func TestExecute_PassesSkills(t *testing.T) {
	g := newMockKernelSpawner()
	e, err := NewEngine(parseSpec(t, "agents:\n  a: {intent: x, skills: [s1, s2]}\n"), g, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Execute(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := g.spawned[0].opts.Skills; !slices.Equal(got, []string{"s1", "s2"}) {
		t.Errorf("skills = %v", got)
	}
}

// The next choice between candidates depends on what is recorded, so it has to
// be recorded for the agent that ran, and a failed run must not count as good.
func TestExecute_ReputationOfCandidates(t *testing.T) {
	spec := parseSpec(t, "agents:\n  node: {intent: x, candidates: [one, two], sla: {max_tokens: 1000}}\n")
	store := kernel.NewReputationStore(t.TempDir())
	m := newMockKernelSpawner()
	m.results[1] = mockExecResult{exitCode: 1}
	for range 2 {
		e, err := NewEngineWithReputation(spec, m, mockAgentLoader, store)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.Execute(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if first, second := m.spawned[0].agent.Manifest.Name, m.spawned[1].agent.Manifest.Name; first != "one" || second != "two" {
		t.Errorf("ran %s, then %s; want the failed candidate to lose", first, second)
	}
	if h, _ := store.GetHistory("one"); len(h) != 1 || h[0].SLAResult.Passed {
		t.Errorf("history of one = %+v", h)
	}
}
