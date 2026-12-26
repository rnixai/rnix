//go:build unix

package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rnixai/rnix/vfs"
)

const mockHandshake = `
read req
echo '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2024-11-05","capabilities":{},"serverInfo":{"name":"mock","version":"1.0.0"}}}'
read notif
`

const mockAnswerLoop = `
while IFS= read -r line; do
  id="${line#*\"id\":}"
  id="${id%%,*}"
  id="${id%%\}*}"
  echo "{\"jsonrpc\":\"2.0\",\"id\":${id},\"result\":{\"ok\":true}}"
done
`

// mockAwaitCall answers list requests until a tools/call arrives; its id is $id.
const mockAwaitCall = `
while IFS= read -r line; do
  id="${line#*\"id\":}"
  id="${id%%,*}"
  id="${id%%\}*}"
  case "$line" in *tools/call*) break;; esac
  echo "{\"jsonrpc\":\"2.0\",\"id\":${id},\"result\":{}}"
done
`

// bigParams does not fit into a pipe.
var bigParams = json.RawMessage(`{"text":"` + strings.Repeat("x", 1<<20) + `"}`)

func startMock(t *testing.T, cfg TransportConfig, script string, args ...string) *StdioTransport {
	t.Helper()
	cfg.Command, cfg.Args = "bash", append([]string{"-c", script, "mock"}, args...)
	cfg.TimeoutMillis = 3000
	tr := NewStdioTransport(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := tr.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	return tr
}

// inTime fails the test if fn does not return soon.
func inTime(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not return", what)
	}
}

func TestCall_ServerThatDoesNotRead(t *testing.T) {
	// Only the first instance hangs.
	script := mockHandshake + `[ -e "$1" ] || { touch "$1"; sleep 100; }` + mockAnswerLoop
	for name, cancelAfter := range map[string]time.Duration{"request timeout": 0, "canceled call": 100 * time.Millisecond} {
		t.Run(name, func(t *testing.T) {
			tr := startMock(t, TransportConfig{RequestTimeout: 700 * time.Millisecond, ReconnectPolicy: fastBackoff(3)}, script, filepath.Join(t.TempDir(), "started"))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if cancelAfter > 0 {
				time.AfterFunc(cancelAfter, cancel)
			}
			inTime(t, "Call", func() {
				if _, err := tr.Call(ctx, "tools/call", bigParams); err == nil {
					t.Error("the call succeeded")
				}
			})
			if tr.Status() != vfs.MCPStatusError {
				t.Errorf("status = %v", tr.Status())
			}
			// Small on purpose: bash reads a pipe byte by byte, too slowly for
			// a large request to fit into the short timeout on a busy machine.
			inTime(t, "the next Call", func() {
				if res, err := tr.Call(context.Background(), "tools/call", json.RawMessage(`{}`)); err != nil || !strings.Contains(string(res), "ok") {
					t.Errorf("next call: %s, %v", res, err)
				}
			})
		})
	}
}

func TestClose_EndsCallInProgress(t *testing.T) {
	for name, params := range map[string]json.RawMessage{"writing": bigParams, "waiting for the answer": nil} {
		t.Run(name, func(t *testing.T) {
			tr := startMock(t, TransportConfig{RequestTimeout: time.Minute}, mockHandshake+"sleep 100")
			result := make(chan error, 1)
			go func() {
				_, err := tr.Call(context.Background(), "tools/call", params)
				result <- err
			}()
			time.Sleep(200 * time.Millisecond)
			inTime(t, "Close", func() { _ = tr.Close() })
			inTime(t, "Call", func() {
				if err := <-result; err == nil {
					t.Error("the call succeeded")
				}
			})
		})
	}
}

func TestClose_DuringReconnectStartsNoServer(t *testing.T) {
	tr := startMock(t, TransportConfig{ReconnectPolicy: ReconnectPolicy{MaxRetries: 3, Backoff: []time.Duration{500 * time.Millisecond}}}, mockHandshake+mockAnswerLoop)
	pid := tr.lastChildPID.Load()
	result := make(chan error, 1)
	go func() { result <- tr.reconnect(context.Background()) }()
	time.Sleep(100 * time.Millisecond)
	_ = tr.Close()
	inTime(t, "reconnect", func() {
		if err := <-result; err == nil {
			t.Error("reconnected after Close")
		}
	})
	if got := tr.lastChildPID.Load(); got != pid {
		t.Errorf("server %d was started after Close", got)
	}
	if tr.Status() != vfs.MCPStatusDisconnected {
		t.Errorf("status = %v", tr.Status())
	}
}

