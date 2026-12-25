package intent

import (
	"maps"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/rnixai/rnix/internal/types"
)

// IntentID uniquely identifies an intent tree.
type IntentID string

// IntentState represents the lifecycle state of an intent node or tree.
type IntentState string

const (
	IntentPending      IntentState = "pending"
	IntentDecomposing  IntentState = "decomposing"
	IntentAwaitConfirm IntentState = "await_confirm"
	IntentExecuting    IntentState = "executing"
	IntentCompleted    IntentState = "completed"
	IntentFailed       IntentState = "failed"
	IntentRetrying     IntentState = "retrying"
	// IntentInterrupted marks a tree whose execution was cut off (its process was
	// paused or killed, or the daemon stopped). Execute continues it.
	IntentInterrupted IntentState = "interrupted"
)

// IntentNode represents a single sub-intent within an IntentTree.
type IntentNode struct {
	ID           string        `json:"id" yaml:"id"`
	Intent       string        `json:"intent" yaml:"intent"`
	Agent        string        `json:"agent,omitempty" yaml:"agent,omitempty"`
	Model        string        `json:"model,omitempty" yaml:"model,omitempty"`
	Provider     string        `json:"provider,omitempty" yaml:"provider,omitempty"`
	DependsOn    []string      `json:"depends_on,omitempty" yaml:"depends_on,omitempty"`
	State        IntentState   `json:"state" yaml:"state"`
	PID          types.PID     `json:"pid,omitempty" yaml:"pid,omitempty"`
	Result       string        `json:"result,omitempty" yaml:"result,omitempty"`
	Error        string        `json:"error,omitempty" yaml:"error,omitempty"`
	Context      string        `json:"-" yaml:"-"` // F4: upstream dependency results injected at spawn (runtime-only, not persisted)
	Children     []string      `json:"children,omitempty" yaml:"children,omitempty"`
	RetryCount   int           `json:"retry_count" yaml:"retry_count"`
	MaxRetries   int           `json:"max_retries" yaml:"max_retries"`
	Timeout      time.Duration `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	LastFailedAt *time.Time    `json:"last_failed_at,omitempty" yaml:"last_failed_at,omitempty"`

	// ProcUUID identifies the process of the current attempt. Unlike PID it stays
	// valid when the process is resumed. Stored on disk, not shown to agents.
	ProcUUID string `json:"-" yaml:"-"`
}

// CanRetry returns true if the node has remaining retry attempts.
func (n *IntentNode) CanRetry() bool {
	return n.RetryCount < n.MaxRetries
}

// IncrRetry increments the retry counter and records the failure time.
func (n *IntentNode) IncrRetry() {
	n.RetryCount++
	now := time.Now()
	n.LastFailedAt = &now
}

// DriftType classifies a recorded node execution event — a failure or a timeout
// (node_failed / node_timeout).
type DriftType string

const (
	DriftNodeFailed  DriftType = "node_failed"
	DriftNodeTimeout DriftType = "node_timeout"
)

// DriftItem records a single node failure or timeout event observed during
// reconciliation.
type DriftItem struct {
	NodeID     string    `json:"node_id"`
	Type       DriftType `json:"type"`
	Message    string    `json:"message"`
	DetectedAt time.Time `json:"detected_at"`
}

// IntentTree represents the full decomposition of a high-level intent.
type IntentTree struct {
	ID           IntentID               `json:"id" yaml:"id"`
	RootIntent   string                 `json:"root_intent" yaml:"root_intent"`
	State        IntentState            `json:"state" yaml:"state"`
	Nodes        map[string]*IntentNode `json:"nodes" yaml:"nodes"`
	DesiredNodes map[string]IntentState `json:"desired_nodes,omitempty" yaml:"desired_nodes,omitempty"`
	Drifts       []DriftItem            `json:"drifts,omitempty" yaml:"drifts,omitempty"`
	CreatedAt    time.Time              `json:"created_at" yaml:"created_at"`
	CompletedAt  *time.Time             `json:"completed_at,omitempty" yaml:"completed_at,omitempty"`

	// OwnerUUID is the process that asked for the intent. Stored on disk, not
	// shown to agents.
	OwnerUUID string `json:"-" yaml:"-"`

	save func(*IntentTree) // set by a Manager that has a store

	// mu guards everything above once the tree is stored in a Manager. The
	// reconciler, incremental updates and readers all use this one lock.
	mu sync.Mutex
}

// Snapshot returns an independent copy that is safe to read while the tree is
// still being executed or updated.
func (t *IntentTree) Snapshot() *IntentTree {
	t.mu.Lock()
	defer t.mu.Unlock()
	cp := &IntentTree{
		ID:           t.ID,
		RootIntent:   t.RootIntent,
		State:        t.State,
		DesiredNodes: maps.Clone(t.DesiredNodes),
		Drifts:       slices.Clone(t.Drifts),
		CreatedAt:    t.CreatedAt,
		CompletedAt:  t.CompletedAt,
		OwnerUUID:    t.OwnerUUID,
	}
	if t.Nodes != nil {
		cp.Nodes = make(map[string]*IntentNode, len(t.Nodes))
	}
	for id, node := range t.Nodes {
		cp.Nodes[id] = node.clone()
	}
	return cp
}

// persist writes the tree to the store, if there is one. Caller holds mu, so
// that an older state never replaces a newer one.
func (t *IntentTree) persist() {
	if t.save != nil {
		t.save(t)
	}
}

func (n *IntentNode) clone() *IntentNode {
	cp := *n
	cp.DependsOn = slices.Clone(n.DependsOn)
	cp.Children = slices.Clone(n.Children)
	return &cp
}

// InitDesired sets the desired state for all nodes to IntentCompleted.
func (t *IntentTree) InitDesired() {
	t.DesiredNodes = make(map[string]IntentState, len(t.Nodes))
	for id := range t.Nodes {
		t.DesiredNodes[id] = IntentCompleted
	}
}

// AddDrift appends a drift record.
func (t *IntentTree) AddDrift(item DriftItem) {
	t.Drifts = append(t.Drifts, item)
}

// ClearDrift removes drift records for the given node.
func (t *IntentTree) ClearDrift(nodeID string) {
	filtered := t.Drifts[:0]
	for _, d := range t.Drifts {
		if d.NodeID != nodeID {
			filtered = append(filtered, d)
		}
	}
	t.Drifts = filtered
}

// ActiveDrifts returns unresolved drift items.
func (t *IntentTree) ActiveDrifts() []DriftItem {
	result := make([]DriftItem, len(t.Drifts))
	copy(result, t.Drifts)
	return result
}

// Progress returns the count of completed nodes and total nodes.
func (t *IntentTree) Progress() (completed, total int) {
	total = len(t.Nodes)
	for _, node := range t.Nodes {
		if node.State == IntentCompleted {
			completed++
		}
	}
	return completed, total
}

// RunnableNodes returns all nodes whose dependencies are satisfied and state is pending or retrying.
func (t *IntentTree) RunnableNodes() []*IntentNode {
	var runnable []*IntentNode
	for _, node := range t.Nodes {
		if node.State != IntentPending && node.State != IntentRetrying {
			continue
		}
		allDepsSatisfied := true
		for _, dep := range node.DependsOn {
			depNode, ok := t.Nodes[dep]
			if !ok || depNode.State != IntentCompleted {
				allDepsSatisfied = false
				break
			}
		}
		if allDepsSatisfied {
			runnable = append(runnable, node)
		}
	}
	sort.Slice(runnable, func(i, j int) bool {
		return runnable[i].ID < runnable[j].ID
	})
	return runnable
}

// MarkCompleted marks a node as completed with a result string.
func (t *IntentTree) MarkCompleted(nodeID, result string) {
	node, ok := t.Nodes[nodeID]
	if !ok {
		return
	}
	node.State = IntentCompleted
	node.Result = result
}

// MarkFailed marks a node as failed and cascades failure to dependent downstream nodes.
func (t *IntentTree) MarkFailed(nodeID, errMsg string) {
	node, ok := t.Nodes[nodeID]
	if !ok {
		return
	}
	node.State = IntentFailed
	node.Error = errMsg

	// Cascade failure to all downstream nodes that depend (directly or transitively) on this node
	t.cascadeFailure(nodeID)
}

func (t *IntentTree) cascadeFailure(failedID string) {
	for _, node := range t.Nodes {
		if node.State == IntentFailed || node.State == IntentCompleted {
			continue
		}
		if slices.Contains(node.DependsOn, failedID) {
			node.State = IntentFailed
			node.Error = "upstream dependency failed: " + failedID
			t.cascadeFailure(node.ID)
		}
	}
}

// IsTerminal returns true when all nodes have reached a terminal state (completed or failed).
func (t *IntentTree) IsTerminal() bool {
	for _, node := range t.Nodes {
		if node.State != IntentCompleted && node.State != IntentFailed {
			return false
		}
	}
	return true
}

// ResetNode resets a node to pending state, clearing execution results but preserving config.
func (t *IntentTree) ResetNode(nodeID string) {
	node, ok := t.Nodes[nodeID]
	if !ok {
		return
	}
	node.State = IntentPending
	node.Error = ""
	node.PID = 0
	node.ProcUUID = ""
	node.Result = ""
	node.RetryCount = 0
	// Preserve MaxRetries and Timeout configuration
}
