package ipc

import (
	gocontext "context"
	"slices"
	"testing"

	"github.com/rnixai/rnix/shell"
)

// A parallel block uses one spawner from several goroutines.
func TestIPCKernelSpawner_Concurrent(t *testing.T) {
	_, kern, _, _ := setupResumeIPCTest(t)
	spawner := &ipcKernelSpawner{kernel: kern}
	script, err := shell.ParseScript("parallel\nspawn \"a\"\nspawn \"b\"\nspawn \"c\"\nspawn \"d\"\nend")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := shell.NewScriptExecutor(spawner, shell.NewEnvironment()).Execute(gocontext.Background(), script); err != nil {
		t.Fatal(err)
	}
	slices.Sort(spawner.pids)
	if n := len(slices.Compact(spawner.pids)); n != 4 || len(spawner.agentTemplates) != 4 {
		t.Errorf("recorded %d pids, %d agents; want 4 each", n, len(spawner.agentTemplates))
	}
}
