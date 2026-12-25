package intent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rnixai/rnix/internal/types"
)

// fakeKernel runs processes that end only when told to, and finds them again.
type fakeKernel struct {
	mu      sync.Mutex
	procs   map[string]*fakeProc // by UUID; removed = no record of it
	spawned []string             // intents in order
	killed  []string
	keep    atomic.Bool
}

type fakeProc struct {
	pid    types.PID
	intent string
	ended  chan struct{}
	status ExitStatus
}

func newFakeKernel(keep bool) *fakeKernel {
	k := &fakeKernel{procs: map[string]*fakeProc{}}
	k.keep.Store(keep)
	return k
}

func (k *fakeKernel) SpawnIntent(_ context.Context, node *IntentNode) (types.PID, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.spawned = append(k.spawned, node.Intent)
	pid := types.PID(len(k.spawned))
	k.procs[k.ProcessUUID(pid)] = &fakeProc{pid: pid, intent: node.Intent, ended: make(chan struct{})}
	return pid, nil
}
func (k *fakeKernel) Wait(types.PID) (ExitStatus, error) {
	return ExitStatus{}, errors.New("must wait by UUID")
}
func (k *fakeKernel) ProcessUUID(pid types.PID) string  { return "uuid-" + strconv.Itoa(int(pid)) }
func (k *fakeKernel) KeepOnCancel(context.Context) bool { return k.keep.Load() }
func (k *fakeKernel) proc(uuid string) *fakeProc {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.procs[uuid]
}
func (k *fakeKernel) FindProcess(uuid string) (types.PID, bool) {
	p := k.proc(uuid)
	if p == nil {
		return 0, false
	}
	select {
	case <-p.ended:
		return p.pid, false
	default:
		return p.pid, true
	}
}
func (k *fakeKernel) AwaitProcess(ctx context.Context, uuid string) (ExitStatus, bool) {
	p := k.proc(uuid)
	if p == nil {
		return ExitStatus{}, false
	}
	select {
	case <-p.ended:
		return p.status, true
	case <-ctx.Done():
		return ExitStatus{}, false
	}
}
func (k *fakeKernel) Kill(pid types.PID) error {
	k.mu.Lock()
	k.killed = append(k.killed, k.ProcessUUID(pid))
	k.mu.Unlock()
	k.end(k.ProcessUUID(pid), ExitStatus{Code: 1, Reason: "killed"})
	return nil
}
func (k *fakeKernel) end(uuid string, status ExitStatus) {
	p := k.proc(uuid)
	p.status = status
	close(p.ended)
}
func (k *fakeKernel) history() (spawned, killed []string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.spawned), slices.Clone(k.killed)
}
func (k *fakeKernel) awaitSpawns(t *testing.T, n int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if spawned, _ := k.history(); len(spawned) >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %d. process", n)
		}
	}
}

type fixedCaller struct{ reply string }

func (c fixedCaller) Call(context.Context, string, string, string) (string, error) {
	return c.reply, nil
}

const twoNodes = `[{"id":"a","intent":"do-a"},{"id":"b","intent":"do-b","depends_on":["a"]}]`

// openManager starts a "daemon" on dir.
func openManager(t *testing.T, dir string, k *fakeKernel, historyMax int, reply string) *Manager {
	t.Helper()
	m := NewManager(NewDecomposer(fixedCaller{reply}), k, DefaultReconcilerConfig())
	if err := m.OpenStore(dir, historyMax); err != nil {
		t.Fatal(err)
	}
	return m
}

func execute(m *Manager, id IntentID) (cancel context.CancelFunc, done chan error) {
	ctx, cancel := context.WithCancel(context.Background())
	done = make(chan error, 1)
	go func() { done <- m.Execute(ctx, id, ReconcilerCallbacks{}) }()
	return cancel, done
}

func wait(t *testing.T, done chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Execute did not return")
		return nil
	}
}

