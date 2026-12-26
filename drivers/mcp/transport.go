package mcp

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/rnixai/rnix/internal/childenv"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/internal/xsync"
	"github.com/rnixai/rnix/vfs"
)

// gracefulShutdownTimeout is the SIGTERM-to-SIGKILL escalation budget for
// transport.Close (Story 48.2 AC4). Kept package-level (not configurable) by
// design — Story 48.6 added per-server mount/request timeout + output config
// (TransportConfig.{MountTimeout,RequestTimeout,MaxOutputBytes}), but the Close
// escalation budget intentionally stays a single global. var (not const) only
// so tests that must sleep through the full escalation window can inject a
// short value (like nowFunc below); production code never mutates it.
var gracefulShutdownTimeout = 5 * time.Second

// Story 48.5 health-check tuning. Package-level (the per-server knobs
// added by Story 48.6 cover mount/request timeout + output size, not these L2
// internals). l2IdleThreshold is the idle window after which the next
// Call runs an L2 readiness ping; l2PingTimeout bounds that ping so a hung-but-
// alive child cannot stall the call. stderrRingCapacity bounds the captured
// stderr ring buffer (AC4: "保留最近 256 行").
//
// l2PingTimeout is a var for the same test-injection reason as
// gracefulShutdownTimeout above; production code never mutates it.
var l2PingTimeout = 2 * time.Second

const (
	l2IdleThreshold    = 30 * time.Second
	stderrRingCapacity = 256
	// stderrMaxLineBytes caps a single captured stderr line. An oversized line
	// (e.g. a multi-MB stack dump) is truncated to this length rather than
	// permanently stopping the stderr pump ([Review][Patch] P5).
	stderrMaxLineBytes = 256 * 1024
)

// nowFunc is the injectable clock for L2 idle-window math. Tests swap it to
// jump past l2IdleThreshold without real sleeps (Story 48.5 §易错点 6 / 测试策略).
var nowFunc = time.Now

// TransportConfig holds configuration for creating a StdioTransport.
type TransportConfig struct {
	Command       string
	Args          []string
	Env           []string
	TimeoutMillis int64
	WorkDir       string
	// ReconnectPolicy governs the L2-triggered backoff reconnect (Story 48.5
	// AC3). Zero value → production defaults (3 retries, 1s/2s/4s backoff).
	ReconnectPolicy ReconnectPolicy

	// Per-server timeout / output knobs (Story 48.6 FR-48-S8). Zero values are
	// backfilled with package defaults by NewStdioTransport so a transport built
	// outside the mcp.yaml path (probe / resume) is never handed a 0 timeout.
	//   - MountTimeout: carried for completeness; the Connect budget is enforced
	//     by the MountManager's ctx (vfs/mount.go), this is the defensive copy.
	//   - RequestTimeout: bounds a single tools/call stdout read (requestLocked).
	//   - MaxOutputBytes: caps a tools/call result; oversized results are
	//     truncated and a warning pushed to the stderr ring.
	MountTimeout   time.Duration
	RequestTimeout time.Duration
	MaxOutputBytes int64
}

// jsonRPCRequest is the JSON-RPC 2.0 request envelope.
type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// jsonRPCResponse is the JSON-RPC 2.0 response envelope.
type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

// jsonRPCError is the JSON-RPC 2.0 error object.
type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// StdioTransport communicates with an MCP server via stdin/stdout of a child process.
type StdioTransport struct {
	config    TransportConfig
	cmd       *exec.Cmd
	stdin     chan outMessage // to writeLoop, the only writer of the pipe
	mu        sync.Mutex
	connected bool
	closed    bool // Story 48.2 AC3: idempotent Close gate
	broken    bool // the pipes of the current child are unusable; the next Call restarts it

	// closing is closed when Close begins. Everything that waits while holding mu,
	// and the reconnect backoff, gives up then.
	closing     chan struct{}
	closingOnce sync.Once
	nextID    atomic.Int64
	// lastChildPID retains the PID of the most recently Started child (set
	// just after cmd.Start, before initialize). Exposed via atomic so external
	// observers — chiefly Story 48.2 AC5 tests that need to verify process
	// group cleanup AFTER Connect has cleared t.cmd — can read it lock-free.
	// PID 0 means "never Started a child". Story 48.5 L1 uses it as the
	// liveness probe target; reconnect updates it on each re-exec.
	lastChildPID atomic.Int64

	// --- Story 48.5 authoritative health/status state (all atomic so the
	// read-only accessors below never contend with Call/reconnect) ---
	status         atomic.Int32 // vfs.MCPStatus
	lastCall       atomic.Int64 // Unix-nano of the last successful Call (L2 idle math)
	lastCheck      atomic.Int64 // Unix-nano of the last successful L2 ping (0 = never)
	reconnectCount atomic.Int64 // monotonic count of successful reconnects
	toolCount      atomic.Int64 // cached tools/list count (refreshed on connect/reconnect)
	resourceCount  atomic.Int64 // cached resources/list count

	// stderrBuf captures the child's stderr (AC4). It is a TRANSPORT field, not
	// a cmd field, so it survives reconnect (history retained + new lines
	// appended). Each Connect/reconnect spawns a fresh pump goroutine bound to
	// the new cmd's StderrPipe, all writing into this one buffer.
	stderrBuf *xsync.RingBuffer[string]

	// respCh / readDone implement the single-reader pump (Story 48.5). Exactly
	// ONE goroutine ever scans a given stdout scanner (readLoop), pushing each
	// response line onto respCh; callers consume via readResponseLocked with an
	// optional timeout. This is what makes the L2 ping / tools-list refresh
	// timeout-safe WITHOUT spawning competing Scan goroutines on one scanner
	// (the bug a naive per-call timeout goroutine would cause). readDone is
	// closed on teardown so a reader blocked sending an unconsumed line exits.
	respCh   chan readResult
	readDone chan struct{}
}

