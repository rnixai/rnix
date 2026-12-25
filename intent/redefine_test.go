package intent

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/rnixai/rnix/internal/types"
)

// A rejected update must leave every node as it was, also those whose intent
// did not change.
func TestMergeIncremental_RollbackRestoresDependencies(t *testing.T) {
	tree := &IntentTree{Nodes: map[string]*IntentNode{
		"a": {ID: "a", Intent: "a", State: IntentCompleted, DependsOn: []string{}},
		"b": {ID: "b", Intent: "b", State: IntentPending, DependsOn: []string{"a"}},
	}}
	_, err := MergeIncremental(tree, []*IntentNode{{ID: "b", Intent: "b", DependsOn: []string{"missing"}}})
	if err == nil {
		t.Fatal("want an error for the unknown dependency")
	}
	if got := tree.Nodes["b"].DependsOn; !reflect.DeepEqual(got, []string{"a"}) {
		t.Errorf("DependsOn = %v after the rejected update, want [a]", got)
	}
}

// blockingSpawner runs every process until it is killed, except for finished intents.
type blockingSpawner struct {
	mu      sync.Mutex
	next    types.PID
	exits   map[types.PID]chan ExitStatus
	running int
	overlap bool
	started chan string
}

func (s *blockingSpawner) SpawnIntent(_ context.Context, node *IntentNode) (types.PID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next++
	s.running++
	s.overlap = s.overlap || s.running > 1
	ch := make(chan ExitStatus, 1)
	s.exits[s.next] = ch
	if node.Intent == "new" {
		ch <- ExitStatus{Result: "new result"}
	}
	s.started <- node.Intent
	return s.next, nil
}

func (s *blockingSpawner) Wait(pid types.PID) (ExitStatus, error) {
	s.mu.Lock()
	ch := s.exits[pid]
	s.mu.Unlock()
	st := <-ch
	s.mu.Lock()
	s.running--
	s.mu.Unlock()
	return st, nil
}

func (s *blockingSpawner) Kill(pid types.PID) error {
	s.mu.Lock()
	ch := s.exits[pid]
	s.mu.Unlock()
	go func() {
		time.Sleep(50 * time.Millisecond) // a process needs a moment to end
		ch <- ExitStatus{Code: 1, Reason: "killed"}
	}()
	return nil
}

// Redefining a node that is being worked on ends the old process first, and
// only the new one counts.
func TestReconciler_RedefineRunningNode(t *testing.T) {
	tree := &IntentTree{State: IntentAwaitConfirm, Nodes: map[string]*IntentNode{
		"a": {ID: "a", Intent: "old", State: IntentPending},
	}}
	s := &blockingSpawner{exits: map[types.PID]chan ExitStatus{}, started: make(chan string, 10)}
	r, err := NewReconciler(tree, s, DefaultReconcilerConfig(), noopReconcilerCallbacks())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- r.Execute(ctx) }()
	if got := <-s.started; got != "old" {
		t.Fatalf("started %q first", got)
	}
	if _, err := r.MergeAndInject([]*IntentNode{{ID: "a", Intent: "new"}}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := tree.Nodes["a"]; n.State != IntentCompleted || n.Result != "new result" || n.RetryCount != 0 {
		t.Errorf("node = %+v, want the new result without retries", n)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.overlap || s.next != 2 {
		t.Errorf("overlap = %v, %d processes; want 2, one after the other", s.overlap, s.next)
	}
}
