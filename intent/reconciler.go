package intent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rnixai/rnix/internal/types"
)

// injectResultMaxRunes caps each injected upstream result (F4) so a large
// dependency output doesn't blow the dependent child's context window.
const injectResultMaxRunes = 2000

// ReconcilerConfig holds tuning parameters for the Reconciler.
type ReconcilerConfig struct {
	DefaultMaxRetries int
	DefaultTimeout    time.Duration
}

// DefaultReconcilerConfig returns production defaults.
func DefaultReconcilerConfig() ReconcilerConfig {
	return ReconcilerConfig{
		DefaultMaxRetries: 3,
		DefaultTimeout:    5 * time.Minute,
	}
}

// ReconcilerCallbacks provides hooks for reconciler lifecycle events.
type ReconcilerCallbacks struct {
	OnNodeRetry     func(nodeID string, attempt int, maxRetries int)
	OnNodeTimeout   func(nodeID string)
	OnDriftDetected func(drift DriftItem)
	OnDriftResolved func(nodeID string)
	OnNodeStart     func(nodeID string, pid types.PID)
	OnNodeComplete  func(nodeID string, result string)
	OnNodeFailed    func(nodeID string, err string)
	OnProgress      func(completed, total int)
}

type reconcileEventType int

const (
	evNodeCompleted reconcileEventType = iota
	evNodeFailed
	evNodeTimeout
)

type reconcileEvent struct {
	nodeID string
	evType reconcileEventType
	result string
	errMsg string
	final  bool // do not try again

	// The process of a node whose wait was cut off; it may still be running.
	pid  types.PID
	uuid string
}

// Reconciler is an event-driven failure-retry orchestrator for an IntentTree.
// It advances the tree on node completed/failed/timeout events: failures and
// timeouts are recorded as drift items. Failures are retried, except for those a
// new attempt would only repeat (timeouts, reached limits). A node that is not
// retried any more cascades failure to its dependents. It is NOT a periodic
// desired-state reconciliation loop — there is no ticker and no expected-state
// comparison; "drift" here denotes a recorded node failure/timeout event.
type Reconciler struct {
	tree      *IntentTree
	spawner   KernelSpawner
	tracker   ProcessTracker // nil if the spawner cannot find its processes again
	config    ReconcilerConfig
	mu        *sync.Mutex // the tree's lock
	callbacks ReconcilerCallbacks
	eventCh   chan reconcileEvent
	active    int                 // in-flight goroutines (protected by mu)
	execCtx   context.Context     // stored execution context for InjectNodes scheduling
	runs      map[string]*nodeRun // nodes with an in-flight goroutine (protected by mu)
}

// nodeRun is one in-flight attempt at a node.
type nodeRun struct {
	cancel context.CancelCauseFunc
	// superseded: the node was redefined meanwhile, so the outcome of this
	// attempt does not count. The node starts again when the attempt has ended.
	superseded bool
}

var errSuperseded = errors.New("node was redefined")

// processStopWait bounds the wait for a killed process to end.
const processStopWait = 10 * time.Second

// NewReconciler creates a Reconciler for the given IntentTree.
func NewReconciler(tree *IntentTree, spawner KernelSpawner, config ReconcilerConfig, callbacks ReconcilerCallbacks) (*Reconciler, error) {
	dag, err := BuildIntentDAG(tree)
	if err != nil {
		return nil, fmt.Errorf("reconciler: %w", err)
	}
	_ = dag
	tracker, _ := spawner.(ProcessTracker)
	return &Reconciler{
		tree:      tree,
		spawner:   spawner,
		tracker:   tracker,
		config:    config,
		mu:        &tree.mu,
		callbacks: callbacks,
		eventCh:   make(chan reconcileEvent, len(tree.Nodes)*3),
		runs:      make(map[string]*nodeRun),
	}, nil
}

