package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	intentdriver "github.com/rnixai/rnix/drivers/intent"
	"github.com/rnixai/rnix/drivers/tty"
	"github.com/rnixai/rnix/intent"
)

// orchestratorIntent is the intent that 'rnix apply' gives the orchestrator. The
// plan is approved by the user if there is one to ask, and at once otherwise.
func orchestratorIntent(text string, yes, interactive bool) string {
	switch {
	case yes:
		return "[AUTO_CONFIRM] " + text
	case interactive:
		return intentdriver.ConfirmPlanPrefix + " " + text
	default:
		return text
	}
}

// approvePlan shows the sub-tasks of an intent and asks whether to run them.
func approvePlan(ctx context.Context, tree *intent.IntentTree, ask tty.AskUserFunc) error {
	answers, err := ask(ctx, []tty.Question{{Question: planQuestion(tree), Options: []string{"Yes", "No"}}})
	if err != nil {
		return fmt.Errorf("cannot ask for confirmation: %w", err)
	}
	if len(answers) > 0 {
		switch strings.ToLower(strings.TrimSpace(answers[0].Answer)) {
		case "yes", "y":
			return nil
		}
	}
	return errors.New("the user declined it")
}

// planQuestion lists the sub-tasks, each after those it depends on.
func planQuestion(tree *intent.IntentTree) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s was split into %d sub-task(s):\n", tree.ID, len(tree.Nodes))
	ids := make([]string, 0, len(tree.Nodes))
	for id := range tree.Nodes {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	seen := map[string]bool{}
	var list func(id string)
	list = func(id string) {
		node := tree.Nodes[id]
		if node == nil || seen[id] {
			return
		}
		seen[id] = true
		for _, dep := range node.DependsOn {
			list(dep)
		}
		fmt.Fprintf(&b, "  - %s: %s", id, strings.Join(strings.Fields(node.Intent), " "))
		if len(node.DependsOn) > 0 {
			fmt.Fprintf(&b, " (after %s)", strings.Join(node.DependsOn, ", "))
		}
		b.WriteByte('\n')
	}
	for _, id := range ids {
		list(id)
	}
	b.WriteString("Run them?")
	return b.String()
}
