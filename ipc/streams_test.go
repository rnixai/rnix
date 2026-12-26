package ipc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/kernel"
	"github.com/rnixai/rnix/vfs"
)

func runningProcess(t *testing.T, srv *Server) *kernel.Process {
	t.Helper()
	proc := kernel.NewProcess(0, "stream test", nil)
	_ = proc.Start()
	srv.kern.AddProcess(proc)
	return proc
}

// finishedProcess records a finished process on disk and returns its directory.
func finishedProcess(t *testing.T, srv *Server, pid types.PID) string {
	t.Helper()
	_, base := kernel.TestSetupDataDir(t, srv.kern)
	if err := kernel.SaveProcInfo(base, vfs.ProcInfo{PID: pid, UUID: testUUID, State: types.StateDead, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := srv.kern.LoadHistory(); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(base, "steps", testUUID)
}

// Somebody who attaches late sees the latest events, and that some are missing.
func TestAttachDebug_LateAttachShowsGapAndNewest(t *testing.T) {
	srv, sock, _ := setupTestServer(t)
	proc := runningProcess(t, srv)
	const emitted = 1000
	for i := range emitted {
		srv.kern.EmitScriptEvent(proc, "Tick", map[string]any{"i": i})
	}

	events := make(chan SyscallEventWire, 2*emitted)
	c := dialClient(t, sock)
	go func() { _ = c.AttachDebug(proc.PID, func(e SyscallEventWire) { events <- e }) }()
	next := func() SyscallEventWire {
		select {
		case e := <-events:
			return e
		case <-time.After(10 * time.Second):
			t.Fatal("no event")
			return SyscallEventWire{}
		}
	}
	gap := next()
	missing, _ := gap.Args["count"].(float64)
	if gap.Syscall != eventsDropped || missing == 0 {
		t.Fatalf("first event = %+v, want the number of missing events", gap)
	}
	var last SyscallEventWire
	for range emitted - int(missing) {
		last = next()
	}
	if last.Args["i"] != float64(emitted-1) {
		t.Errorf("last event = %+v, want the newest", last)
	}
}

// The handler of a client that has gone must not go on taking events that the next
// client is waiting for.
func TestAttachDebug_EndsWithClient(t *testing.T) {
	srv, sock, _ := setupTestServer(t)
	proc := runningProcess(t, srv)
	first := dial(t, sock)
	if resp := sendRequest(t, first, MethodAttachDebug, AttachDebugRequest{PID: proc.PID}); !resp.OK {
		t.Fatalf("attach: %+v", resp.Error)
	}
	first.Close()
	time.Sleep(200 * time.Millisecond)

	srv.kern.EmitScriptEvent(proc, "Tick", nil)
	got := make(chan string, 1)
	c := dialClient(t, sock)
	go func() { _ = c.AttachDebug(proc.PID, func(e SyscallEventWire) { got <- e.Syscall }) }()
	select {
	case name := <-got:
		if name != "Tick" {
			t.Errorf("event = %q", name)
		}
	case <-time.After(10 * time.Second):
		t.Error("the event went to the client that had disconnected")
	}
}

func TestAttach_DoesNotBlockShutdown(t *testing.T) {
	srv, sock, _ := setupTestServer(t)
	proc := runningProcess(t, srv)
	for _, method := range []Method{MethodAttachDebug, MethodAttachLog} {
		if resp := sendRequest(t, dial(t, sock), method, AttachDebugRequest{PID: proc.PID}); !resp.OK {
			t.Fatalf("%s: %+v", method, resp.Error)
		}
	}
	srv.Shutdown()
	done := make(chan struct{})
	go func() { srv.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Error("the server waits for clients that only watch")
	}
}

func TestAttachDebug_FinishedProcessReplaysRecord(t *testing.T) {
	srv, sock, _ := setupTestServer(t)
	dir := finishedProcess(t, srv, 4242)
	c := dialClient(t, sock)
	if err := c.AttachDebug(4242, nil); err == nil {
		t.Error("attach succeeded without any events")
	}

	var record strings.Builder
	for i := range 500 {
		fmt.Fprintf(&record, `{"ts_ms":%d,"pid":4242,"syscall":"Tick","dur_ms":1}`+"\n", i)
	}
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(record.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	var stamps []int64
	if err := dialClient(t, sock).AttachDebug(4242, func(e SyscallEventWire) { stamps = append(stamps, e.TimestampMs) }); err != nil {
		t.Fatal(err)
	}
	if len(stamps) != 500 || stamps[0] != 0 || stamps[499] != 499 {
		t.Errorf("got %d events", len(stamps))
	}
}

func TestAttachDebug_LostDaemonIsAnError(t *testing.T) {
	listener, err := net.Listen("unix", filepath.Join(t.TempDir(), "d.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		var req Request
		_ = json.NewDecoder(conn).Decode(&req)
		writeResponse(conn, Response{OK: true})
		conn.Close()
	}()
	if err := dialClient(t, listener.Addr().String()).AttachDebug(1, nil); err == nil {
		t.Error("a stream cut in the middle counts as finished")
	}
}

// Two log entries of the same millisecond are two entries.
func TestAttachLog_KeepsEntriesOfTheSameMillisecond(t *testing.T) {
	srv, sock, _ := setupTestServer(t)
	proc := runningProcess(t, srv)
	replayed := types.LogEntry{Timestamp: 5*time.Millisecond + 100, PID: proc.PID, Content: "first"}
	proc.AppendLogHistory(replayed)
	proc.LogChan <- replayed
	proc.LogChan <- types.LogEntry{Timestamp: 5*time.Millisecond + 200, PID: proc.PID, Content: "second"}

	got := make(chan string, 4)
	c := dialClient(t, sock)
	go func() { _ = c.AttachLog(proc.PID, func(e LogEntryWire) { got <- e.Content }) }()
	for _, want := range []string{"first", "second"} {
		select {
		case content := <-got:
			if content != want {
				t.Errorf("entry = %q, want %q", content, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("entry %q is missing", want)
		}
	}
}

// All records together may exceed what a client accepts as one message.
func TestStreamRawCapture_LargeRecording(t *testing.T) {
	srv, sock, _ := setupTestServer(t)
	dir := finishedProcess(t, srv, 4242)
	saved := maxMessageBytes
	maxMessageBytes = 1 << 20
	defer func() { maxMessageBytes = saved }()
	const records, size = 14, 100 << 10 // 1.4 MB
	var record bytes.Buffer
	body := strings.Repeat("x", size)
	for i := range records {
		line, _ := json.Marshal(vfs.RawCapture{Step: i + 1, Kind: "api", Response: map[string]any{"body": body}})
		record.Write(line)
		record.WriteByte('\n')
	}
	record.WriteString("{broken\n")
	if err := os.WriteFile(filepath.Join(dir, "raw.jsonl"), record.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	var steps []int
	collect := func(rec vfs.RawCapture) {
		if got, _ := rec.Response["body"].(string); len(got) != size {
			t.Errorf("step %d: body of %d bytes", rec.Step, len(got))
		}
		steps = append(steps, rec.Step)
	}
	parseErrors, err := dialClient(t, sock).StreamRawCapture(4242, "", 0, collect)
	if err != nil || parseErrors != 1 || len(steps) != records || steps[records-1] != records {
		t.Errorf("steps %v, %d parse errors, err = %v", steps, parseErrors, err)
	}
	steps = nil
	if _, err := dialClient(t, sock).StreamRawCapture(4242, "", 3, collect); err != nil || len(steps) != 1 || steps[0] != 3 {
		t.Errorf("single step: %v, err = %v", steps, err)
	}
}

func TestGetRawCapture_ReportsReadErrors(t *testing.T) {
	srv, sock, _ := setupTestServer(t)
	dir := finishedProcess(t, srv, 4242)
	if _, err := dialClient(t, sock).GetRawCapture(4242, "", 0); err != nil {
		t.Errorf("no recording is not an error: %v", err)
	}
	// A directory opens, but cannot be read.
	if err := os.Mkdir(filepath.Join(dir, "raw.jsonl"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, step := range []int{0, 1} {
		if _, err := dialClient(t, sock).GetRawCapture(4242, "", step); err == nil {
			t.Errorf("step %d: an unreadable recording looks empty", step)
		}
		if _, err := dialClient(t, sock).StreamRawCapture(4242, "", step, func(vfs.RawCapture) {}); err == nil {
			t.Errorf("step %d: an unreadable recording looks empty when streamed", step)
		}
	}
}

type blockingTransport struct {
	mcpTestStubTransport
	started, stopped chan struct{}
}

func (b *blockingTransport) Connect(ctx context.Context) error {
	close(b.started)
	<-ctx.Done()
	close(b.stopped)
	return ctx.Err()
}

func TestMCPTest_StopsWithClient(t *testing.T) {
	client, kern, _, _ := setupResumeIPCTest(t)
	transport := &blockingTransport{started: make(chan struct{}), stopped: make(chan struct{})}
	kern.SetMCPRegistry(map[string]vfs.MCPConfig{"slow": {ServerName: "slow", Command: "x"}})
	kern.SetTransportFactory(func(vfs.MCPConfig) (vfs.MCPTransport, error) { return transport, nil })
	go func() { _, _ = client.MCPTest("slow") }()
	<-transport.started
	client.Close()
	select {
	case <-transport.stopped:
	case <-time.After(5 * time.Second):
		t.Error("the probe goes on after the client has left")
	}
}

func TestTryConnect_HungDaemon(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "d.sock")
	listener, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close() // accepts (in the backlog) but never answers
	saved := pingTimeout
	pingTimeout = 100 * time.Millisecond
	defer func() { pingTimeout = saved }()

	done := make(chan error, 1)
	go func() { _, err := tryConnect(sock); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("connected to a daemon that does not answer")
		}
	case <-time.After(10 * time.Second):
		t.Error("the command hangs with the daemon")
	}
}

func TestRotateLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon-stderr.log")
	rotateLog(path, 10) // no file yet
	for _, content := range []string{"short", "long enough 1", "long enough 2"} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		rotateLog(path, 10)
		if _, err := os.Stat(path); (err == nil) != (content == "short") {
			t.Errorf("%q: log still in place = %v", content, err == nil)
		}
	}
	if data, _ := os.ReadFile(path + ".1"); string(data) != "long enough 2" {
		t.Errorf("rotated log = %q", data)
	}
}

func TestExecScript_UsesClientEnvironment(t *testing.T) {
	srv, sock, _ := setupTestServer(t)
	srv.SetGlobalConfig(&config.GlobalConfig{})
	project := t.TempDir()
	if err := os.Mkdir(filepath.Join(project, ".rnix"), 0o755); err != nil {
		t.Fatal(err)
	}
	resp := sendRequest(t, dial(t, sock), MethodExecScript, ExecScriptRequest{
		Script: `spawn "hi"`, ProjectDir: project, RnixEnv: "../bad",
	})
	if resp.OK || resp.Error == nil || !strings.Contains(resp.Error.Message, "RNIX_ENV") {
		t.Errorf("error = %+v, want the client's RNIX_ENV to be used", resp.Error)
	}
}

func TestGetProcDetail_CountsMessages(t *testing.T) {
	srv, sock, ctxMgr := setupTestServer(t)
	proc := runningProcess(t, srv)
	cid, err := ctxMgr.CtxAlloc(0)
	if err != nil {
		t.Fatal(err)
	}
	proc.CtxID = cid
	for range 3 {
		if err := ctxMgr.AppendMessage(cid, "user", "hello"); err != nil {
			t.Fatal(err)
		}
	}
	resp := sendRequest(t, dial(t, sock), MethodGetProcDetail, GetProcDetailRequest{PID: proc.PID})
	var detail GetProcDetailResponse
	if err := json.Unmarshal(resp.Payload, &detail); err != nil {
		t.Fatal(err)
	}
	if detail.ContextStats.MessageCount != 3 {
		t.Errorf("message count = %d, want 3", detail.ContextStats.MessageCount)
	}
}

// A line read while it is being written is read again, not skipped.
func TestStepIndexCache_HalfWrittenLine(t *testing.T) {
	const (
		one   = `{"o":0,"s":1,"a":"tool_call"}` + "\n"
		two   = `{"o":100,"s":2,"a":"tool_call"}` + "\n"
		three = `{"o":200,"s":3,"a":"complete"}` + "\n"
	)
	s := &Server{idxCache: make(map[string]*idxCacheState)}
	path := filepath.Join(t.TempDir(), "steps.idx")
	cs := &idxCacheState{last: map[int]kernel.StepIdxEntry{}}
	for _, content := range []string{one + two[:12], one + two + three} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		n, err := s.mergeIdxAppend(cs, path, cs.idxSize, true)
		if err != nil {
			t.Fatal(err)
		}
		cs.idxSize += n
	}
	if fmt.Sprint(cs.order) != "[1 2 3]" || cs.parseErrors != 0 {
		t.Errorf("steps %v, %d parse errors", cs.order, cs.parseErrors)
	}
	if got := completeSize(path); got != int64(len(one+two+three)) {
		t.Errorf("completeSize = %d", got)
	}
	_ = os.WriteFile(path, []byte(one+two[:12]), 0o600)
	if got := completeSize(path); got != -1 {
		t.Errorf("completeSize of a half-written file = %d, want -1", got)
	}
}

// A scan that ran while the file grew belongs to neither size and is not kept.
func TestStepIndexCache_FileGrewDuringScan(t *testing.T) {
	s := &Server{idxCache: make(map[string]*idxCacheState)}
	path := filepath.Join(t.TempDir(), "steps.jsonl")
	if err := os.WriteFile(path, []byte("{}\n{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.backfillIdxCache(path, nil, 1, 0, 3)
	if len(s.idxCache) != 0 {
		t.Error("cached a scan of the shorter file")
	}
	s.backfillIdxCache(path, nil, 2, 0, 6)
	if len(s.idxCache) != 1 {
		t.Error("a complete scan is not cached")
	}
}

func TestAttachDebug_FollowsResumedProcess(t *testing.T) {
	driver := newKillableDriver(false)
	sock, kern, _, _ := setupInterruptE2E(t, driver)
	pid := spawnAndAwaitStream(t, kern, driver, "follow me")

	pids := make(chan types.PID, 1000)
	watcher := dialClient(t, sock)
	go func() { _ = watcher.AttachDebug(pid, func(e SyscallEventWire) { pids <- e.PID }) }()
	proc, _ := kern.GetProcess(pid)
	if _, err := dialClient(t, sock).Suspend(pid); err != nil {
		t.Fatal(err)
	}
	resumed, err := dialClient(t, sock).Resume(proc.UUID)
	if err != nil {
		t.Fatal(err)
	}
	for timeout := time.After(10 * time.Second); ; {
		select {
		case got := <-pids:
			if got == resumed.PID {
				return
			}
		case <-timeout:
			t.Fatalf("no event of the resumed process (PID %d, was %d)", resumed.PID, pid)
		}
	}
}