func TestCall_OverlongResponseFailsOnlyThatCall(t *testing.T) {
	script := mockHandshake + mockAwaitCall + `
printf '{"result":{"content":[{"type":"text","text":"'
head -c 18000000 /dev/zero | tr '\0' x
printf '"}]},"jsonrpc":"2.0","id":%s}\n' $id` + mockAnswerLoop
	tr := startMock(t, TransportConfig{MaxOutputBytes: 1024}, script)
	pid := tr.lastChildPID.Load()
	if _, err := tr.Call(context.Background(), "tools/call", nil); err == nil || !strings.Contains(err.Error(), "max_output_bytes") {
		t.Errorf("err = %v", err)
	}
	if res, err := tr.Call(context.Background(), "tools/call", nil); err != nil || !strings.Contains(string(res), "ok") {
		t.Errorf("next call: %s, %v", res, err)
	}
	if tr.lastChildPID.Load() != pid {
		t.Error("the server was restarted")
	}
}

func TestCall_AnswersServerRequests(t *testing.T) {
	// The requests carry the id of the pending call, and are not its answer.
	script := mockHandshake + mockAwaitCall + `
echo '{"jsonrpc":"2.0","id":'$id',"method":"ping"}'
read -r a
echo '{"jsonrpc":"2.0","id":'$id',"method":"roots/list"}'
read -r b
echo "{\"jsonrpc\":\"2.0\",\"id\":$id,\"result\":[$a,$b]}"
sleep 100`
	tr := startMock(t, TransportConfig{RequestTimeout: 5 * time.Second}, script)
	raw, err := tr.Call(context.Background(), "tools/call", nil)
	if err != nil {
		t.Fatal(err)
	}
	var replies []struct {
		ID     int
		Result json.RawMessage
		Error  *jsonRPCError
	}
	if err := json.Unmarshal(raw, &replies); err != nil || len(replies) != 2 {
		t.Fatalf("%s: %v", raw, err)
	}
	if string(replies[0].Result) != "{}" || replies[0].ID != replies[1].ID {
		t.Errorf("reply to ping: %s", raw)
	}
	if replies[1].Error == nil || replies[1].Error.Code != -32601 {
		t.Errorf("reply to roots/list: %s", raw)
	}
}

func TestReadLine(t *testing.T) {
	long := strings.Repeat("a", 3000) + strings.Repeat("b", 100000)
	br := bufio.NewReaderSize(strings.NewReader("one\n"+long+"\n\n12345\nlast"), 16)
	for _, want := range []struct {
		line string
		size int64
	}{{"one", 3}, {long[:edgeBytes] + long[len(long)-edgeBytes+1:], int64(len(long))}, {"", 0}, {"12345", 5}, {"last", 4}} {
		line, size, err := readLine(br, 5)
		if err != nil || size != want.size {
			t.Fatalf("got %d bytes, %v; want %d", size, err, want.size)
		}
		if size <= 5 && string(line) != want.line {
			t.Errorf("got %q, want %q", line, want.line)
		}
		if size > 5 && (len(line) > 2*edgeBytes || !strings.HasSuffix(string(line), "bbb")) {
			t.Errorf("kept %d bytes", len(line))
		}
	}
	if _, _, err := readLine(br, 5); err == nil {
		t.Error("no error at the end")
	}
	for line, want := range map[string]int64{
		`{"jsonrpc":"2.0","id":7,"result":{"te`: 7,
		`{"id": 8, "result":`:                   8,
		`xt"}]},"jsonrpc":"2.0","id":9}`:        9,
		`xt"}]},"id":10,"jsonrpc":"2.0"}`:       10,
		`{"result":{"id":3,"x`:                  0,
	} {
		if got := responseIDAtEdge([]byte(line)); got != want {
			t.Errorf("%s: id %d, want %d", line, got, want)
		}
	}
}
