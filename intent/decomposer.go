package intent

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// LLMCaller abstracts LLM invocation for intent decomposition.
type LLMCaller interface {
	Call(ctx context.Context, prompt string, model string, provider string) (string, error)
}

// Decomposer breaks a high-level intent into sub-intents using an LLM.
type Decomposer struct {
	llmDriver         LLMCaller
	decomposePrompt   string
	incrementalPrompt string
}

// NewDecomposer creates a Decomposer with the given LLM caller.
// Prompt templates are loaded from embedded files.
func NewDecomposer(caller LLMCaller) *Decomposer {
	return &Decomposer{
		llmDriver:         caller,
		decomposePrompt:   loadPrompt("decompose"),
		incrementalPrompt: loadPrompt("incremental_decompose"),
	}
}

type llmDecomposeNode struct {
	ID        string   `json:"id"`
	Intent    string   `json:"intent"`
	Agent     string   `json:"agent,omitempty"`
	DependsOn []string `json:"depends_on"`
}

// Decompose calls the LLM to break an intent into an IntentTree.
func (d *Decomposer) Decompose(ctx context.Context, intent string, model string, provider string) (*IntentTree, error) {
	tree := &IntentTree{RootIntent: intent, State: IntentAwaitConfirm, CreatedAt: time.Now()}

	_, err := d.requestNodes(ctx, fmt.Sprintf(d.decomposePrompt, intent), model, provider, func(nodes []*IntentNode) error {
		tree.Nodes = make(map[string]*IntentNode, len(nodes))
		for _, n := range nodes {
			tree.Nodes[n.ID] = n
		}
		_, err := BuildIntentDAG(tree)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("decompose: %w", err)
	}

	tree.InitDesired()

	return tree, nil
}

// requestNodes asks the LLM for a task list and checks it, together with check.
// An unusable answer is sent back once with the reason; a failed call is not
// repeated here.
func (d *Decomposer) requestNodes(ctx context.Context, prompt, model, provider string, check func([]*IntentNode) error) ([]*IntentNode, error) {
	request := prompt
	for attempt := 1; ; attempt++ {
		response, err := d.llmDriver.Call(ctx, request, model, provider)
		if err != nil {
			return nil, fmt.Errorf("LLM call failed: %w", err)
		}
		nodes, err := parseNodes(response)
		if err == nil {
			err = check(nodes)
		}
		if err == nil {
			return nodes, nil
		}
		if attempt == maxDecomposeAttempts {
			return nil, err
		}
		request = fmt.Sprintf(decomposeRetryPrompt, prompt, err)
	}
}

const (
	maxDecomposeAttempts = 2
	decomposeRetryPrompt = "%s\n\n上一次的回答无法使用：%v\n请改正后重新返回完整的纯 JSON 数组，不要包含其他文本。"
)

// parseNodes reads the task list out of an LLM answer, which may have text or a
// code fence around it.
func parseNodes(response string) ([]*IntentNode, error) {
	list, err := findNodeArray(response)
	if err != nil {
		return nil, err
	}

	nodes := make([]*IntentNode, len(list))
	seen := make(map[string]bool, len(list))
	for i, n := range list {
		id := strings.TrimSpace(n.ID)
		switch {
		case id == "":
			return nil, fmt.Errorf("task %d has no id", i+1)
		case seen[id]:
			return nil, fmt.Errorf("task id %q is used more than once", id)
		case strings.TrimSpace(n.Intent) == "":
			return nil, fmt.Errorf("task %q has no intent", id)
		}
		seen[id] = true
		deps := make([]string, len(n.DependsOn))
		for j, dep := range n.DependsOn {
			deps[j] = strings.TrimSpace(dep)
		}
		nodes[i] = &IntentNode{
			ID:        id,
			Intent:    n.Intent,
			Agent:     strings.TrimSpace(n.Agent),
			DependsOn: deps,
			State:     IntentPending,
		}
	}
	return nodes, nil
}

// findNodeArray decodes the first non-empty JSON array of tasks in s.
func findNodeArray(s string) ([]llmDecomposeNode, error) {
	var firstErr error
	for i := 0; i < len(s); i++ {
		if s[i] != '[' {
			continue
		}
		var list []llmDecomposeNode
		err := json.NewDecoder(strings.NewReader(s[i:])).Decode(&list)
		if err == nil && len(list) > 0 {
			return list, nil
		}
		if err == nil {
			err = fmt.Errorf("LLM returned empty task list")
		} else {
			err = fmt.Errorf("invalid JSON from LLM: %w", err)
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if firstErr == nil {
		firstErr = fmt.Errorf("invalid JSON from LLM: no JSON array in the answer")
	}
	return nil, firstErr
}

// DecomposeIncremental calls the LLM to produce an updated node list for an existing tree.
func (d *Decomposer) DecomposeIncremental(ctx context.Context, tree *IntentTree, newIntent string, model string, provider string) ([]*IntentNode, error) {
	// Build current tasks summary with deterministic order
	ids := make([]string, 0, len(tree.Nodes))
	for id := range tree.Nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var tasksSummary strings.Builder
	for _, id := range ids {
		node := tree.Nodes[id]
		fmt.Fprintf(&tasksSummary, "- id: %s, intent: %s, state: %s\n", id, node.Intent, node.State)
	}

	prompt := fmt.Sprintf(d.incrementalPrompt, tree.RootIntent, tasksSummary.String(), newIntent)

	nodes, err := d.requestNodes(ctx, prompt, model, provider, func(nodes []*IntentNode) error {
		_, err := MergeIncremental(tree.Snapshot(), nodes)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("decompose incremental: %w", err)
	}
	return nodes, nil
}
