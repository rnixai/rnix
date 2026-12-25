package intent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

// ApplyRequest contains parameters for applying a new intent.
type ApplyRequest struct {
	Intent    string
	Model     string
	Provider  string
	AutoStart bool
	OwnerUUID string // the process that asks for the intent, if any
}

// Manager handles intent lifecycle: creation, decomposition, execution, status.
type Manager struct {
	mu                sync.RWMutex
	intents           map[IntentID]*IntentTree
	decomposer        *Decomposer
	spawner           KernelSpawner
	reconcilerConfig  ReconcilerConfig
	nextID            atomic.Uint64
	activeReconcilers map[IntentID]*Reconciler
	store             *store // nil = memory only
	historyMax        int
}

// NewManager creates a Manager with the given decomposer, spawner, and reconciler config.
func NewManager(decomposer *Decomposer, spawner KernelSpawner, config ReconcilerConfig) *Manager {
	return &Manager{
		intents:           make(map[IntentID]*IntentTree),
		decomposer:        decomposer,
		spawner:           spawner,
		reconcilerConfig:  config,
		activeReconcilers: make(map[IntentID]*Reconciler),
	}
}

// OpenStore loads the trees saved in dir and saves all changes there from now on.
// It keeps the historyMax most recently finished trees (0 = all); unfinished ones
// are never removed. Call it before the Manager is used.
func (m *Manager) OpenStore(dir string, historyMax int) error {
	st := &store{dir: dir}
	trees, highest, err := st.load()
	if err != nil {
		return fmt.Errorf("intent store: %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.store, m.historyMax = st, historyMax
	m.nextID.Store(highest)
	for _, tree := range trees {
		tree.save = st.save
		m.intents[tree.ID] = tree
		if tree.State == IntentExecuting { // the daemon ended without finishing it
			tree.State = IntentInterrupted
			tree.persist()
		}
	}
	m.pruneLocked()
	return nil
}

// addLocked gives the tree an ID and stores it. Caller holds m.mu.
func (m *Manager) addLocked(tree *IntentTree) {
	tree.ID = IntentID(fmt.Sprintf("intent-%d", m.nextID.Add(1)))
	if m.store != nil {
		tree.save = m.store.save
	}
	m.intents[tree.ID] = tree
	tree.mu.Lock()
	tree.persist()
	tree.mu.Unlock()
}

// pruneLocked removes the oldest finished trees beyond historyMax. Caller holds m.mu.
func (m *Manager) pruneLocked() {
	if m.store == nil || m.historyMax <= 0 {
		return
	}
	var finished []*IntentTree
	for id, tree := range m.intents {
		if m.activeReconcilers[id] != nil {
			continue
		}
		if snap := tree.Snapshot(); snap.CompletedAt != nil && (snap.State == IntentCompleted || snap.State == IntentFailed) {
			finished = append(finished, snap)
		}
	}
	if len(finished) <= m.historyMax {
		return
	}
	slices.SortFunc(finished, func(a, b *IntentTree) int { return b.CompletedAt.Compare(*a.CompletedAt) })
	for _, tree := range finished[m.historyMax:] {
		if intentNumber(tree.ID) == m.nextID.Load() {
			continue // its file keeps the number from being used again
		}
		delete(m.intents, tree.ID)
		m.store.remove(tree.ID)
	}
}

// FindInterrupted returns the interrupted tree that owner started for the same
// intent, or nil.
func (m *Manager) FindInterrupted(owner, intentText string) *IntentTree {
	if owner == "" {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var found *IntentTree
	for _, tree := range m.intents {
		snap := tree.Snapshot()
		if snap.State == IntentInterrupted && snap.OwnerUUID == owner &&
			strings.TrimSpace(snap.RootIntent) == strings.TrimSpace(intentText) &&
			(found == nil || intentNumber(snap.ID) > intentNumber(found.ID)) {
			found = snap
		}
	}
	return found
}

// Apply decomposes a high-level intent and stores the resulting IntentTree.
func (m *Manager) Apply(ctx context.Context, req ApplyRequest) (*IntentTree, error) {
	tree, err := m.decomposer.Decompose(ctx, req.Intent, req.Model, req.Provider)
	if err != nil {
		return nil, fmt.Errorf("intent apply: %w", err)
	}

	if req.Provider != "" {
		for _, node := range tree.Nodes {
			if node.Provider == "" {
				node.Provider = req.Provider
			}
		}
	}

	tree.OwnerUUID = req.OwnerUUID
	m.mu.Lock()
	m.addLocked(tree)
	m.mu.Unlock()

	return tree.Snapshot(), nil
}

// Confirm transitions an intent from await_confirm to executing.
func (m *Manager) Confirm(intentID IntentID) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	tree, ok := m.intents[intentID]
	if !ok {
		return fmt.Errorf("intent %s: not found", intentID)
	}
	tree.mu.Lock()
	defer tree.mu.Unlock()
	if tree.State == IntentInterrupted {
		return nil // it was confirmed before
	}
	if tree.State != IntentAwaitConfirm {
		return fmt.Errorf("intent %s: cannot confirm in state %q", intentID, tree.State)
	}
	tree.State = IntentExecuting
	tree.persist()
	return nil
}

// Execute runs a confirmed intent tree using the Reconciler, or continues an
// interrupted one: finished nodes keep their results, and nodes whose process is
// still there are waited for.
func (m *Manager) Execute(ctx context.Context, intentID IntentID, callbacks ReconcilerCallbacks) error {
	reconciler, err := m.activate(intentID, callbacks)
	if err != nil {
		return fmt.Errorf("intent %s: %w", intentID, err)
	}

	execErr := reconciler.Execute(ctx)

	// Clean up reconciler reference after execution completes
	m.mu.Lock()
	delete(m.activeReconcilers, intentID)
	m.pruneLocked()
	m.mu.Unlock()

	return execErr
}

// activate registers the reconciler of a tree. There is only one at a time:
// two would run the same nodes twice.
func (m *Manager) activate(intentID IntentID, callbacks ReconcilerCallbacks) (*Reconciler, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	tree, ok := m.intents[intentID]
	if !ok {
		return nil, fmt.Errorf("not found")
	}
	if m.activeReconcilers[intentID] != nil {
		return nil, fmt.Errorf("already executing")
	}
	tree.mu.Lock()
	reconciler, err := NewReconciler(tree, m.spawner, m.reconcilerConfig, callbacks)
	tree.mu.Unlock()
	if err != nil {
		return nil, err
	}
	m.activeReconcilers[intentID] = reconciler // also used for incremental updates
	return reconciler, nil
}

// Status returns a snapshot of the IntentTree for the given ID, or error if not found.
func (m *Manager) Status(intentID IntentID) (*IntentTree, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	tree, ok := m.intents[intentID]
	if !ok {
		return nil, fmt.Errorf("intent %s: not found", intentID)
	}
	return tree.Snapshot(), nil
}

// ListActive returns snapshots of all non-terminal IntentTrees.
func (m *Manager) ListActive() []*IntentTree {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var active []*IntentTree
	for _, tree := range m.intents {
		if snap := tree.Snapshot(); !snap.IsTerminal() {
			active = append(active, snap)
		}
	}
	return active
}

// ListAll returns snapshots of all IntentTrees (active and completed).
func (m *Manager) ListAll() []*IntentTree {
	m.mu.RLock()
	defer m.mu.RUnlock()

	all := make([]*IntentTree, 0, len(m.intents))
	for _, tree := range m.intents {
		all = append(all, tree.Snapshot())
	}
	return all
}

// ApplyIncremental performs an incremental update on an existing intent tree.
func (m *Manager) ApplyIncremental(ctx context.Context, intentID IntentID, newIntent, model, provider string) (*IntentTree, *MergeResult, error) {
	m.mu.RLock()
	tree, ok := m.intents[intentID]
	m.mu.RUnlock()

	if !ok {
		return nil, nil, fmt.Errorf("apply incremental: intent %s: not found", intentID)
	}
	before := tree.Snapshot()
	if before.IsTerminal() {
		return nil, nil, fmt.Errorf("apply incremental: intent %s: cannot update terminal intent", intentID)
	}

	newNodes, err := m.decomposer.DecomposeIncremental(ctx, before, newIntent, model, provider)
	if err != nil {
		return nil, nil, fmt.Errorf("apply incremental: intent %s: %w", intentID, err)
	}

	if provider != "" {
		for _, node := range newNodes {
			if node.Provider == "" {
				node.Provider = provider
			}
		}
	}

	// Looked up only now: execution may have started or ended during the LLM call.
	m.mu.RLock()
	reconciler := m.activeReconcilers[intentID]
	m.mu.RUnlock()

	var mergeResult *MergeResult
	if reconciler != nil {
		mergeResult, err = reconciler.MergeAndInject(newNodes)
	} else {
		tree.mu.Lock()
		if tree.IsTerminal() {
			err = fmt.Errorf("cannot update terminal intent")
		} else {
			mergeResult, err = MergeIncremental(tree, newNodes)
		}
		if err == nil {
			tree.persist()
		}
		tree.mu.Unlock()
		if err == nil {
			for _, uuid := range mergeResult.stale {
				stopProcess(m.spawner, 0, uuid)
			}
		}
	}
	if err != nil {
		return nil, nil, fmt.Errorf("apply incremental: intent %s: %w", intentID, err)
	}

	return tree.Snapshot(), mergeResult, nil
}

// ApplyTree stores a pre-built IntentTree, skipping the decompose step.
// Used by external callers (e.g., Orchestrator Agent) that build the tree themselves.
func (m *Manager) ApplyTree(ctx context.Context, tree *IntentTree) (IntentID, error) {
	if _, err := BuildIntentDAG(tree); err != nil {
		return "", fmt.Errorf("apply tree: %w", err)
	}

	tree.InitDesired()

	tree.State = IntentAwaitConfirm
	m.mu.Lock()
	defer m.mu.Unlock()
	m.addLocked(tree)
	return tree.ID, nil
}
