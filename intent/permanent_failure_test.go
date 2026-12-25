package intent

import (
	"context"
	"testing"

	"github.com/rnixai/rnix/internal/types"
)

type limitSpawner struct {
	spawned   int
	permanent bool
}

func (s *limitSpawner) SpawnIntent(context.Context, *IntentNode) (types.PID, error) {
	s.spawned++
	return types.PID(s.spawned), nil
}
func (s *limitSpawner) Wait(types.PID) (ExitStatus, error) {
	return ExitStatus{Code: 1, Reason: "x", Permanent: s.permanent}, nil
}
func (*limitSpawner) Kill(types.PID) error { return nil }

func TestReconciler_PermanentFailureIsNotRetried(t *testing.T) {
	for permanent, want := range map[bool]int{true: 1, false: 3} {
		s := &limitSpawner{permanent: permanent}
		tree := &IntentTree{ID: "t", Nodes: map[string]*IntentNode{"a": {ID: "a", Intent: "a", State: IntentPending, MaxRetries: 3}}}
		r, err := NewReconciler(tree, s, DefaultReconcilerConfig(), ReconcilerCallbacks{})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Execute(context.Background()); err != nil {
			t.Fatal(err)
		}
		if s.spawned != want || tree.State != IntentFailed {
			t.Errorf("permanent=%v: %d attempts, tree %q; want %d attempts, failed", permanent, s.spawned, tree.State, want)
		}
	}
}