// readResult is one response line (or terminal error) from the stdout reader
// pump. id is the parsed JSON-RPC response id used to correlate the line with
// the request that asked for it ([Review][Patch] P1).
type readResult struct {
	data []byte
	id   int64
	err  error
	// oneMessage marks an error about a single message; if id is 0 it is not known
	// which request the message answers. Other errors end the reader.
	oneMessage bool
}

// NewStdioTransport creates a new StdioTransport with the given configuration.
// Zero-value per-server knobs are backfilled with package defaults (Story 48.6
// §易错点 5 / Task 1.5) so probe / resume paths that bypass mcp.yaml never get a
// "0 = instant timeout / no output" surprise.
func NewStdioTransport(config TransportConfig) *StdioTransport {
	if config.MountTimeout <= 0 {
		config.MountTimeout = defaultMountTimeout
	}
	if config.RequestTimeout <= 0 {
		config.RequestTimeout = defaultRequestTimeout
	}
	if config.MaxOutputBytes <= 0 {
		config.MaxOutputBytes = defaultMaxOutputBytes
	}
	t := &StdioTransport{
		config:    config,
		closing:   make(chan struct{}),
		stderrBuf: xsync.NewRingBuffer[string](stderrRingCapacity),
	}
	t.status.Store(int32(vfs.MCPStatusDisconnected))
	return t
}

// Connect starts the MCP server process and performs the initialize handshake.
func (t *StdioTransport) Connect(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.config.Command == "" {
		return fmt.Errorf("empty command")
	}

	if err := t.startProcessLocked(ctx); err != nil {
		// Story 48.2 Task 2.4 / AC5: reuse closeProcess so Connect failure runs
		// the process-group SIGTERM → SIGKILL cleanup (instead of a single-PID
		// Kill that leaks orphan grandchildren). closeProcessLocked sets
		// t.closed=true, which is correct for a transport that never came up.
		_ = t.closeProcessLocked()
		return err
	}

	t.connected = true
	t.status.Store(int32(vfs.MCPStatusConnected))
	// Seed lastCall so the first in-window Call skips L2 (zero-overhead
	// fast-path, Story 48.5 AC6). Best-effort tools/resources refresh.
	t.lastCall.Store(nowFunc().UnixNano())
	t.refreshCountsLocked(ctx)
	return nil
}

