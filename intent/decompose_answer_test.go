package intent

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// scriptedLLM answers each call with the next reply and records the prompts.
type scriptedLLM struct {
	replies []string
	err     error
	prompts []string
}

func (s *scriptedLLM) Call(_ context.Context, prompt, _, _ string) (string, error) {
	s.prompts = append(s.prompts, prompt)
	if s.err != nil {
		return "", s.err
	}
	return s.replies[min(len(s.prompts), len(s.replies))-1], nil
}

func TestDecompose_AnswerWithTextAround(t *testing.T) {
	const list = "[\n {\"id\": \"a\", \"intent\": \"x [1]\", \"depends_on\": []},\n {\"id\": \"b\", \"intent\": \"y\", \"depends_on\": [\"a\"]}\n]"
	for name, reply := range map[string]string{
		"fence":        "```json\n" + list + "\n```",
		"text":         "Here is the plan [draft]:\n\n" + list + "\n\nLet me know [if] it fits.",
		"empty before": "Existing: []\n" + list,
		"object":       "{\"tasks\": " + list + "}",
	} {
		t.Run(name, func(t *testing.T) {
			llm := &scriptedLLM{replies: []string{reply}}
			tree, err := NewDecomposer(llm).Decompose(context.Background(), "go", "", "")
			if err != nil {
				t.Fatal(err)
			}
			if len(tree.Nodes) != 2 || tree.Nodes["b"].DependsOn[0] != "a" || len(llm.prompts) != 1 {
				t.Errorf("nodes = %v after %d calls", tree.Nodes, len(llm.prompts))
			}
		})
	}
}

func TestDecompose_BadAnswerIsSentBackOnce(t *testing.T) {
	const good = `[{"id":"a","intent":"x","depends_on":[]}]`
	for name, tc := range map[string]struct{ bad, reason string }{
		"duplicate id": {`[{"id":"a","intent":"x"},{"id":"a","intent":"y"}]`, "more than once"},
		"no id":        {`[{"id":" ","intent":"x"}]`, "has no id"},
		"no intent":    {`[{"id":"a","intent":""}]`, "has no intent"},
		"unknown dep":  {`[{"id":"a","intent":"x","depends_on":["zz"]}]`, "zz"},
		"cut off":      {`[{"id":"a","intent":"x","depends_on":[]},{"id":"b"`, "invalid JSON"},
		"no array":     {"I cannot do that.", "no JSON array"},
		"empty":        {"[]", "empty task list"},
		"cyclic":       {`[{"id":"a","intent":"x","depends_on":["a"]}]`, "a"},
	} {
		t.Run(name, func(t *testing.T) {
			llm := &scriptedLLM{replies: []string{tc.bad, good}}
			tree, err := NewDecomposer(llm).Decompose(context.Background(), "go", "", "")
			if err != nil {
				t.Fatal(err)
			}
			if len(tree.Nodes) != 1 || len(llm.prompts) != 2 {
				t.Fatalf("nodes = %v after %d calls", tree.Nodes, len(llm.prompts))
			}
			if !strings.HasPrefix(llm.prompts[1], llm.prompts[0]) || !strings.Contains(llm.prompts[1][len(llm.prompts[0]):], tc.reason) {
				t.Errorf("second prompt does not give the reason %q: %s", tc.reason, llm.prompts[1][len(llm.prompts[0]):])
			}

			llm = &scriptedLLM{replies: []string{tc.bad}}
			if _, err := NewDecomposer(llm).Decompose(context.Background(), "go", "", ""); err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Errorf("err = %v, want %q", err, tc.reason)
			}
			if len(llm.prompts) != 2 {
				t.Errorf("asked %d times, want 2", len(llm.prompts))
			}
		})
	}
}

func TestDecompose_FailedCallIsNotRepeated(t *testing.T) {
	llm := &scriptedLLM{err: errors.New("no quota")}
	if _, err := NewDecomposer(llm).Decompose(context.Background(), "go", "", ""); !errors.Is(err, llm.err) {
		t.Errorf("err = %v", err)
	}
	if len(llm.prompts) != 1 {
		t.Errorf("asked %d times, want 1", len(llm.prompts))
	}
}

// The provider of the tree is used when the update names none, and an update that
// names an agent changes the node.
func TestApplyIncremental_ProviderAndAgent(t *testing.T) {
	ctx := context.Background()
	llm := &scriptedLLM{replies: []string{
		`[{"id":"a","intent":"x"},{"id":"b","intent":"y"}]`,
		"```json\n" + `[{"id":"a","intent":"x2","agent":"dev"},{"id":"b","intent":"y"},{"id":"c","intent":"z","depends_on":["b"]}]` + "\n```",
	}}
	m := NewManager(NewDecomposer(llm), newMockIntentSpawner(), DefaultReconcilerConfig())
	tree, err := m.Apply(ctx, ApplyRequest{Intent: "go", Provider: "p1"})
	if err != nil {
		t.Fatal(err)
	}
	tree, _, err = m.ApplyIncremental(ctx, tree.ID, "more", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := tree.Nodes["c"].Provider; got != "p1" {
		t.Errorf("new node: provider = %q, want p1", got)
	}
	if a := tree.Nodes["a"]; a.Agent != "dev" || a.Provider != "p1" {
		t.Errorf("changed node: agent = %q, provider = %q", a.Agent, a.Provider)
	}

	llm.replies = append(llm.replies, `[{"id":"a","intent":"x3"},{"id":"b","intent":"y"},{"id":"d","intent":"w"}]`)
	tree, _, err = m.ApplyIncremental(ctx, tree.ID, "more", "", "p2")
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"a": "p2", "b": "p1", "c": "p1", "d": "p2"} {
		if got := tree.Nodes[id].Provider; got != want {
			t.Errorf("node %s: provider = %q, want %q", id, got, want)
		}
	}
	if a := tree.Nodes["a"]; a.Agent != "dev" {
		t.Errorf("agent = %q, want the one set before", a.Agent)
	}
}