// Execute drives the intent tree to a terminal state by reacting to node
// completed/failed/timeout events (retry, timeout, cascade-failure). It blocks
// until every node is terminal or the context is cancelled; it does not poll or
// periodically reconcile against a desired state. A cancelled tree is left as
// IntentInterrupted and can be executed again.
func (r *Reconciler) Execute(ctx context.Context) error {
	r.mu.Lock()
	r.tree.State = IntentExecuting
	r.tree.InitDesired()
	r.execCtx = ctx
	r.active = 0

	for _, node := range r.tree.Nodes {
		if node.MaxRetries == 0 {
			node.MaxRetries = r.config.DefaultMaxRetries
		}
		if node.State != IntentExecuting {
			continue
		}
		// Left over from an interrupted execution.
		if node.ProcUUID != "" && r.tracker != nil {
			r.startNode(ctx, node)
			r.active++
		} else {
			node.State = IntentPending
		}
	}
	r.active += r.spawnRunnable(ctx)
	r.tree.persist()
	if r.active == 0 {
		r.finalizeTreeState() // a tree that failed before stays failed
		r.mu.Unlock()
		return nil
	}
	r.mu.Unlock()

	for {
		select {
		case <-ctx.Done():
			return r.interrupt(ctx, nil)

		case ev := <-r.eventCh:
			if ctx.Err() != nil {
				return r.interrupt(ctx, &ev)
			}
			r.mu.Lock()
			r.active--
			run := r.runs[ev.nodeID]
			delete(r.runs, ev.nodeID)
			if run != nil {
				run.cancel(nil)
			}
			if run != nil && run.superseded {
				r.active += r.spawnRunnable(ctx)
				if r.active == 0 {
					r.finalizeTreeState()
					r.mu.Unlock()
					return nil
				}
				r.mu.Unlock()
				continue
			}

			switch ev.evType {
			case evNodeCompleted:
				r.tree.MarkCompleted(ev.nodeID, ev.result)
				r.tree.ClearDrift(ev.nodeID)

				if r.callbacks.OnNodeComplete != nil {
					r.callbacks.OnNodeComplete(ev.nodeID, ev.result)
				}
				if r.callbacks.OnDriftResolved != nil {
					node := r.tree.Nodes[ev.nodeID]
					if node != nil && node.RetryCount > 0 {
						r.callbacks.OnDriftResolved(ev.nodeID)
					}
				}

			case evNodeFailed, evNodeTimeout:
				node := r.tree.Nodes[ev.nodeID]
				if node == nil {
					r.mu.Unlock()
					continue
				}

				if ev.evType == evNodeTimeout {
					if r.callbacks.OnNodeTimeout != nil {
						r.callbacks.OnNodeTimeout(ev.nodeID)
					}
				}

				driftType := DriftNodeFailed
				if ev.evType == evNodeTimeout {
					driftType = DriftNodeTimeout
				}
				drift := DriftItem{
					NodeID:     ev.nodeID,
					Type:       driftType,
					Message:    ev.errMsg,
					DetectedAt: time.Now(),
				}
				r.tree.AddDrift(drift)
				if r.callbacks.OnDriftDetected != nil {
					r.callbacks.OnDriftDetected(drift)
				}

				if r.callbacks.OnNodeFailed != nil {
					r.callbacks.OnNodeFailed(ev.nodeID, ev.errMsg)
				}

				node.IncrRetry()
				if !ev.final && node.CanRetry() {
					if r.callbacks.OnNodeRetry != nil {
						r.callbacks.OnNodeRetry(ev.nodeID, node.RetryCount, node.MaxRetries)
					}
					node.State = IntentRetrying
					node.Error = ""
					node.PID = 0
					node.ProcUUID = ""
					node.Result = ""
					r.tree.ClearDrift(ev.nodeID)
					r.active += r.spawnRunnable(ctx)
				} else {
					r.tree.MarkFailed(ev.nodeID, ev.errMsg)
				}
			}

			if r.callbacks.OnProgress != nil {
				completed, total := r.tree.Progress()
				r.callbacks.OnProgress(completed, total)
			}

			if r.tree.IsTerminal() {
				r.finalizeTreeState()
				r.mu.Unlock()
				return nil
			}

			if ev.evType == evNodeCompleted {
				r.active += r.spawnRunnable(ctx)
			}

			if r.active == 0 {
				r.finalizeTreeState()
				r.mu.Unlock()
				return nil
			}
			r.tree.persist()
			r.mu.Unlock()
		}
	}
}

