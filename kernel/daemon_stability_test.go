package kernel

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/rnixai/rnix/vfs"
)

// Go ends the process on a concurrent map read and write, so a failure here
// takes the whole test binary down.
func TestImmune_ReadersDoNotRaceWithCooperation(t *testing.T) {
	d := NewImmuneDaemon(NewImmuneStore(t.TempDir()), DefaultImmuneConfig())
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 3000 {
			d.RecordCooperationTyped(fmt.Sprintf("a%d", i%40), fmt.Sprintf("b%d", i%37), "spawn")
		}
	})
	wg.Go(func() {
		for range 200 {
			d.GetTopology()
		}
	})
	wg.Go(func() {
		for range 200 {
			d.UpdateSimilarityMatrix(map[string][]string{"a1": {"x"}, "b1": {"x"}})
		}
	})
	wg.Wait()
}

func TestSaveProcInfo_ConcurrentWritersAllSucceed(t *testing.T) {
	dir := t.TempDir()
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Go(func() {
			for range 200 {
				info := vfs.ProcInfo{UUID: "u", Intent: fmt.Sprintf("%0*d", 100*(w+1), w)}
				if err := SaveProcInfo(dir, info); err != nil {
					t.Errorf("SaveProcInfo: %v", err)
					return
				}
				if _, err := readProcInfo(filepath.Join(dir, "steps", "u")); err != nil {
					t.Errorf("snapshot unreadable: %v", err)
					return
				}
			}
		})
	}
	wg.Wait()
}

func TestOSReconcile_NeverReapsItself(t *testing.T) {
	r := &osReconciler{
		scan:  func() []osCliProc { return []osCliProc{{OSPid: os.Getpid(), UUID: "from-parent-session"}} },
		owned: func(string) bool { return false },
		kill:  func(_ context.Context, pid int) { t.Errorf("reconciler kills pid %d, which is itself", pid) },
	}
	for range 3 {
		r.reconcileOnce(context.Background())
	}
}
