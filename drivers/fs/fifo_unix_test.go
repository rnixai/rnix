//go:build unix

package fs

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/rnixai/rnix/vfs"
)

func TestSearchAndRead_DoNotBlockOnNamedPipes(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o600); err != nil {
		t.Skip(err)
	}
	writeFile(t, filepath.Join(dir, "a.txt"), "needle")
	done := make(chan struct{})
	go func() {
		defer close(done)
		if res, err := search(t, dir, map[string]any{"op": "grep", "pattern": "needle"}); err != nil || len(res.Matches) != 1 {
			t.Errorf("grep: %+v, %v", res, err)
		}
		if _, err := search(t, dir, map[string]any{"op": "grep", "pattern": "needle", "path": "pipe"}); err == nil {
			t.Error("grep of a pipe succeeded")
		}
		if _, err := FileFactory()("/pipe", vfs.O_RDONLY, dir); err == nil {
			t.Error("a pipe was opened for reading")
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("blocked on a named pipe")
	}
}
