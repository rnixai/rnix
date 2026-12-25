package tasks

import (
	"context"
	"strings"
	"testing"

	"github.com/rnixai/rnix/vfs"
)

func TestTasks_SeparatePerProject(t *testing.T) {
	open := FileFactory(NewDriver())
	call := func(dir, req string) string {
		f, err := open("", vfs.O_RDWR, dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Write(context.Background(), []byte(req)); err != nil {
			return err.Error()
		}
		data, _ := f.Read(1 << 20)
		return string(data)
	}
	call("/a", `{"subject":"secret of a"}`)
	if got := call("/a", `{}`); !strings.Contains(got, "secret of a") {
		t.Errorf("another process of the project sees %s", got)
	}
	if got := call("/b", `{}`); got != "[]" {
		t.Errorf("another project sees %s", got)
	}
	if got := call("/b", `{"id":"task-1","status":"deleted"}`); !strings.Contains(got, "not found") {
		t.Errorf("another project changed the task: %s", got)
	}
}
