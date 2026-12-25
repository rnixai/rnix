package ipc

import (
	"bufio"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	rnixctx "github.com/rnixai/rnix/context"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/kernel"
	"github.com/rnixai/rnix/vfs"
)

func readLine(t *testing.T, sc *bufio.Scanner, into any) bool {
	t.Helper()
	if !sc.Scan() {
		return false
	}
	if err := json.Unmarshal(sc.Bytes(), into); err != nil {
		t.Fatalf("%v: %.200s", err, sc.Text())
	}
	return true
}

// A client that reads slowly may miss progress, but never the result.
func TestSpawnStream_SlowClientStillGetsTheResult(t *testing.T) {
	llmFile := &mockLLMFile{readData: []byte(`{"content":"done"}`)}
	reg := vfs.NewDeviceRegistry()
	_ = reg.Register("/dev/llm/claude", func(string, vfs.OpenFlag, string) (vfs.VFSFile, error) { return llmFile, nil })
	srv := NewServer(nil, nil, "test", "", "")
	kern := kernel.NewKernel(vfs.NewVFS(reg), rnixctx.NewManager(), srv.CallbackMux())
	srv.kern = kern
	sock := filepath.Join(t.TempDir(), "s.sock")
	if err := srv.ListenAndServe(sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Shutdown(); srv.Wait(); kern.Shutdown() })
	reached, release := llmFile.parkOnWrite()

	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	payload, _ := json.Marshal(SpawnRequest{Intent: "work"})
	if err := json.NewEncoder(conn).Encode(Request{Method: MethodSpawn, Payload: payload}); err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(conn)
	sc.Buffer(nil, 1<<20)
	var resp Response
	if !readLine(t, sc, &resp) || !resp.OK {
		t.Fatalf("spawn: %+v", resp)
	}
	var spawned SpawnResponse
	_ = json.Unmarshal(resp.Payload, &spawned)
	waitForReached(t, reached, 5*time.Second, "LLM write")
	proc, _ := kern.GetProcess(spawned.PID)

	// More output than the socket and the event buffer hold together.
	big := strings.Repeat("x", 16<<10)
	for range 300 {
		srv.callbackMux.OnStepComplete(spawned.PID, 1, "text", big, false, 1)
		time.Sleep(time.Millisecond / 5)
	}
	close(release)
	for proc.GetState() == types.StateRunning {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond) // the completion is on its way to the client

	for {
		var ev StreamEvent
		if !readLine(t, sc, &ev) {
			t.Fatalf("stream ended without a completion: %v", sc.Err())
		}
		if ev.Type == StreamComplete {
			return
		}
	}
}

func TestServer_HandlerPanicOnlyClosesTheConnection(t *testing.T) {
	srv := NewServer(nil, nil, "test", "", "") // without a kernel every request that needs one panics
	srv.idleTimer = time.NewTimer(time.Hour)
	client, server := net.Pipe()
	srv.wg.Add(1)
	go srv.handleConn(server)
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	if err := json.NewEncoder(client).Encode(Request{Method: MethodListProcs}); err != nil {
		t.Fatal(err)
	}
	if n, err := client.Read(make([]byte, 1)); err == nil {
		t.Errorf("read %d bytes, want a closed connection", n)
	}
	srv.wg.Wait()
}

func TestServer_OversizedRequestGetsAnAnswer(t *testing.T) {
	_, sock, _ := setupTestServer(t)
	c, err := Dial(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, err = c.call(MethodSpawn, SpawnRequest{Intent: strings.Repeat("x", 3<<20)})
	if err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("err = %v, want one that names the size limit", err)
	}
}
