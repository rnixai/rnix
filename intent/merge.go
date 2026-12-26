package intent

import (
	"cmp"
	"fmt"
	"sort"
)

// MergeResult describes the outcome of an incremental merge operation.
type MergeResult struct {
	AddedNodes     []string // New node IDs added to the tree
	ModifiedNodes  []string // Existing node IDs whose intent changed (reset to pending)
	UnchangedNodes []string // Existing node IDs unchanged by the merge

	// stale holds the processes of modified nodes that had not ended.
	stale map[string]string // node ID → process UUID
}

// MergeIncremental merges newNodes into an existing IntentTree.
//
// For each node in newNodes:
//   - ID not in existing → add as new node with IntentPending state
//   - ID exists and Intent unchanged → unchanged (preserve current state)
//   - ID exists and Intent changed → modified (reset to IntentPending)
//
// After merging, validates all dependencies and checks for cycles.
// Updates DesiredNodes for any newly added nodes.
func MergeIncremental(existing *IntentTree, newNodes []*IntentNode) (*MergeResult, error) {
	result := &MergeResult{}

	// Every node as it was, for a complete rollback on validation failure.
	before := make(map[string]IntentNode, len(existing.Nodes))
	for id, node := range existing.Nodes {
		before[id] = *node
	}

	for _, newNode := range newNodes {
		existingNode, exists := existing.Nodes[newNode.ID]
		if !exists {
			// New node: add to tree with pending state
			deps := newNode.DependsOn
			if deps == nil {
				deps = []string{}
			}
			existing.Nodes[newNode.ID] = &IntentNode{
				ID:         newNode.ID,
				Intent:     newNode.Intent,
				Agent:      newNode.Agent,
				Model:      newNode.Model,
				Provider:   newNode.Provider,
				DependsOn:  deps,
				State:      IntentPending,
				MaxRetries: newNode.MaxRetries,
				Timeout:    newNode.Timeout,
			}
			result.AddedNodes = append(result.AddedNodes, newNode.ID)
		} else if existingNode.Intent != newNode.Intent {
			// Modified node: intent changed, reset to pending
			existingNode.Intent = newNode.Intent
			// The update may name another agent, model or provider; without one
			// the node keeps its own.
			existingNode.Agent = cmp.Or(newNode.Agent, existingNode.Agent)
			existingNode.Model = cmp.Or(newNode.Model, existingNode.Model)
			existingNode.Provider = cmp.Or(newNode.Provider, existingNode.Provider)
			existingNode.DependsOn = newNode.DependsOn
			if existingNode.DependsOn == nil {
				existingNode.DependsOn = []string{}
			}
			if existingNode.State == IntentExecuting && existingNode.ProcUUID != "" {
				if result.stale == nil {
					result.stale = make(map[string]string)
				}
				result.stale[newNode.ID] = existingNode.ProcUUID
			}
			existing.ResetNode(newNode.ID)
			result.ModifiedNodes = append(result.ModifiedNodes, newNode.ID)
		} else {
			// Unchanged node: preserve current state
			// Update DependsOn in case it changed (same intent but different deps)
			existingNode.DependsOn = newNode.DependsOn
			if existingNode.DependsOn == nil {
				existingNode.DependsOn = []string{}
			}
			result.UnchangedNodes = append(result.UnchangedNodes, newNode.ID)
		}
	}

	sort.Strings(result.AddedNodes)
	sort.Strings(result.ModifiedNodes)
	sort.Strings(result.UnchangedNodes)

	rollback := func() {
		for _, addedID := range result.AddedNodes {
			delete(existing.Nodes, addedID)
		}
		for id, node := range before {
			*existing.Nodes[id] = node
		}
	}

	// Validate all dependencies exist in the merged tree
	for _, node := range existing.Nodes {
		for _, dep := range node.DependsOn {
			if _, ok := existing.Nodes[dep]; !ok {
				rollback()
				return nil, fmt.Errorf("merge: node %q depends on unknown node %q", node.ID, dep)
			}
		}
	}

	// Validate no cycles in the merged DAG
	if _, err := BuildIntentDAG(existing); err != nil {
		rollback()
		return nil, fmt.Errorf("merge: %w", err)
	}

	// Update DesiredNodes for new nodes
	if existing.DesiredNodes == nil {
		existing.DesiredNodes = make(map[string]IntentState)
	}
	for _, id := range result.AddedNodes {
		existing.DesiredNodes[id] = IntentCompleted
	}

	return result, nil
}
