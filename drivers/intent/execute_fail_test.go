package intentdriver

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/rnixai/rnix/intent"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

// IntentExecute must report failed sub-tasks like IntentDecompose with auto_start,
// also when it is called again for a tree that already failed.
func TestExecute_FailedTreeIsAnError(t *testing.T) {
	mgr := intent.NewManager(intent.NewDecomposer(&mockDecomposeCaller{response: `[{"id":"a","intent":"x"}]`}), &failingSpawner{}, intent.DefaultReconcilerConfig())
	drv := NewDriver(mgr)
	call := func(sub, req string) ([]byte, error) {
		f, err := FileFactory(drv)(sub, vfs.O_RDWR, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Write(context.Background(), []byte(req)); err != nil {
			return nil, err
		}
		return f.Read(0)
	}
	out, err := call("/decompose", `{"intent":"x"}`)
	if err != nil {
		t.Fatal(err)
	}
	var tree struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(out, &tree); err != nil {
		t.Fatal(err)
	}
	req := `{"intent_id":"` + tree.ID + `"}`
	if _, err := call("/confirm", req); err != nil {
		t.Fatal(err)
	}
	for _, attempt := range []string{"first", "second"} {
		_, err = call("/execute", req)
		if de, ok := errors.AsType[*types.DriverError](err); !ok || (attempt == "first" && !de.FailsParent) {
			t.Errorf("%s execute: err = %v, want one that fails the parent", attempt, err)
		}
		if got, _ := mgr.Status(intent.IntentID(tree.ID)); got.State != intent.IntentFailed {
			t.Errorf("after the %s execute the tree is %q", attempt, got.State)
		}
	}
}
