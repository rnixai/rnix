package intent

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/rnixai/rnix/internal/atomicfile"
)

// store keeps every tree in a file of its own: <dir>/<intent-id>.json.
type store struct{ dir string }

// storedTree adds the fields that are left out of the JSON agents get to see.
type storedTree struct {
	*IntentTree
	OwnerUUID string            `json:"owner_uuid,omitempty"`
	ProcUUIDs map[string]string `json:"proc_uuids,omitempty"` // node ID → process UUID
}

func (s *store) path(id IntentID) string { return filepath.Join(s.dir, string(id)+".json") }

// save writes the tree. A failure is only logged: it must not stop the execution.
// Caller holds tree.mu.
func (s *store) save(tree *IntentTree) {
	st := storedTree{IntentTree: tree, OwnerUUID: tree.OwnerUUID}
	for id, node := range tree.Nodes {
		if node.ProcUUID != "" {
			if st.ProcUUIDs == nil {
				st.ProcUUIDs = make(map[string]string)
			}
			st.ProcUUIDs[id] = node.ProcUUID
		}
	}
	data, err := json.Marshal(st)
	if err == nil {
		err = atomicfile.WriteFile(s.path(tree.ID), data, 0o600)
	}
	if err != nil {
		log.Printf("[intent] cannot save %s: %v", tree.ID, err)
	}
}

func (s *store) remove(id IntentID) {
	if err := os.Remove(s.path(id)); err != nil && !os.IsNotExist(err) {
		log.Printf("[intent] cannot remove %s: %v", id, err)
	}
}

// load reads all trees and returns the highest intent number in use. Damaged
// files are skipped; their numbers are not given out again.
func (s *store) load() (trees []*IntentTree, highest uint64, err error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, 0, err
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, 0, err
	}
	for _, e := range entries {
		id, isTree := strings.CutSuffix(e.Name(), ".json")
		if !isTree {
			continue
		}
		highest = max(highest, intentNumber(IntentID(id)))
		tree, err := s.read(IntentID(id))
		if err != nil {
			log.Printf("[intent] skipping %s: %v", e.Name(), err)
			continue
		}
		trees = append(trees, tree)
	}
	return trees, highest, nil
}

func (s *store) read(id IntentID) (*IntentTree, error) {
	data, err := os.ReadFile(s.path(id))
	if err != nil {
		return nil, err
	}
	var st storedTree
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, err
	}
	tree := st.IntentTree
	if tree == nil || tree.ID != id || tree.State == "" {
		return nil, fmt.Errorf("not an intent tree")
	}
	for nodeID, node := range tree.Nodes {
		if node == nil || node.ID != nodeID {
			return nil, fmt.Errorf("damaged node %q", nodeID)
		}
		node.ProcUUID = st.ProcUUIDs[nodeID]
	}
	if _, err := BuildIntentDAG(tree); err != nil {
		return nil, err
	}
	tree.OwnerUUID = st.OwnerUUID
	return tree, nil
}

// intentNumber returns n for "intent-n", or 0.
func intentNumber(id IntentID) uint64 {
	n, _ := strconv.ParseUint(strings.TrimPrefix(string(id), "intent-"), 10, 64)
	return n
}
