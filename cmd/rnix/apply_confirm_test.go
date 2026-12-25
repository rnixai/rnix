package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/rnixai/rnix/drivers/tty"
	"github.com/rnixai/rnix/intent"
)

func TestOrchestratorIntent(t *testing.T) {
	for _, c := range []struct {
		yes, interactive bool
		want             string
	}{{true, true, "[AUTO_CONFIRM] x"}, {true, false, "[AUTO_CONFIRM] x"}, {false, true, "[CONFIRM_PLAN] x"}, {false, false, "x"}} {
		if got := orchestratorIntent("x", c.yes, c.interactive); got != c.want {
			t.Errorf("%+v: got %q", c, got)
		}
	}
}

func TestApprovePlan(t *testing.T) {
	tree := &intent.IntentTree{ID: "intent-1", Nodes: map[string]*intent.IntentNode{
		"a": {ID: "a", Intent: "last\nstep", DependsOn: []string{"b"}},
		"b": {ID: "b", Intent: "first step"},
	}}
	for answer, ok := range map[string]bool{"Yes": true, "y": true, "No": false, "": false, "later": false} {
		var asked string
		err := approvePlan(context.Background(), tree, func(_ context.Context, q []tty.Question) ([]tty.Answer, error) {
			asked = q[0].Question
			return []tty.Answer{{Answer: answer}}, nil
		})
		if (err == nil) != ok {
			t.Errorf("answer %q: %v", answer, err)
		}
		if !strings.Contains(asked, "  - b: first step\n  - a: last step (after b)\n") {
			t.Errorf("question:\n%s", asked)
		}
	}
	err := approvePlan(context.Background(), tree, func(context.Context, []tty.Question) ([]tty.Answer, error) { return nil, errors.New("gone") })
	if err == nil {
		t.Error("approved without an answer")
	}
}
