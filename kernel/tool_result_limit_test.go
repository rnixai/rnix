package kernel

import (
	gocontext "context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	rnixctx "github.com/rnixai/rnix/context"
	"github.com/rnixai/rnix/vfs"
)

// chunkedFile returns its data piece by piece, as an MCP tool call does.
type chunkedFile struct {
	mockToolFile
	data []byte
}

func (f *chunkedFile) Write(gocontext.Context, []byte) error { return nil }
func (f *chunkedFile) Read(n int) ([]byte, error) {
	if len(f.data) == 0 {
		return nil, io.EOF
	}
	n = min(n, len(f.data))
	out := f.data[:n]
	f.data = f.data[n:]
	return out, nil
}

func resultLimitKernel(t *testing.T, path string, file func() vfs.VFSFile) (*KernelImpl, *Process) {
	t.Helper()
	reg := vfs.NewDeviceRegistry()
	_ = reg.Register(path, func(string, vfs.OpenFlag, string) (vfs.VFSFile, error) { return file(), nil })
	k := NewKernel(vfs.NewVFS(reg), rnixctx.NewManager(), nil)
	t.Cleanup(k.Shutdown)
	return k, NewProcess(0, "limits", nil)
}

func TestExecuteVFSTool_LimitsTheResult(t *testing.T) {
	long := strings.Repeat("some words here\n", 2000)
	k, proc := resultLimitKernel(t, "/dev/big", func() vfs.VFSFile { return &mockToolFile{readData: []byte(long)} })
	for limit, cut := range map[int]bool{100: true, 0: false, 1 << 20: false} {
		proc.nativeToolDefs = []vfs.ToolDef{{Name: "Big", MaxResultTokens: limit}}
		got, err := k.executeVFSTool(proc, llmToolCall{Name: "Big"}, toolMapping{Type: "vfs", VFSPath: "/dev/big"})
		if err != nil {
			t.Fatal(err)
		}
		if !cut && got != long {
			t.Errorf("limit %d changed a result that fits", limit)
		}
		if cut && (rnixctx.EstimateTokens(got) > 2*limit || !strings.HasPrefix(got, "some words")) {
			t.Errorf("limit %d: got %d tokens: %.80s", limit, rnixctx.EstimateTokens(got), got)
		}
	}
}

func TestExecuteVFSTool_LargeMCPResult(t *testing.T) {
	text := "first line\n" + strings.Repeat("0123456789abcdef\n", 100_000) // 1.7 MB
	raw, _ := json.Marshal(map[string]any{"content": []map[string]string{{"type": "text", "text": text}}})
	const tool = "/mnt/mcp/1-srv/tools/dump"
	k, proc := resultLimitKernel(t, "/mnt/mcp/1-srv", func() vfs.VFSFile { return &chunkedFile{data: raw} })
	proc.MCPMounts = []string{"/mnt/mcp/1-srv"}
	mapping := toolMapping{Type: "vfs", VFSPath: tool}

	whole, err := k.runVFSTool(proc, llmToolCall{Name: "dump"}, mapping)
	if err != nil || whole != string(raw) {
		t.Fatalf("read %d of %d bytes, err %v", len(whole), len(raw), err)
	}
	got, err := k.executeVFSTool(proc, llmToolCall{Name: "dump"}, mapping)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, "first line\n") {
		t.Errorf("want the text rather than cut JSON, got %.60q", got)
	}
	if n := rnixctx.EstimateTokens(got); n > mcpToolMaxResultTokens*11/10 {
		t.Errorf("result has %d tokens, limit is %d", n, mcpToolMaxResultTokens)
	}
}

func TestLimitToolResult_KeepsANoticeOfTheToolItself(t *testing.T) {
	shown, _ := rnixctx.TruncateResult(strings.Repeat("some words here\n", 2000), 1000)
	already := shown + rnixctx.FormatTruncationNotice(8000, 1000, "use offset")
	if got := limitToolResult(already, 1000, false); got != already {
		t.Error("a result that the tool had cut was cut again")
	}
}