func status(t *testing.T, m *Manager, id IntentID) *IntentTree {
	t.Helper()
	tree, err := m.Status(id)
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

// startInterrupted leaves behind an intent whose node a is done and whose node
// b was interrupted in process uuid-2.
func startInterrupted(t *testing.T, m *Manager, k *fakeKernel) IntentID {
	t.Helper()
	tree, err := m.Apply(context.Background(), ApplyRequest{Intent: "job", OwnerUUID: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Confirm(tree.ID); err != nil {
		t.Fatal(err)
	}
	cancel, done := execute(m, tree.ID)
	defer cancel()
	k.awaitSpawns(t, 1)
	k.end("uuid-1", ExitStatus{Result: "result-a"})
	k.awaitSpawns(t, 2)
	if err := m.Execute(context.Background(), tree.ID, ReconcilerCallbacks{}); err == nil {
		t.Error("a second execution of a running intent was accepted")
	}
	for status(t, m, tree.ID).Nodes["b"].ProcUUID == "" {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := wait(t, done); !errors.Is(err, context.Canceled) {
		t.Errorf("Execute = %v, want context.Canceled", err)
	}
	if got := status(t, m, tree.ID); got.State != IntentInterrupted || got.CompletedAt != nil {
		t.Errorf("state = %s, completed at %v; want interrupted", got.State, got.CompletedAt)
	}
	return tree.ID
}

func TestExecute_ContinuesInterruptedTree(t *testing.T) {
	tests := []struct {
		name      string
		meanwhile func(k *fakeKernel) // b's process while nobody waits for it
		after     func(k *fakeKernel) // once the intent is continued
		spawned   int
		retries   int
	}{
		{"still there", func(*fakeKernel) {}, func(k *fakeKernel) { k.end("uuid-2", ExitStatus{Result: "result-b"}) }, 2, 0},
		{"finished", func(k *fakeKernel) { k.end("uuid-2", ExitStatus{Result: "result-b"}) }, func(*fakeKernel) {}, 2, 0},
		{"failed", func(k *fakeKernel) { k.end("uuid-2", ExitStatus{Code: 1, Reason: "boom"}) }, func(k *fakeKernel) {
			k.end("uuid-3", ExitStatus{Result: "result-b"})
		}, 3, 1},
		{"without a trace", func(k *fakeKernel) { k.mu.Lock(); delete(k.procs, "uuid-2"); k.mu.Unlock() }, func(k *fakeKernel) {
			k.end("uuid-3", ExitStatus{Result: "result-b"})
		}, 3, 0},
	}
	for _, tt := range tests {
		for _, restart := range []bool{false, true} {
			t.Run(tt.name+map[bool]string{true: "/restart"}[restart], func(t *testing.T) {
				dir, k := t.TempDir(), newFakeKernel(true)
				m := openManager(t, dir, k, 0, twoNodes)
				id := startInterrupted(t, m, k)
				if restart {
					m = openManager(t, dir, k, 0, twoNodes)
				}
				// Interrupted once more before anything happens.
				cancel, done := execute(m, id)
				cancel()
				_ = wait(t, done)

				tt.meanwhile(k)
				cancel, done = execute(m, id)
				defer cancel()
				k.awaitSpawns(t, tt.spawned)
				tt.after(k)
				if err := wait(t, done); err != nil {
					t.Fatal(err)
				}
				got := status(t, m, id)
				b := got.Nodes["b"]
				if got.State != IntentCompleted || got.Nodes["a"].Result != "result-a" || b.Result != "result-b" || b.RetryCount != tt.retries {
					t.Errorf("tree %s, a %+v, b %+v", got.State, got.Nodes["a"], b)
				}
				if spawned, killed := k.history(); len(spawned) != tt.spawned || len(killed) != 0 {
					t.Errorf("spawned %v, killed %v", spawned, killed)
				}
			})
		}
	}
}

// Without a suspended parent nobody would take care of the processes.
func TestExecute_CancelEndsProcesses(t *testing.T) {
	k := newFakeKernel(false)
	m := openManager(t, t.TempDir(), k, 0, twoNodes)
	id := startInterrupted(t, m, k)
	if _, killed := k.history(); !slices.Equal(killed, []string{"uuid-2"}) {
		t.Errorf("killed %v, want uuid-2", killed)
	}
	if b := status(t, m, id).Nodes["b"]; b.State != IntentPending || b.ProcUUID != "" || b.RetryCount != 0 {
		t.Errorf("b = %+v, want it to start over without a lost attempt", b)
	}
	if m.FindInterrupted("owner", " job\n") == nil || m.FindInterrupted("other", "job") != nil || m.FindInterrupted("owner", "another job") != nil {
		t.Error("FindInterrupted must match owner and text")
	}
}

// The old process must not go on next to the one for the new definition.
func TestApplyIncremental_RedefinesInterruptedNode(t *testing.T) {
	dir, k := t.TempDir(), newFakeKernel(true)
	m := openManager(t, dir, k, 0, twoNodes)
	id := startInterrupted(t, m, k)
	m = openManager(t, dir, k, 0, `[{"id":"b","intent":"do-b-differently","depends_on":["a"]}]`)
	if _, _, err := m.ApplyIncremental(context.Background(), id, "change b", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, killed := k.history(); !slices.Equal(killed, []string{"uuid-2"}) {
		t.Errorf("killed %v, want uuid-2", killed)
	}
	cancel, done := execute(openManager(t, dir, k, 0, twoNodes), id)
	defer cancel()
	k.awaitSpawns(t, 3)
	k.end("uuid-3", ExitStatus{Result: "new"})
	if err := wait(t, done); err != nil {
		t.Fatal(err)
	}
	if spawned, _ := k.history(); spawned[2] != "do-b-differently" {
		t.Errorf("spawned %v", spawned)
	}
}

func TestStore_DamagedFilesNumbersAndHistory(t *testing.T) {
	dir, k := filepath.Join(t.TempDir(), "intents"), newFakeKernel(true)
	const oneNode = `[{"id":"a","intent":"do-a"}]`
	m := openManager(t, dir, k, 0, oneNode)
	apply := func() IntentID {
		t.Helper()
		tree, err := m.Apply(context.Background(), ApplyRequest{Intent: "job"})
		if err != nil {
			t.Fatal(err)
		}
		return tree.ID
	}
	for i := 1; i <= 3; i++ {
		id := apply()
		cancel, done := execute(m, id)
		k.awaitSpawns(t, i)
		k.end(k.ProcessUUID(types.PID(i)), ExitStatus{Result: "ok"})
		if err := wait(t, done); err != nil {
			t.Fatal(err)
		}
		cancel()
	}
	unfinished := apply() // intent-4
	if err := os.WriteFile(filepath.Join(dir, "intent-9.json"), []byte(`{"id":"intent-9","sta`), 0o600); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(dir, "intent-1.json")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("saved file: %v, %v", info, err)
	}

	m = openManager(t, dir, k, 2, oneNode)
	var ids []string
	for _, tree := range m.ListAll() {
		ids = append(ids, string(tree.ID))
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"intent-2", "intent-3", string(unfinished)}) {
		t.Errorf("after the restart: %v", ids)
	}
	if _, err := os.Stat(filepath.Join(dir, "intent-1.json")); !os.IsNotExist(err) {
		t.Errorf("intent-1 is still on disk: %v", err)
	}
	if got := status(t, m, "intent-3").Nodes["a"].Result; got != "ok" {
		t.Errorf("result = %q", got)
	}
	if id := apply(); id != "intent-10" {
		t.Errorf("new intent is %s; the number of a damaged file must not be used again", id)
	}
}