var envRef = regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_]*\}`)

// expandEnvRefs replaces ${NAME} with the daemon's variable of that name. A bare
// $NAME is left alone: it occurs in passwords.
func expandEnvRefs(s string) string {
	return envRef.ReplaceAllStringFunc(s, func(ref string) string {
		return os.Getenv(ref[2 : len(ref)-1])
	})
}

// startProcessLocked launches the child, wires stdin/stdout/stderr, starts the
// single-reader stdout pump, and runs the MCP initialize handshake. Caller MUST
// hold t.mu.
//
// The child is started with exec.Command — NOT exec.CommandContext(ctx) — so
// its lifetime is governed by Close/teardown (SIGTERM → SIGKILL), not by the
// per-call connect ctx. Binding it to ctx would (a) kill the server the moment
// a caller cancels the connect ctx after Connect returns (Story 48.5
// connectMock does exactly this) and (b) collapse Close's graceful SIGTERM
// window into an immediate ctx-driven Kill. The connect ctx still bounds the
// handshake itself via the read timeout below, preserving the mount timeout
// (NFR25 ≤ 500ms). On failure t.cmd is left populated so the caller's cleanup
// path tears the half-started process down — startProcessLocked itself does not
// decide closed vs reconnectable, keeping it reusable by Connect and reconnect.
func (t *StdioTransport) startProcessLocked(ctx context.Context) error {
	cmd := exec.Command(t.config.Command, t.config.Args...)
	// The configured variables come on top: without PATH and HOME most servers
	// (npx, uvx) do not even start. rnix's own API keys are not passed on; a server
	// that needs one names it in its env, as in OPENAI_API_KEY: ${OPENAI_API_KEY}.
	cmd.Env = childenv.Environ()
	for _, kv := range t.config.Env {
		cmd.Env = append(cmd.Env, expandEnvRefs(kv))
	}
	if t.config.WorkDir != "" {
		cmd.Dir = t.config.WorkDir
	}

	// Story 48.2 Task 4.1: apply Setpgid (+ Pdeathsig on Linux) before Start so
	// the kernel honors it at fork time. Reused on every reconnect (AC3).
	applyProcessGroupIsolation(cmd)

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("stdin pipe: %w", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("stdout pipe: %w", err)
	}
	// Story 48.5 AC4: capture stderr. We use our OWN os.Pipe (not
	// cmd.StderrPipe) so cmd.Wait — launched concurrently on teardown — never
	// races the pump by closing the pipe out from under it (the cmd.StderrPipe
	// contract forbids Wait before reads complete) ([Review][Patch] P2). Must be
	// wired BEFORE Start.
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("stderr pipe: %w", err)
	}
	cmd.Stderr = stderrW

	if err := cmd.Start(); err != nil {
		_ = stderrR.Close()
		_ = stderrW.Close()
		return fmt.Errorf("start process: %w", err)
	}
	// Close the parent's write end; the child holds its own dup. This lets the
	// pump's read end EOF when the child exits.
	_ = stderrW.Close()

	t.cmd = cmd
	t.lastChildPID.Store(int64(cmd.Process.Pid))
	t.broken = false

	// Single-reader pump for THIS cmd (Story 48.5). Fresh channel + done so a
	// reconnect's reader is fully isolated from the previous one.
	ch := make(chan readResult, 16)
	done := make(chan struct{})
	t.respCh = ch
	t.readDone = done
	// Buffered for the replies of readLoop, which must not wait: a server that is
	// itself blocked writing to us would never read them.
	t.stdin = make(chan outMessage, 16)
	go writeLoop(stdinPipe, t.stdin, done)
	go t.readLoop(bufio.NewReaderSize(stdoutPipe, 64*1024), readLimit(t.config.MaxOutputBytes), t.stdin, ch, done)

	// Spawn the stderr pump for THIS cmd. It exits on pipe EOF when the child
	// dies/Close runs, so it never outlives the process (Story 48.5 §易错点 9).
	go t.pumpStderr(stderrR)

	if err := t.initialize(ctx, handshakeTimeout(ctx)); err != nil {
		return fmt.Errorf("initialize handshake: %w", err)
	}
	return nil
}

// handshakeTimeout derives the initialize read budget from the connect ctx
// deadline (preserving the mount timeout). Zero = block indefinitely (no
// deadline set), matching the pre-48.5 unbounded handshake read.
func handshakeTimeout(ctx context.Context) time.Duration {
	dl, ok := ctx.Deadline()
	if !ok {
		return 0
	}
	d := time.Until(dl)
	if d <= 0 {
		d = time.Millisecond
	}
	return d
}

// readSlack is how much more than max_output_bytes of a response is read. A
// result can only be shortened if it was read in full.
const readSlack = 16 * 1024 * 1024

func readLimit(maxOutputBytes int64) int64 { return maxOutputBytes + readSlack }

// readLoop is the SOLE reader of a given stdout pipe. It pushes each response
// line onto ch and exits on EOF (child death) or when done is closed (teardown
// while a send is pending). Exactly one readLoop runs per cmd (Story 48.5
// §易错点 9 — the race a per-call timeout goroutine would create).
//
// A line longer than limit is skipped, and the request it answers gets an error;
// later requests are not affected.
func (t *StdioTransport) readLoop(br *bufio.Reader, limit int64, stdin chan<- outMessage, ch chan readResult, done chan struct{}) {
	send := func(r readResult) bool {
		select {
		case ch <- r:
			return true
		case <-done:
			return false
		}
	}
	for {
		line, size, err := readLine(br, limit)
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = fmt.Errorf("unexpected EOF")
			}
			send(readResult{err: err})
			return
		}
		if size > limit {
			t.stderrBuf.Push(fmt.Sprintf("[mcp] WARN: skipped a message of %d bytes (limit %d)", size, limit))
			tooLong := fmt.Errorf("the response has %d bytes, more than the limit of %d; ask for less, or raise max_output_bytes in mcp.yaml", size, limit)
			if !send(readResult{id: responseIDAtEdge(line), oneMessage: true, err: tooLong}) {
				return
			}
			continue
		}
		if reply := serverRequestReply(line); reply != nil {
			select {
			case stdin <- outMessage{data: append(reply, '\n')}:
			default: // the server does not read its input
			}
			continue
		}
		// Correlate responses by JSON-RPC id. Request ids start at 1 (nextID),
		// so a line with id==0 is a notification (notifications/*), a server log
		// line, or non-JSON garbage — drop it here so it never fills respCh and
		// stalls the pump, and so a caller can never misattribute it to a
		// request ([Review][Patch] P1).
		var probe jsonRPCResponse
		if err := json.Unmarshal(line, &probe); err != nil || probe.ID == 0 {
			continue
		}
		if !send(readResult{data: line, id: probe.ID}) {
			return
		}
	}
}

// edgeBytes is how much of the start and end of an overlong line readLine keeps.
const edgeBytes = 1024

// readLine reads one line and returns it without its newline, and its length. Of
// a line longer than limit it returns only the start and the end.
func readLine(br *bufio.Reader, limit int64) ([]byte, int64, error) {
	var line, tail []byte
	var size int64
	for {
		chunk, err := br.ReadSlice('\n')
		size += int64(len(chunk))
		switch {
		case size <= limit+1: // the newline does not count
			line = append(line, chunk...)
		case tail == nil:
			tail = append(append([]byte{}, line[max(0, len(line)-edgeBytes):]...), chunk...)
			line = append([]byte{}, line[:min(len(line), edgeBytes)]...)
		default:
			tail = append(tail, chunk...)
		}
		tail = tail[max(0, len(tail)-edgeBytes):]
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil && (size == 0 || !errors.Is(err, io.EOF)) {
			return nil, 0, err
		}
		if n := len(chunk); n > 0 && chunk[n-1] == '\n' {
			size--
		}
		return bytes.TrimSuffix(append(line, tail...), []byte{'\n'}), size, nil
	}
}

var (
	idAtStart = regexp.MustCompile(`^\s*\{\s*(?:"jsonrpc"\s*:\s*"2\.0"\s*,\s*)?"id"\s*:\s*(\d+)\s*,`)
	idAtEnd   = regexp.MustCompile(`[,{]\s*"id"\s*:\s*(\d+)\s*(?:,\s*"jsonrpc"\s*:\s*"2\.0"\s*)?\}\s*$`)
)

// responseIDAtEdge finds the id of a response of which only the start and the end
// are known. It returns 0 if the id is at neither.
func responseIDAtEdge(line []byte) int64 {
	for _, re := range []*regexp.Regexp{idAtStart, idAtEnd} {
		if m := re.FindSubmatch(line); m != nil {
			id, _ := strconv.ParseInt(string(m[1]), 10, 64)
			return id
		}
	}
	return 0
}

// serverRequestReply returns the answer to a request made by the server, or nil if
// msg is not a request. rnix offers no client features, so apart from ping the
// answer is an error; without one the server might wait forever.
func serverRequestReply(msg []byte) []byte {
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if json.Unmarshal(msg, &req) != nil || req.Method == "" || len(req.ID) == 0 || string(req.ID) == "null" {
		return nil
	}
	reply := map[string]any{"jsonrpc": "2.0", "id": req.ID}
	if req.Method == "ping" {
		reply["result"] = map[string]any{}
	} else {
		reply["error"] = jsonRPCError{Code: -32601, Message: "method not supported: " + req.Method}
	}
	data, err := json.Marshal(reply)
	if err != nil {
		return nil
	}
	return data
}

// outMessage is a line for the child's stdin. result, if set, gets the outcome.
type outMessage struct {
	data   []byte
	result chan error
}

// writeLoop writes messages to a child's stdin until done is closed. If the child
// does not read, it blocks here and not under t.mu; killing the child ends that.
func writeLoop(w io.Writer, messages <-chan outMessage, done <-chan struct{}) {
	for {
		select {
		case m := <-messages:
			_, err := w.Write(m.data)
			if m.result != nil {
				m.result <- err
			}
		case <-done:
			return
		}
	}
}

// writeGrace is how long a canceled call lets its write finish. A line that is
// written in part makes the pipe unusable for everyone.
const writeGrace = 250 * time.Millisecond

var errTransportClosed = errors.New("transport closed")

// sendLocked writes one message to the child. If the child does not take it in
// time it is killed, and the next Call starts it again. timeout <= 0 means no
// limit besides ctx. Caller MUST hold t.mu.
func (t *StdioTransport) sendLocked(ctx context.Context, timeout time.Duration, msg any) error {
	if t.stdin == nil {
		return fmt.Errorf("not connected")
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	var timer <-chan time.Time
	if timeout > 0 {
		tm := time.NewTimer(timeout)
		defer tm.Stop()
		timer = tm.C
	}
	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}

	m := outMessage{data: append(data, '\n'), result: make(chan error, 1)}
	stdin, result := t.stdin, (<-chan error)(nil)
	var grace <-chan time.Time
	var cause error
	for {
		select {
		case stdin <- m:
			stdin, result = nil, m.result
			continue
		case err := <-result:
			if err != nil {
				t.breakLocked()
			}
			return cmp.Or(cause, err)
		case <-ctxDone:
			cause, ctxDone = ctx.Err(), nil
		case <-t.closing:
			return errTransportClosed // Close stops the child
		case <-timer:
			cause = fmt.Errorf("the server did not read the request within %v", timeout)
			t.breakLocked()
			return cause
		case <-grace:
			t.breakLocked()
			return cause
		}
		if grace == nil {
			tm := time.NewTimer(writeGrace)
			defer tm.Stop()
			grace = tm.C
		}
	}
}

// breakLocked gives up on the current child. Caller MUST hold t.mu.
func (t *StdioTransport) breakLocked() {
	t.broken = true
	t.status.Store(int32(vfs.MCPStatusError))
	if t.cmd != nil && t.cmd.Process != nil {
		_ = sendGroupSIGKILL(t.cmd)
	}
}

// readResponseLocked consumes response lines from the reader pump until one
// matches wantID, returning its payload. Lines whose id does not match wantID
// are stale/out-of-order replies (e.g. a timed-out ping reply that lands after
// we moved on) and are discarded ([Review][Patch] P1). wantID==0 accepts the
// next line regardless (callers that do not correlate).
//
// timeout <= 0 means no internal timer; ctx cancellation always unblocks the
// wait so a hung child can never pin t.mu past the caller's ctx deadline
// ([Review][Patch] P6). A positive timeout additionally bounds the wait (L2
// ping / tools-list refresh). Caller MUST hold t.mu. On timeout/cancel the
// pending line stays queued in the pump (or is discarded when the transport
// reconnects and abandons the channel) — no goroutine is orphaned mid-Scan.
func (t *StdioTransport) readResponseLocked(ctx context.Context, wantID int64, timeout time.Duration) ([]byte, error) {
	ch := t.respCh
	if ch == nil {
		return nil, fmt.Errorf("no reader")
	}
	var timerC <-chan time.Time
	if timeout > 0 {
		tm := time.NewTimer(timeout)
		defer tm.Stop()
		timerC = tm.C
	}
	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}
	for {
		select {
		case r, ok := <-ch:
			if !ok {
				return nil, fmt.Errorf("reader closed")
			}
			if r.err != nil && !r.oneMessage {
				t.breakLocked() // nothing reads the child's output any more
				return nil, r.err
			}
			if wantID != 0 && r.id != wantID && (!r.oneMessage || r.id != 0) {
				continue // stale / out-of-order reply — discard
			}
			if r.err != nil {
				return nil, r.err
			}
			return r.data, nil
		case <-timerC:
			return nil, fmt.Errorf("timeout after %v", timeout)
		case <-ctxDone:
			return nil, ctx.Err()
		case <-t.closing:
			return nil, errTransportClosed
		}
	}
}

// stopReaderLocked releases the current reader pump (if any) so its goroutine
// exits even when blocked sending an unconsumed line. Caller MUST hold t.mu.
func (t *StdioTransport) stopReaderLocked() {
	if t.readDone != nil {
		close(t.readDone)
		t.readDone = nil
	}
	t.respCh = nil
}

// pumpStderr reads the child's stderr line-by-line into the shared ring buffer
// until EOF, then closes the read end. One goroutine per cmd; bounded by
// stderrRingCapacity. It uses bufio.Reader.ReadLine (not Scanner) so a single
// oversized line — e.g. a multi-MB panic stack dump — is truncated to
// stderrMaxLineBytes and the pump keeps scanning, instead of Scanner's
// ErrTooLong permanently halting capture and dropping every later line, which
// is exactly the diagnostic we most need on a crash ([Review][Patch] P5).
func (t *StdioTransport) pumpStderr(rc io.ReadCloser) {
	defer func() { _ = rc.Close() }()
	br := bufio.NewReaderSize(rc, 64*1024)
	var line []byte
	truncated := false
	for {
		chunk, isPrefix, err := br.ReadLine()
		if len(chunk) > 0 {
			if len(line) < stderrMaxLineBytes {
				line = append(line, chunk...)
			} else {
				truncated = true
			}
		}
		if !isPrefix && err == nil {
			if truncated {
				line = append(line, " ...[truncated]"...)
			}
			t.stderrBuf.Push(string(line))
			line = line[:0]
			truncated = false
		}
		if err != nil {
			if len(line) > 0 {
				t.stderrBuf.Push(string(line))
			}
			return
		}
	}
}

// Call sends a JSON-RPC 2.0 request and returns the result. Story 48.5 layers
// two opportunistic health checks ahead of the blocking stdio I/O:
//
//	L1 (every call, ≤1ms): is the child process alive? If not, restart it with
//	    backoff; ErrDeviceDisconnected if that fails (AC1).
//	L2 (only after >30s idle): ping the server (2s budget). On ping failure,
//	    mark Error and trigger the backoff reconnecter (AC2/AC3).
//
// A BackoffExhausted transport fast-fails immediately (AC3).
func (t *StdioTransport) Call(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	// Terminal state: every call fast-fails, never blocks (AC3).
	if vfs.MCPStatus(t.status.Load()) == vfs.MCPStatusBackoffExhausted {
		return nil, types.NewDriverError("Call", method,
			fmt.Errorf("mcp server unreachable: reconnect backoff exhausted"),
			types.ErrDeviceDisconnected)
	}

	if !t.connected {
		return nil, fmt.Errorf("not connected")
	}

	// L1 liveness (AC1): a local syscall, ≤1ms. A dead child is restarted; this
	// request has not been sent yet, so nothing runs twice.
	if t.broken || !t.isChildAliveLocked() {
		t.status.Store(int32(vfs.MCPStatusError))
		deadPID := t.lastChildPID.Load()
		if rerr := t.reconnectLocked(ctx); rerr != nil {
			return nil, types.NewDriverError("Call", method,
				fmt.Errorf("mcp child process not alive (pid %d), restart failed: %w", deadPID, rerr),
				types.ErrDeviceDisconnected)
		}
	}

	// L2 readiness (AC2): only after >30s idle. Zero overhead on the hot path.
	if last := t.lastCall.Load(); last != 0 {
		if nowFunc().Sub(time.Unix(0, last)) > l2IdleThreshold {
			if err := t.pingLocked(ctx, l2PingTimeout); err != nil {
				// Server unresponsive → mark + reconnect. A failed reconnect
				// leaves the transport in a non-Connected terminal state and the
				// call fast-fails.
				t.status.Store(int32(vfs.MCPStatusError))
				if rerr := t.reconnectLocked(ctx); rerr != nil {
					return nil, types.NewDriverError("Call", method,
						fmt.Errorf("mcp server unresponsive, reconnect failed: %w", rerr),
						types.ErrDeviceDisconnected)
				}
				// Reconnected: fall through to issue the original request on the
				// fresh stdin/stdout.
			} else {
				t.lastCheck.Store(nowFunc().UnixNano())
			}
		}
	}

	result, err := t.requestLocked(ctx, method, params)
	if err != nil {
		return nil, err
	}
	t.lastCall.Store(nowFunc().UnixNano())
	return result, nil
}

// requestLocked issues one JSON-RPC request/response round on the current
// stdin/stdout. Caller MUST hold t.mu and have validated connectivity.
//
// Story 48.6:
//   - Task 4: the stdout read is bounded by the per-server request_timeout
//     (default 60s), narrowed to the caller's remaining ctx budget when shorter.
//     ctx cancellation still always unblocks the wait, so a server that hangs
//     AFTER ping-OK can never pin t.mu and stall every concurrent Call
//     ([Review][Patch] P6 preserved).
//   - Task 3: an oversized result is truncated to max_output_bytes and a warning
//     is pushed to the stderr ring, so the call returns a (truncated) result
//     instead of flooding context — applied uniformly to every Call method (the
//     read-only tools/list / resources/* paths route through Call too), which
//     §易错点 / Task 3.4 endorses as the low-risk consistent choice.
func (t *StdioTransport) requestLocked(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error) {
	id := t.nextID.Add(1)
	req := jsonRPCRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params}

	timeout, start := t.effectiveRequestTimeout(ctx), time.Now()
	if err := t.sendLocked(ctx, timeout, req); err != nil {
		return nil, fmt.Errorf("write request: %w", err)
	}

	line, err := t.readResponseLocked(ctx, id, max(timeout-time.Since(start), time.Millisecond))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	var resp jsonRPCResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		return nil, fmt.Errorf("parse response: %w", err)
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("rpc error %d: %s", resp.Error.Code, resp.Error.Message)
	}
	return t.truncateResultLocked(method, resp.Result), nil
}

// effectiveRequestTimeout derives the stdout read budget for one request
// (Story 48.6 Task 4): the per-server RequestTimeout, narrowed to the caller's
// remaining ctx deadline when that is sooner. A non-positive result (deadline
// already passed) is fine — readResponseLocked then runs with no internal timer
// and ctx.Done fires immediately to unblock the wait.
func (t *StdioTransport) effectiveRequestTimeout(ctx context.Context) time.Duration {
	rt := t.config.RequestTimeout
	if rt <= 0 {
		rt = defaultRequestTimeout
	}
	if ctx != nil {
		if dl, ok := ctx.Deadline(); ok {
			if remaining := time.Until(dl); remaining < rt {
				return remaining
			}
		}
	}
	return rt
}

// truncateResultLocked caps a result at max_output_bytes (Story 48.6 Task 3),
// recording a warning in the stderr ring (surfaced by `rnix mcp logs <name>`)
// when it has to cut. Caller MUST hold t.mu.
//
// Story 48.6 [Review][Patch] P0: the cut PRESERVES JSON validity. A raw
// result[:max] byte slice emits a severed JSON / UTF-8 fragment that any
// downstream parser rejects. Instead we shrink the largest string payload(s)
// inside the result (e.g. MCP content[].text / contents[].text) and re-marshal;
// when the result is not parseable JSON or has no shrinkable text (e.g. a giant
// numeric array), we substitute a valid sentinel envelope. Either way the caller
// receives parseable JSON within the byte budget.
func (t *StdioTransport) truncateResultLocked(method string, result json.RawMessage) json.RawMessage {
	limit := t.config.MaxOutputBytes
	if limit <= 0 || int64(len(result)) <= limit {
		return result
	}
	t.stderrBuf.Push(fmt.Sprintf(
		"[mcp] WARN: %s result truncated from %d to %d bytes (max_output_bytes)",
		method, len(result), limit))
	return shortenResult(method, result, limit)
}

// shortenResult returns valid JSON of at most limit bytes for an oversized result.
func shortenResult(method string, result json.RawMessage, limit int64) json.RawMessage {
	if out, ok := truncateJSONText(result, limit); ok {
		return out
	}

	// Fallback: unparseable or no shrinkable string payload. Emit a valid
	// sentinel envelope rather than a severed byte fragment.
	env, err := json.Marshal(struct {
		Truncated     bool   `json:"truncated"`
		OriginalBytes int    `json:"original_bytes"`
		MaxBytes      int64  `json:"max_output_bytes"`
		Method        string `json:"method"`
		Note          string `json:"note"`
	}{
		Truncated:     true,
		OriginalBytes: len(result),
		MaxBytes:      limit,
		Method:        method,
		Note:          "result exceeded max_output_bytes and was dropped (no shrinkable text payload)",
	})
	if err != nil {
		return result[:limit] // unreachable in practice; last-resort byte cut
	}
	return env
}

// truncationMarker is appended to a string value that truncateUTF8 shortens.
const truncationMarker = "...[truncated]"

// truncateJSONText shrinks the largest string values inside a decoded JSON
// document until the re-marshaled form fits within limit bytes, preserving JSON
// validity. Returns (_, false) when result is not a JSON value or contains no
// string long enough to bring it under budget (caller falls back to a sentinel
// envelope).
func truncateJSONText(result json.RawMessage, limit int64) (json.RawMessage, bool) {
	var v any
	if err := json.Unmarshal(result, &v); err != nil {
		return nil, false
	}
	// Bounded loop: each pass shrinks the current longest string by at least the
	// overage, so realistic single-blob results converge in one or two passes.
	for range 64 {
		out, err := json.Marshal(v)
		if err != nil {
			return nil, false
		}
		if int64(len(out)) <= limit {
			return out, true
		}
		over := int(int64(len(out)) - limit)
		if !shrinkLongestString(v, over) {
			return nil, false // nothing left to shrink
		}
	}
	if out, err := json.Marshal(v); err == nil && int64(len(out)) <= limit {
		return out, true
	}
	return nil, false
}

// shrinkLongestString finds the longest string leaf in a decoded JSON tree
// (map[string]any / []any nesting) and truncates it by at least `over` bytes
// (plus the marker), mutating the tree in place. Returns false when no string
// leaf exists.
func shrinkLongestString(root any, over int) bool {
	var bestLen int
	var apply func()
	var walk func(node any)
	walk = func(node any) {
		switch n := node.(type) {
		case map[string]any:
			for k, val := range n {
				if s, ok := val.(string); ok {
					if len(s) > bestLen {
						bestLen = len(s)
						key, str := k, s
						apply = func() { n[key] = truncateUTF8(str, over) }
					}
					continue
				}
				walk(val)
			}
		case []any:
			for i, val := range n {
				if s, ok := val.(string); ok {
					if len(s) > bestLen {
						bestLen = len(s)
						idx, str := i, s
						apply = func() { n[idx] = truncateUTF8(str, over) }
					}
					continue
				}
				walk(val)
			}
		}
	}
	walk(root)
	if apply == nil {
		return false
	}
	apply()
	return true
}

// truncateUTF8 removes at least `over` bytes from the tail of s (plus headroom
// for the marker and JSON-escaping slack), cutting on a rune boundary, then
// appends the truncation marker.
func truncateUTF8(s string, over int) string {
	keep := max(0, len(s)-over-len(truncationMarker)-16)
	for keep > 0 && !utf8.RuneStart(s[keep]) {
		keep--
	}
	return s[:keep] + truncationMarker
}

// pingLocked sends a JSON-RPC ping and waits up to timeout for any response,
// bounding the wait so a hung-but-alive child cannot stall the call. Caller
// MUST hold t.mu.
func (t *StdioTransport) pingLocked(ctx context.Context, timeout time.Duration) error {
	id := t.nextID.Add(1)
	req := jsonRPCRequest{JSONRPC: "2.0", ID: id, Method: "ping"}
	if err := t.sendLocked(ctx, timeout, req); err != nil {
		return fmt.Errorf("send ping: %w", err)
	}
	if _, err := t.readResponseLocked(ctx, id, timeout); err != nil {
		return fmt.Errorf("ping: %w", err)
	}
	return nil
}

// refreshCountsLocked re-reads tools/list + resources/list and caches the
// counts (Story 48.5 AC5). Best-effort on the initial Connect; the reconnect
// path uses refreshToolsLocked which propagates the tools/list error so a hung
// server fails the reconnect attempt. Caller MUST hold t.mu.
func (t *StdioTransport) refreshCountsLocked(ctx context.Context) {
	_ = t.refreshToolsLocked(ctx)
}

// refreshToolsLocked issues tools/list (mandatory) + resources/list (best
// effort) with a bounded read, caching the counts. Returns the tools/list
// error so reconnect can treat an unresponsive child as a failed attempt.
func (t *StdioTransport) refreshToolsLocked(ctx context.Context) error {
	// Oversized results do not matter here, only the number of tools does.
	call := func(method string, params json.RawMessage) (json.RawMessage, error) {
		id := t.nextID.Add(1)
		if err := t.sendLocked(ctx, l2PingTimeout, jsonRPCRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params}); err != nil {
			return nil, err
		}
		line, err := t.readResponseLocked(ctx, id, l2PingTimeout)
		if err != nil {
			return nil, err
		}
		var resp jsonRPCResponse
		_ = json.Unmarshal(line, &resp) // a bad or an error response counts as none
		return resp.Result, nil
	}
	tools, err := vfs.ListMCPItems(call, "tools/list", "tools")
	if err != nil {
		return fmt.Errorf("tools/list: %w", err)
	}
	t.toolCount.Store(int64(len(tools)))

	// resources/list — best effort; a server without resources still reconnects.
	if resources, err := vfs.ListMCPItems(call, "resources/list", "resources"); err == nil {
		t.resourceCount.Store(int64(len(resources)))
	}
	return nil
}

// isChildAliveLocked reports whether the most-recently-Started child is alive.
// Caller MUST hold t.mu (it reads lastChildPID, which reconnect mutates).
func (t *StdioTransport) isChildAliveLocked() bool {
	return isChildAlive(int(t.lastChildPID.Load()))
}

// Close terminates the MCP server process and cleans up. Story 48.2 rewrite:
// two-phase SIGTERM → 5s wait → SIGKILL escalation against the entire process
// group; idempotent (subsequent calls return nil); does NOT hold t.mu while
// waiting for cmd.Wait so concurrent Call/Read/Write are not blocked.
//
// Return value:
//   - nil on graceful path (SIGTERM honoured within gracefulShutdownTimeout)
//     OR when the transport was never Connected / already Closed
//   - *types.DriverError{Code: types.ErrForceKilled} when SIGKILL escalation
//     was required (Story 48.2 AC4)
func (t *StdioTransport) Close() error {
	// Before taking the lock: a call that waits for the server holds it.
	t.closingOnce.Do(func() {
		if t.closing != nil {
			close(t.closing)
		}
	})
	t.mu.Lock()
	// AC3 idempotence: any subsequent Close short-circuits.
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	err := t.closeProcessLocked()
	t.mu.Unlock()
	return err
}

// closeProcessLocked performs the shared cleanup body for Close (Story 48.2
// AC1, AC3, AC4, AC8) AND for Connect's failure-rollback path (AC5).
//
// Contract:
//   - Caller MUST hold t.mu. The function releases t.mu around the 5s graceful
//     wait so concurrent Call/Read/Write are not blocked (Story 48.2 易错点 #6),
//     and re-acquires before returning. Caller observing t.closed=true after
//     the call is the success signal.
//   - Sets t.closed = true and t.connected = false up front so any racing
//     Close call short-circuits (易错点 #5).
//   - Returns nil on graceful path or no-process path; *types.DriverError
//     when SIGKILL escalation occurred.
func (t *StdioTransport) closeProcessLocked() error {
	t.closed = true
	t.connected = false
	t.status.Store(int32(vfs.MCPStatusDisconnected))

	cmd := t.cmd
	t.cmd = nil
	t.stdin = nil
	t.stopReaderLocked() // release the reader pump goroutine

	// AC8 zero-overhead: nothing to clean up if we never Started a process.
	// Note: lastChildPID is intentionally NOT cleared here — it is a post-mortem
	// observation field used by AC5 tests to verify process-group cleanup AFTER
	// t.cmd has been niled out (see transport_close_test.go:314). Clearing it
	// would break that assertion; PID reuse race is mitigated by the AC5 test
	// reading it within 1s of Connect failure (test:323-330).
	if cmd == nil || cmd.Process == nil {
		return nil
	}

	// Best-effort SIGTERM to the entire process group. The platform helper
	// translates ESRCH (group already gone) into a nil return so we keep
	// going into the wait path. On Windows this is a no-op (no graceful
	// equivalent), so we proceed straight to the SIGKILL escalation when the
	// 5s wait expires.
	if err := sendGroupSIGTERM(cmd); err != nil {
		// Fall back to single-process SIGTERM if the platform rejected the
		// group-wide signal (e.g., EPERM in restricted namespaces). Preserve
		// the graceful semantics by sending SIGTERM (not SIGKILL — earlier
		// code used cmd.Process.Kill() here, which is SIGKILL on Unix and
		// collapsed the 5s window down to zero, defeating the whole purpose
		// of the two-phase escalation. Code review F2, 2026-05-28).
		_ = cmd.Process.Signal(syscall.SIGTERM)
	}

	// Story 48.2 易错点 #4: launch the Wait goroutine BEFORE entering the
	// timeout select. If we lazily started it inside the timeout branch we'd
	// risk missing a SIGTERM-honoured exit that lands in the gap.
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	// Story 48.2 易错点 #6: release t.mu while waiting up to 5s so Call etc.
	// don't block. The closed=true flag set above guarantees any racing Close
	// caller short-circuits before reaching this function.
	t.mu.Unlock()
	defer t.mu.Lock()

	start := time.Now()
	select {
	case <-done: //nolint:errcheck // only completion matters; the exit error of a child we are terminating is irrelevant
		// Graceful path — child honoured SIGTERM (or had already exited).
		return nil
	case <-time.After(gracefulShutdownTimeout):
		// AC4 escalation path. Per Story §易错点 #11: write a single log line
		// to daemon stderr (48.5 owns ring-buffered stderr capture).
		elapsed := time.Since(start)
		log.Printf("[mcp] transport %q ignored SIGTERM for %v, escalating to SIGKILL", t.config.Command, elapsed)

		// SIGKILL the whole process group. The platform helper already
		// swallows ESRCH (process group exited between timeout and now) and
		// performs the leader-only fallback if pgid signalling is rejected.
		if err := sendGroupSIGKILL(cmd); err != nil {
			// Non-fatal: we already raised SIGKILL above; log for visibility.
			log.Printf("[mcp] transport %q SIGKILL returned: %v", t.config.Command, err)
		}

		// Story 48.2 易错点 #6 continued: must <-done after SIGKILL to release
		// the Wait goroutine's fds; SIGKILL on a child completes in <100ms in
		// practice. We do NOT hard-bound this wait — runaway here implies a
		// kernel bug, and adding a watchdog would mask it.
		<-done //nolint:errcheck // waiting for reap only; the kill already decided the outcome

		return types.NewDriverError("Close", "",
			fmt.Errorf("SIGTERM ignored after %v, force-killed", gracefulShutdownTimeout),
			types.ErrForceKilled)
	}
}

// teardownCurrentProcessLocked kills the CURRENT child (SIGKILL the group) and
// reaps it asynchronously, WITHOUT marking the transport closed — the reconnect
// path uses it between attempts. Caller MUST hold t.mu. Unlike
// closeProcessLocked it does not wait the 5s graceful window: a reconnect is
// already a crash-recovery path, so we want the dead/hung child gone fast.
func (t *StdioTransport) teardownCurrentProcessLocked() {
	cmd := t.cmd
	t.cmd = nil
	t.stdin = nil
	t.connected = false
	t.stopReaderLocked() // release the previous reader pump before re-exec
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = sendGroupSIGKILL(cmd)
	// Reap asynchronously so we don't block under t.mu. SIGKILL completes fast;
	// the goroutine exits as soon as Wait returns, and the child's stderr pipe
	// EOFs, ending that pump goroutine too.
	go func() { _ = cmd.Wait() }()
}

// Ping checks if the MCP server is responsive by sending a JSON-RPC ping request.
func (t *StdioTransport) Ping(ctx context.Context) error {
	_, err := t.Call(ctx, "ping", nil)
	if err != nil {
		return fmt.Errorf("ping: %w", err)
	}
	return nil
}

// initialize performs the MCP protocol initialize handshake.
// Sends initialize request, validates response, then sends initialized notification.
// Must be called with mu held.
func (t *StdioTransport) initialize(ctx context.Context, timeout time.Duration) error {
	initParams := map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo": map[string]string{
			"name":    "rnix",
			"version": "1.0.0",
		},
	}
	paramsJSON, err := json.Marshal(initParams)
	if err != nil {
		return fmt.Errorf("marshal init params: %w", err)
	}

	id := t.nextID.Add(1)
	req := jsonRPCRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  "initialize",
		Params:  paramsJSON,
	}

	if err := t.sendLocked(ctx, timeout, req); err != nil {
		return fmt.Errorf("send initialize: %w", err)
	}

	// Read initialize response via the reader pump (bounded by the connect ctx
	// deadline, if any). wantID==0: the handshake is a serialized first exchange
	// on a freshly started child — no prior in-flight request can have left a
	// stale reply, and readLoop already dropped notifications — so we accept the
	// first response line regardless of id. (Strict id correlation still applies
	// to every steady-state request/ping/refresh; ditto a reconnect, whose
	// nextID has advanced past the value a minimal server may echo for init.)
	line, err := t.readResponseLocked(ctx, 0, timeout)
	if err != nil {
		return fmt.Errorf("read initialize response: %w", err)
	}

	var resp jsonRPCResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		return fmt.Errorf("parse initialize response: %w", err)
	}

	if resp.Error != nil {
		return fmt.Errorf("initialize rejected: %d %s", resp.Error.Code, resp.Error.Message)
	}

	// Send initialized notification (no ID, no response expected)
	notif := struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
	}{
		JSONRPC: "2.0",
		Method:  "notifications/initialized",
	}
	if err := t.sendLocked(ctx, timeout, notif); err != nil {
		return fmt.Errorf("send initialized notification: %w", err)
	}

	return nil
}

// --- Story 48.5 read-only health/status surface (vfs.MCPTransport) ---

// Status returns the authoritative transport status.
func (t *StdioTransport) Status() vfs.MCPStatus { return vfs.MCPStatus(t.status.Load()) }

// Alive performs an L1 liveness probe of the current child.
func (t *StdioTransport) Alive() bool {
	return isChildAlive(int(t.lastChildPID.Load()))
}

// ToolCount returns the cached tools/list count.
func (t *StdioTransport) ToolCount() int { return int(t.toolCount.Load()) }

// ResourceCount returns the cached resources/list count.
func (t *StdioTransport) ResourceCount() int { return int(t.resourceCount.Load()) }

// LastCheck returns the time of the last successful L2 ping (zero = never).
func (t *StdioTransport) LastCheck() time.Time {
	ns := t.lastCheck.Load()
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

// ReconnectCount returns the monotonic successful-reconnect counter.
func (t *StdioTransport) ReconnectCount() int { return int(t.reconnectCount.Load()) }

// StderrTail returns the captured child stderr (oldest→newest).
func (t *StdioTransport) StderrTail() []string { return t.stderrBuf.Snapshot() }
