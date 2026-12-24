package intent

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
)

type growingLLM struct{ n atomic.Int64 }

func (g *growingLLM) Call(context.Context, string, string, string) (string, error) {
	return fmt.Sprintf(`[{"id":"n%d","intent":"x","depends_on":[]}]`, g.n.Add(1)), nil
}

// The dashboard polls intent trees while an incremental update adds nodes. Go
// ends the process on a concurrent map read and write.
func TestManager_ReadersDoNotRaceWithIncrementalUpdate(t *testing.T) {
	m := NewManager(NewDecomposer(&growingLLM{}), nil, DefaultReconcilerConfig())
	tree, err := m.Apply(context.Background(), ApplyRequest{Intent: "root"})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				for _, tr := range m.ListAll() {
					_, _ = json.Marshal(tr)
				}
				st, _ := m.Status(tree.ID)
				_, _ = json.Marshal(st)
			}
		})
	}
	for range 300 {
		if _, _, err := m.ApplyIncremental(context.Background(), tree.ID, "more", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	close(done)
	wg.Wait()
	st, _ := m.Status(tree.ID)
	if len(st.Nodes) != 301 {
		t.Errorf("tree has %d nodes, want 301", len(st.Nodes))
	}
}
