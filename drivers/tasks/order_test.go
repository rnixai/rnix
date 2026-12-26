package tasks

import (
	"context"
	"encoding/json"
	"testing"
)

func TestList_OldestFirst(t *testing.T) {
	s := NewTaskStore()
	for range 12 {
		s.Create("t", "", "", "")
	}
	got := s.List("")
	if got[1].ID != "task-2" || got[9].ID != "task-10" || got[11].ID != "task-12" {
		t.Errorf("order: %s, %s, %s", got[1].ID, got[9].ID, got[11].ID)
	}
}

func TestCreateAndUpdate_ReturnDependencies(t *testing.T) {
	f := &TasksFile{store: NewTaskStore(), devicePath: "/dev/tasks"}
	f.store.Create("first", "", "", "")
	call := func(req string) Task {
		t.Helper()
		if err := f.Write(context.Background(), []byte(req)); err != nil {
			t.Fatal(err)
		}
		data, err := f.Read(0)
		if err != nil {
			t.Fatal(err)
		}
		var task Task
		if err := json.Unmarshal(data, &task); err != nil {
			t.Fatal(err)
		}
		return task
	}
	if task := call(`{"subject":"second","addBlockedBy":["task-1"]}`); len(task.BlockedBy) != 1 {
		t.Errorf("create returned %+v", task)
	}
	call(`{"subject":"third"}`)
	if task := call(`{"id":"task-3","addBlocks":["task-2"]}`); len(task.Blocks) != 1 {
		t.Errorf("update returned %+v", task)
	}
}
