package cron

import (
	"testing"

	"github.com/rnixai/rnix/vfs"
)

// The kernel skips the write for a tool call without arguments.
func TestCronFile_BareReadListsOnce(t *testing.T) {
	d := NewDriver(t.TempDir(), nil)
	defer d.Close()
	f, err := FileFactory(d)("", vfs.O_RDONLY, "")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := f.Read(1 << 20); err != nil || string(out) != "[]" {
		t.Errorf("Read = %s, %v; want an empty job list", out, err)
	}
	if out, err := f.Read(1 << 20); err == nil {
		t.Errorf("second Read = %s, want an error", out)
	}
}