// interrupt ends a cancelled execution so that a later one can continue it. If
// the parent process is only suspended, the processes of unfinished nodes stay
// and are suspended with it; otherwise they are ended. first is an event that was
// already received. Being interrupted counts neither as failure nor as attempt.
func (r *Reconciler) interrupt(ctx context.Context, first *reconcileEvent) error {
	keep := r.tracker != nil && r.tracker.KeepOnCancel(ctx)
	r.mu.Lock()
	r.execCtx = nil // incremental updates start nothing any more
	var stop []reconcileEvent
	for r.active > 0 {
		var ev reconcileEvent
		if first != nil {
			ev, first = *first, nil
		} else {
			r.mu.Unlock()
			ev = <-r.eventCh
			r.mu.Lock()
		}
		r.active--
		run := r.runs[ev.nodeID]
		delete(r.runs, ev.nodeID)
		superseded := run != nil && run.superseded
		if run != nil {
			run.cancel(nil)
		}
		if (superseded || !keep) && (ev.pid != 0 || ev.uuid != "") {
			stop = append(stop, ev)
		}
		node := r.tree.Nodes[ev.nodeID]
		if superseded || node == nil {
			continue
		}
		switch {
		case ev.evType == evNodeCompleted:
			r.tree.MarkCompleted(ev.nodeID, ev.result)
			r.tree.ClearDrift(ev.nodeID)
			if r.callbacks.OnNodeComplete != nil {
				r.callbacks.OnNodeComplete(ev.nodeID, ev.result)
			}
		case !keep || node.ProcUUID == "":
			node.State = IntentPending
			node.PID = 0
			node.ProcUUID = ""
		}
	}
	r.mu.Unlock()

	var wg sync.WaitGroup
	for _, ev := range stop {
		wg.Go(func() { stopProcess(r.spawner, ev.pid, ev.uuid) })
	}
	wg.Wait()

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tree.IsTerminal() {
		r.finalizeTreeState()
		return nil
	}
	r.tree.State = IntentInterrupted
	r.tree.persist()
	return ctx.Err()
}

// stopProcess kills a node's process and waits until it has ended, so that a new
// attempt never works next to it. With a uuid the PID is looked up: it changes
// when a process is resumed.
func stopProcess(spawner KernelSpawner, pid types.PID, uuid string) {
	tracker, _ := spawner.(ProcessTracker)
	if uuid == "" || tracker == nil {
		if pid != 0 {
			_ = spawner.Kill(pid)
		}
		return
	}
	pid, alive := tracker.FindProcess(uuid)
	if !alive {
		return
	}
	_ = spawner.Kill(pid)
	ctx, cancel := context.WithTimeout(context.Background(), processStopWait)
	defer cancel()
	tracker.AwaitProcess(ctx, uuid)
}

// spawnRunnable launches goroutines for all currently runnable nodes. Must be called with r.mu held.
func (r *Reconciler) spawnRunnable(ctx context.Context) int {
	runnable := r.tree.RunnableNodes()
	// A redefined node waits until its previous attempt has ended.
	runnable = slices.DeleteFunc(runnable, func(n *IntentNode) bool { return r.runs[n.ID] != nil })
	for _, node := range runnable {
		node.State = IntentExecuting
		node.ProcUUID = ""
	}
	for _, node := range runnable {
		r.startNode(ctx, node)
	}
	return len(runnable)
}

// startNode launches the goroutine of one node. Must be called with r.mu held.
func (r *Reconciler) startNode(ctx context.Context, node *IntentNode) {
	// F4: inject completed upstream dependency results into the node's
	// context, so strongly-coupled sequential sub-tasks (e.g. list → call →
	// write-the-result) can see prior output. Without this, decompose spawns
	// each child with an isolated context (rnix-eval mcp/hello-mcp: the
	// write-result child had no result to write).
	r.injectUpstreamContext(node)
	// A copy: an incremental update may rewrite the node while it runs.
	runCtx, cancel := context.WithCancelCause(ctx)
	run := &nodeRun{cancel: cancel}
	r.runs[node.ID] = run
	go r.executeNodeWithTimeout(runCtx, run, node.clone())
}

