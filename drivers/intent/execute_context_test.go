package intentdriver

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/rnixai/rnix/intent"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

type contextRecorder struct {
	mu      sync.Mutex
	project any
	caller  CallerProcessInfo
}

func (s *contextRecorder) SpawnIntent(ctx context.Context, _ *intent.IntentNode) (types.PID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.project = ProjectConfigFromContext(ctx)
	s.caller, _ = CallerProcessInfoFromContext(ctx)
	return 7, nil
}
func (*contextRecorder) Wait(types.PID) (intent.ExitStatus, error) {
	return intent.ExitStatus{Result: "ok"}, nil
}
func (*contextRecorder) Kill(types.PID) error { return nil }

// IntentExecute must run sub-tasks in the caller's project, like IntentDecompose does.
func TestExecute_PassesProjectAndCaller(t *testing.T) {
	sp := &contextRecorder{}
	mgr := intent.NewManager(intent.NewDecomposer(&mockDecomposeCaller{response: `[{"id":"a","intent":"x"}]`}), sp, intent.DefaultReconcilerConfig())
	drv := NewDriver(mgr)
	call := func(sub string, req map[string]any) []byte {
		t.Helper()
		f, err := FileFactory(drv)(sub, vfs.O_RDWR, "")
		if err != nil {
			t.Fatal(err)
		}
		f.(vfs.ProjectConfigAware).SetProjectConfig("PROJECT")
		f.(vfs.CallerProcessInfoAware).SetCallerProcessInfo(42, 1)
		b, _ := json.Marshal(req)
		if err := f.Write(context.Background(), b); err != nil {
			t.Fatal(err)
		}
		out, err := f.Read(0)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	var tree struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(call("/decompose", map[string]any{"intent": "x"}), &tree); err != nil {
		t.Fatal(err)
	}
	call("/confirm", map[string]any{"intent_id": tree.ID})
	call("/execute", map[string]any{"intent_id": tree.ID})
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if sp.project != "PROJECT" || sp.caller.PID != 42 || sp.caller.Depth != 1 {
		t.Errorf("sub-task saw project=%v caller=%+v", sp.project, sp.caller)
	}
}
