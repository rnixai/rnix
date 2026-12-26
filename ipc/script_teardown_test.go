package ipc

import (
	gocontext "context"
	"encoding/json"
	"io"
	"net"
	"testing"
	"time"

	rnixctx "github.com/rnixai/rnix/context"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/kernel"
	"github.com/rnixai/rnix/shell"
	"github.com/rnixai/rnix/vfs"
)

// slowStopLLM needs a moment to react to a cancel, as a CLI program does.
type slowStopLLM struct {
	noopLLMFile
	started chan struct{}
}

func (f *slowStopLLM) Write(ctx gocontext.Context, _ []byte) error {
	f.started <- struct{}{}
	<-ctx.Done()
	time.Sleep(300 * time.Millisecond)
	return ctx.Err()
}

func slowStopKernel(t *testing.T) (*Server, *kernel.KernelImpl, *slowStopLLM) {
	t.Helper()
	f := &slowStopLLM{started: make(chan struct{}, 4)}
	reg := vfs.NewDeviceRegistry()
	_ = reg.Register("/dev/llm/claude", func(string, vfs.OpenFlag, string) (vfs.VFSFile, error) { return f, nil })
	srv := NewServer(nil, nil, "0.1.0-test", "", "")
	kern := kernel.NewKernel(vfs.NewVFS(reg), rnixctx.NewManager(), srv.CallbackMux())
	srv.kern = kern
	t.Cleanup(kern.Shutdown)
	return srv, kern, f
}

func TestSpawnAndWait_ReapsTheAgentItTearsDown(t *testing.T) {
	_, kern, f := slowStopKernel(t)
	ctx, cancel := gocontext.WithCancel(gocontext.Background())
	go func() {
		<-f.started
		cancel()
	}()
	spawner := &ipcKernelSpawner{kernel: kern}
	if _, _, _, err := spawner.SpawnAndWait(ctx, shell.SpawnRequest{Intent: "x"}); err == nil {
		t.Fatal("want the cancel as an error")
	}
	pid := types.PID(spawner.pids[0])
	deadline := time.Now().Add(5 * time.Second)
	for {
		if p, ok := kern.GetProcess(pid); !ok || p.GetState() == types.StateDead {
			return
		}
		if time.Now().After(deadline) {
			p, _ := kern.GetProcess(pid)
			t.Fatalf("agent was never reaped, state = %v", p.GetState())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestGetProcDetail_MessageCount(t *testing.T) {
	srv, sockPath, ctxMgr := setupTestServer(t)
	proc := kernel.NewProcess(0, "count", nil)
	_ = proc.Start()
	cid, err := ctxMgr.CtxAlloc(0)
	if err != nil {
		t.Fatal(err)
	}
	proc.CtxID = cid
	for range 3 {
		_ = ctxMgr.AppendMessage(cid, rnixctx.RoleUser, "hello")
	}
	srv.kern.AddProcess(proc)

	resp := sendRequest(t, dial(t, sockPath), MethodGetProcDetail, GetProcDetailRequest{PID: proc.PID})
	if !resp.OK {
		t.Fatalf("%+v", resp.Error)
	}
	var detail GetProcDetailResponse
	if err := json.Unmarshal(resp.Payload, &detail); err != nil {
		t.Fatal(err)
	}
	if detail.ContextStats.MessageCount != 3 {
		t.Errorf("message count = %d, want 3", detail.ContextStats.MessageCount)
	}
}

func TestExecScript_LeavingAfterAKillPausesNothing(t *testing.T) {
	srv, kern, f := slowStopKernel(t)
	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		payload, _ := json.Marshal(ExecScriptRequest{Script: "spawn \"x\""})
		srv.handleExecScript(server, payload)
	}()
	go func() { _, _ = io.Copy(io.Discard, client) }()
	<-f.started
	var script, agent *kernel.Process
	for _, info := range kern.ListProcs() {
		p, _ := kern.GetProcess(info.PID)
		if info.PPID == 0 {
			script = p
		} else {
			agent = p
		}
	}
	if script == nil || agent == nil {
		t.Fatalf("processes: %+v", kern.ListProcs())
	}
	if err := kern.Kill(script.PID, types.SIGTERM); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // the kill has reached the script's context
	_ = client.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the script did not end")
	}
	select {
	case <-agent.TerminatedCh():
	case <-time.After(5 * time.Second):
		t.Fatalf("agent state = %v, want it ended", agent.GetState())
	}
	if info, err := kern.GetProcInfo(agent.PID); err == nil && (info.IsPaused || info.SuspendReason != "") {
		t.Errorf("agent was paused: %+v", info)
	}
}