// injectUpstreamContext populates node.Context with the results of the node's
// completed dependencies (those listed in DependsOn). Must be called with r.mu
// held — it reads sibling node state from the tree.
func (r *Reconciler) injectUpstreamContext(node *IntentNode) {
	if len(node.DependsOn) == 0 {
		return
	}
	var b strings.Builder
	for _, depID := range node.DependsOn {
		dep, ok := r.tree.Nodes[depID]
		if !ok || dep.Result == "" {
			continue
		}
		if b.Len() == 0 {
			b.WriteString("Results of preceding sub-tasks (for reference):\n")
		}
		// Truncate per-dependency result (rune-safe for CJK) so injecting a
		// large upstream output doesn't blow the child's context window.
		res := dep.Result
		if rs := []rune(res); len(rs) > injectResultMaxRunes {
			res = string(rs[:injectResultMaxRunes]) + "…(truncated)"
		}
		fmt.Fprintf(&b, "\n### %s\n%s\n", dep.ID, res)
	}
	node.Context = b.String()
}

// executeNodeWithTimeout runs a single node with timeout and reports events. A
// node that already has a process waits for that one; the timeout starts anew.
func (r *Reconciler) executeNodeWithTimeout(ctx context.Context, run *nodeRun, node *IntentNode) {
	timeout := node.Timeout
	if timeout == 0 {
		timeout = r.config.DefaultTimeout
	}

	nodeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if node.ProcUUID != "" {
		pid, _ := r.tracker.FindProcess(node.ProcUUID)
		ev, found := r.awaitNode(ctx, nodeCtx, run, node, pid, node.ProcUUID, timeout)
		if found {
			r.eventCh <- ev
			return
		}
		// It ended without a final status, for example with a killed daemon.
	}
	if ctx.Err() != nil {
		r.eventCh <- reconcileEvent{nodeID: node.ID, evType: evNodeFailed, errMsg: "context cancelled"}
		return
	}

	pid, err := r.spawner.SpawnIntent(nodeCtx, node)
	if err != nil {
		if nodeCtx.Err() != nil && ctx.Err() == nil {
			r.eventCh <- reconcileEvent{nodeID: node.ID, evType: evNodeTimeout, errMsg: fmt.Sprintf("spawn timeout: %v", err)}
		} else {
			r.eventCh <- reconcileEvent{nodeID: node.ID, evType: evNodeFailed, errMsg: fmt.Sprintf("spawn failed: %v", err)}
		}
		return
	}
	uuid := ""
	if r.tracker != nil {
		uuid = r.tracker.ProcessUUID(pid)
	}
	ev, found := r.awaitNode(ctx, nodeCtx, run, node, pid, uuid, timeout)
	if !found {
		ev = reconcileEvent{nodeID: node.ID, evType: evNodeFailed, errMsg: "the process ended without an exit status"}
	}
	r.eventCh <- ev
}

