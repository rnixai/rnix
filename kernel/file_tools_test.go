package kernel

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	rnixctx "github.com/rnixai/rnix/context"
	drivefs "github.com/rnixai/rnix/drivers/fs"
	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

type fileTools struct {
	t    *testing.T
	k    *KernelImpl
	proc *Process
	dir  string
}

func newFileTools(t *testing.T) *fileTools {
	t.Helper()
	reg := vfs.NewDeviceRegistry()
	drv := drivefs.NewDriver()
	if err := reg.RegisterWithDriver("/dev/fs", drv.FileFactory(), drv); err != nil {
		t.Fatal(err)
	}
	k := NewKernel(vfs.NewVFS(reg), rnixctx.NewManager(), nil)
	t.Cleanup(k.Shutdown)
	proc := NewProcess(0, "test", nil)
	cid, err := k.ctxMgr.CtxAlloc(0)
	if err != nil {
		t.Fatal(err)
	}
	proc.CtxID = cid
	f := &fileTools{t: t, k: k, proc: proc, dir: t.TempDir()}
	k.vfs.SetWorkDir(proc.PID, f.dir)
	return f
}

func (f *fileTools) call(tool string, input map[string]any) (string, error) {
	return f.k.executeVFSTool(f.proc, llmToolCall{ID: "c", Name: tool, Input: input}, toolMapping{Type: "vfs", VFSPath: "/dev/fs", FSOperation: tool})
}

func (f *fileTools) must(tool string, input map[string]any) string {
	f.t.Helper()
	out, err := f.call(tool, input)
	if err != nil {
		f.t.Fatalf("%s %v: %v", tool, input, err)
	}
	return out
}

func (f *fileTools) write(name, content string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fileTools) content(name string) string {
	data, _ := os.ReadFile(filepath.Join(f.dir, name))
	return string(data)
}

const unchangedStub = "<file_unchanged"

func TestRead_StubOnlyWhileContentIsInContext(t *testing.T) {
	f := newFileTools(t)
	f.write("a.txt", "one two")
	read := func() string { t.Helper(); return f.must("Read", map[string]any{"path": "a.txt"}) }

	if got := read(); got != "one two" {
		t.Fatalf("first read = %q", got)
	}
	if got := read(); !strings.HasPrefix(got, unchangedStub) {
		t.Errorf("second read = %q, want the stub", got)
	}
	f.must("Edit", map[string]any{"path": "a.txt", "old_string": "two", "new_string": "three"})
	if got := read(); got != "one three" {
		t.Errorf("read after Edit = %q", got)
	}
	f.must("Write", map[string]any{"path": "a.txt", "content": "four"})
	if got := read(); got != "four" {
		t.Errorf("read after Write = %q", got)
	}

	// Mechanical reclamation clears the tool result.
	for range 20 {
		_ = f.k.ctxMgr.AppendAssistantWithToolCalls(f.proc.CtxID, "", "", nil, []rnixctx.ToolCall{{ID: "x", Name: "Read"}})
		_ = f.k.ctxMgr.AppendToolResult(f.proc.CtxID, "x", strings.Repeat("word ", 4000))
	}
	if res := f.k.runMechanicalFallback(f.proc, fallbackTarget{}); res.Pruned == 0 {
		t.Fatal("nothing was pruned; the test proves nothing")
	}
	if got := read(); got != "four" {
		t.Errorf("read after reclamation = %q", got)
	}
	// The file still counts as read.
	f.k.markReadFilesEvicted(f.proc)
	f.must("Write", map[string]any{"path": "a.txt", "content": "five"})
}

func TestReadState_AfterEditHoldsNewContent(t *testing.T) {
	f := newFileTools(t)
	f.write("a.txt", "old")
	f.must("Read", map[string]any{"path": "a.txt"})
	f.must("Edit", map[string]any{"path": "a.txt", "old_string": "old", "new_string": "new"})
	state := f.k.SnapshotReadFileState(f.proc)
	entry, ok := state[filepath.Join(f.dir, "a.txt")]
	if !ok || entry.Content != "new" || entry.Path != "a.txt" {
		t.Errorf("state = %+v", state)
	}
}

func TestWrite_ContentMustBeString(t *testing.T) {
	f := newFileTools(t)
	f.write("a.json", "precious")
	f.must("Read", map[string]any{"path": "a.json"})
	for _, input := range []map[string]any{
		{"path": "a.json"},
		{"path": "a.json", "content": map[string]any{"a": 1.0}},
		{"path": "a.json", "content": nil},
	} {
		if _, err := f.call("Write", input); err == nil || !strings.Contains(err.Error(), "must be a string") {
			t.Errorf("%v: err = %v", input, err)
		}
	}
	if got := f.content("a.json"); got != "precious" {
		t.Errorf("file = %q", got)
	}
	f.must("Write", map[string]any{"path": "a.json", "content": ""})
	if got := f.content("a.json"); got != "" {
		t.Errorf("explicit empty content: file = %q", got)
	}
}

