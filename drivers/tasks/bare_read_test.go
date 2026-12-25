package tasks

import (
	"strings"
	"testing"

	"github.com/rnixai/rnix/vfs"
)

// The kernel skips the write for a tool call without arguments.
func TestTasksFile_BareReadLists(t *testing.T) {
	d := NewDriver()
	open := func() vfs.VFSFile {
		f, err := FileFactory(d)("", vfs.O_RDONLY, "")
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	if err := open().Write(t.Context(), []byte(`{"subject":"buy milk","description":"d"}`)); err != nil {
		t.Fatal(err)
	}
	out, err := open().Read(1 << 20)
	if err != nil || !strings.Contains(string(out), "buy milk") {
		t.Errorf("Read = %s, %v; want the task list", out, err)
	}
}