// awaitNode records the node's process and waits for its outcome. found is false
// if the process is gone and its outcome is not known.
func (r *Reconciler) awaitNode(ctx, nodeCtx context.Context, run *nodeRun, node *IntentNode, pid types.PID, uuid string, timeout time.Duration) (ev reconcileEvent, found bool) {
	r.mu.Lock()
	superseded := run.superseded
	if live, ok := r.tree.Nodes[node.ID]; ok && !superseded {
		live.PID = pid
		live.ProcUUID = uuid
		r.tree.persist() // a killed daemon must leave behind who works on the node
	}
	r.mu.Unlock()

	if r.callbacks.OnNodeStart != nil && !superseded && pid != 0 {
		r.callbacks.OnNodeStart(node.ID, pid)
	}

	type waitResult struct {
		status ExitStatus
		err    error
		found  bool
	}
	waitCh := make(chan waitResult, 1)
	waitCtx, stopWaiting := context.WithCancel(context.WithoutCancel(ctx))
	defer stopWaiting()
	go func() {
		if uuid != "" {
			status, ok := r.tracker.AwaitProcess(waitCtx, uuid)
			waitCh <- waitResult{status: status, found: ok}
			return
		}
		status, waitErr := r.spawner.Wait(pid)
		waitCh <- waitResult{status: status, err: waitErr, found: true}
	}()

	select {
	case <-nodeCtx.Done():
		switch {
		case ctx.Err() == nil:
			stopProcess(r.spawner, pid, uuid)
			return reconcileEvent{nodeID: node.ID, evType: evNodeTimeout, errMsg: fmt.Sprintf("node timeout after %v", timeout), final: true}, true
		case context.Cause(ctx) == errSuperseded:
			// The new attempt must not work next to this one.
			stopProcess(r.spawner, pid, uuid)
			select {
			case <-waitCh:
			case <-time.After(processStopWait):
			}
			return reconcileEvent{nodeID: node.ID, evType: evNodeFailed, errMsg: errSuperseded.Error()}, true
		default:
			return reconcileEvent{nodeID: node.ID, evType: evNodeFailed, errMsg: "context cancelled", pid: pid, uuid: uuid}, true
		}
	case wr := <-waitCh:
		if !wr.found {
			return reconcileEvent{}, false
		}
		if wr.err != nil || wr.status.Code != 0 {
			errMsg := wr.status.Reason
			if wr.err != nil {
				errMsg = wr.err.Error()
			}
			return reconcileEvent{nodeID: node.ID, evType: evNodeFailed, errMsg: errMsg, final: wr.status.Permanent}, true
		}
		// F4: prefer the child's real output (Result) over the exit reason, so a
		// dependent node's injected context shows actual upstream product. Fall
		// back to Reason for spawners that don't populate Result.
		result := wr.status.Result
		if result == "" {
			result = wr.status.Reason
		}
		return reconcileEvent{nodeID: node.ID, evType: evNodeCompleted, result: result}, true
	}
}

// finalizeTreeState sets the tree's final state. Must be called with r.mu held.
func (r *Reconciler) finalizeTreeState() {
	hasFailed := false
	for _, node := range r.tree.Nodes {
		if node.State == IntentFailed {
			hasFailed = true
			break
		}
	}
	if r.tree.CompletedAt == nil {
		now := time.Now()
		r.tree.CompletedAt = &now
	}
	if hasFailed {
		r.tree.State = IntentFailed
	} else {
		r.tree.State = IntentCompleted
	}
	r.tree.persist()
}

// MergeAndInject atomically merges new nodes into the tree and schedules runnable nodes.
// This performs the merge under the reconciler's lock to prevent data races with the
// event loop (H3 fix), and calls spawnRunnable to schedule new nodes (H1 fix).
// Used by Manager.ApplyIncremental when the reconciler is actively executing.
func (r *Reconciler) MergeAndInject(newNodes []*IntentNode) (*MergeResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	result, err := MergeIncremental(r.tree, newNodes)
	if err != nil {
		return nil, err
	}

	for _, id := range result.ModifiedNodes {
		if run := r.runs[id]; run != nil {
			run.superseded = true
			run.cancel(errSuperseded)
		} else if uuid := result.stale[id]; uuid != "" {
			// The execution is being interrupted and has let go of the process.
			go stopProcess(r.spawner, 0, uuid)
		}
	}

	// Set default MaxRetries for newly added nodes
	for _, id := range result.AddedNodes {
		if node, ok := r.tree.Nodes[id]; ok && node.MaxRetries == 0 {
			node.MaxRetries = r.config.DefaultMaxRetries
		}
	}

	// Schedule any newly runnable nodes
	if r.execCtx != nil {
		r.active += r.spawnRunnable(r.execCtx)
	}
	r.tree.persist()

	return result, nil
}