func TestReadBeforeWrite_AnySpellingOfThePath(t *testing.T) {
	f := newFileTools(t)
	f.write("a.txt", "precious")
	abs := filepath.Join(f.dir, "a.txt")
	for _, p := range []string{abs, "./a.txt", "x/../a.txt"} {
		if _, err := f.call("Write", map[string]any{"path": p, "content": "gone"}); err == nil {
			t.Errorf("Write %s without reading it first was allowed", p)
		}
	}
	if got := f.content("a.txt"); got != "precious" {
		t.Fatalf("file = %q", got)
	}
	f.must("Read", map[string]any{"path": abs})
	if got := f.must("Read", map[string]any{"path": "./a.txt"}); !strings.HasPrefix(got, unchangedStub) {
		t.Errorf("same file, other spelling: %q", got)
	}
	f.must("Write", map[string]any{"path": "a.txt", "content": "new"})
	time.Sleep(10 * time.Millisecond)
	f.write("a.txt", "changed by someone else")
	if _, err := f.call("Write", map[string]any{"path": abs, "content": "x"}); err == nil || !strings.Contains(err.Error(), "modified on disk") {
		t.Errorf("Write over an outside change: err = %v", err)
	}
	if got := f.content("a.txt"); got != "changed by someone else" {
		t.Fatalf("the other change is lost: %q", got)
	}
	if out := f.must("Edit", map[string]any{"path": abs, "old_string": "someone", "new_string": "somebody"}); !strings.Contains(out, "modified on disk") {
		t.Errorf("Edit gave no warning: %q", out)
	}
	f.write("a.txt", "changed again")
	_ = os.Chtimes(abs, time.Now(), time.Now().Add(time.Hour))
	f.must("Read", map[string]any{"path": abs})
	f.must("Write", map[string]any{"path": abs, "content": "x"})
	if got := f.content("a.txt"); got != "x" {
		t.Errorf("Write after reading again: %q", got)
	}
}

func TestRead_Range(t *testing.T) {
	f := newFileTools(t)
	f.write("a.txt", "1\n2\n3\n4\n")
	for _, input := range []map[string]any{
		{"path": "a.txt", "offset": 2.0, "limit": 2.0},
		{"path": "a.txt", "offset": "2", "limit": "2"},
		{"path": "a.txt", "offset": 2.0, "limit": 2.0}, // repeated: content again, no stub
	} {
		if got := f.must("Read", input); !strings.HasPrefix(got, "2\n3\n") || strings.Contains(got, "4\n") {
			t.Errorf("%v: %q", input, got)
		}
	}
	if got := f.must("Read", map[string]any{"path": "a.txt"}); got != "1\n2\n3\n4\n" {
		t.Errorf("whole file after a partial read: %q", got)
	}
	if _, err := f.call("Read", map[string]any{"path": "a.txt", "offset": "x"}); err == nil {
		t.Error("a bad offset must be reported")
	}
}

func TestRead_EmptyFile(t *testing.T) {
	f := newFileTools(t)
	f.write("a.txt", "")
	if got := f.must("Read", map[string]any{"path": "a.txt"}); got != "[File is empty]" {
		t.Errorf("got %q", got)
	}
	f.must("Write", map[string]any{"path": "a.txt", "content": "x"})
}

func TestChildLimits(t *testing.T) {
	f := newFileTools(t)
	for name, tt := range map[string]struct{ devices, tools, wantDevices, wantTools []string }{
		"restricted":         {[]string{"/dev/fs"}, []string{"Read"}, []string{"/dev/fs"}, []string{"Read"}},
		"with orchestration": {[]string{"/dev/fs", "/dev/intent"}, []string{"Read", "IntentDecompose"}, []string{"/dev/fs"}, []string{"Read"}},
		"orchestrator only":  {[]string{"/dev/intent"}, []string{"IntentDecompose"}, nil, nil},
		"unrestricted":       {},
	} {
		f.proc.AllowedDevices, f.proc.AllowedTools, f.proc.DeniedDevices = tt.devices, tt.tools, []string{"/dev/web"}
		got := f.k.ChildLimits(f.proc)
		if !slices.Equal(got.AllowedDevices, tt.wantDevices) || !slices.Equal(got.AllowedTools, tt.wantTools) || !slices.Equal(got.DeniedDevices, []string{"/dev/web"}) {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// A directory without .rnix is passed as a config that only names it.
func TestSpawn_DirectoryOnlyConfigSetsWorkDir(t *testing.T) {
	k, v, _ := newTestKernel(t, &mockLLMFile{readData: makeLLMResponse("done", 1)})
	dir := t.TempDir()
	pid, err := k.Spawn("x", nil, SpawnOpts{ProjectConfig: &config.ProjectConfig{ProjectDir: dir}, SkipReasonLoop: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := v.GetWorkDir(pid); got != dir {
		t.Errorf("work dir = %q, want %q", got, dir)
	}
	_ = k.Kill(pid, types.SIGKILL)
}
