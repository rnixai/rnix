// Package lsp implements the LSP JSON-RPC 2.0 stdio client.
package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rnixai/rnix/internal/childenv"
)

// jsonRPCRequest is a JSON-RPC 2.0 request.
type jsonRPCRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

// jsonRPCResponse is a JSON-RPC 2.0 response.
type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

// jsonRPCError is a JSON-RPC 2.0 error.
type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *jsonRPCError) Error() string {
	return fmt.Sprintf("LSP error %d: %s", e.Code, e.Message)
}

// CmdStarter abstracts process creation for testability.
type CmdStarter func(ctx context.Context, name string, args ...string) *exec.Cmd

// Client communicates with an LSP server over stdio.
type Client struct {
	cmdStarter CmdStarter
	command    string
	args       []string
	workDir    string

	mu          sync.Mutex
	writeMu     sync.Mutex // one message at a time; readLoop writes without mu
	docs        workspace
	cmd         *exec.Cmd
	process     *os.Process // that of cmd; stays set after shutdown
	stdin       io.WriteCloser
	stdoutPipe  io.Closer
	stdout      *bufio.Reader
	initialized bool
	broken      atomic.Bool // writing failed
	nextID      atomic.Int64

	// pending tracks in-flight requests
	pendingMu sync.Mutex
	pending   map[int64]chan *jsonRPCResponse

	readDone chan struct{} // closed when the server's output has ended
	exited   chan struct{} // closed when the server has been reaped
}

// NewClient creates a new LSP client.
func NewClient(command string, args []string, workDir string) *Client {
	return &Client{
		cmdStarter: defaultCmdStarter,
		command:    command,
		args:       args,
		workDir:    workDir,
		pending:    make(map[int64]chan *jsonRPCResponse),
	}
}

// NewClientWithStarter creates a new LSP client with a custom command starter (for testing).
func NewClientWithStarter(starter CmdStarter, command string, args []string, workDir string) *Client {
	return &Client{
		cmdStarter: starter,
		command:    command,
		args:       args,
		workDir:    workDir,
		pending:    make(map[int64]chan *jsonRPCResponse),
	}
}

func defaultCmdStarter(ctx context.Context, name string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, name, args...)
}

// EnsureInitialized starts the LSP server and performs the initialize handshake.
func (c *Client) EnsureInitialized(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.initialized {
		return nil
	}

	// Use background context for the process lifetime — the server must outlive
	// individual request contexts.
	cmd := c.cmdStarter(context.Background(), c.command, c.args...)
	cmd.Dir = c.workDir
	if cmd.Env == nil {
		cmd.Env = childenv.Environ()
	}
	// Taken before the server looks at the files, so no change is missed.
	c.docs = newWorkspace(c.workDir)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("creating stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("creating stdout pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting LSP server %q: %w", c.command, err)
	}

	c.cmd = cmd
	c.process = cmd.Process
	c.stdin = stdin
	c.stdoutPipe = stdout
	c.stdout = bufio.NewReader(stdout)
	c.readDone = make(chan struct{})
	c.exited = make(chan struct{})

	// Start reader goroutine
	go c.readLoop()
	// A server that crashed must be reaped too, not only one that is shut down.
	go func(readDone, exited chan struct{}) {
		<-readDone
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		close(exited)
	}(c.readDone, c.exited)

	// Send initialize request
	initParams := map[string]any{
		"processId": nil,
		"capabilities": map[string]any{
			"textDocument": map[string]any{
				"definition":        map[string]any{"dynamicRegistration": false},
				"references":        map[string]any{"dynamicRegistration": false},
				"hover":             map[string]any{"dynamicRegistration": false},
				"documentSymbol":    map[string]any{"dynamicRegistration": false},
				"implementation":    map[string]any{"dynamicRegistration": false},
				"callHierarchy":     map[string]any{"dynamicRegistration": false},
			},
			"workspace": map[string]any{
				"symbol":                map[string]any{"dynamicRegistration": false},
				"didChangeWatchedFiles": map[string]any{"dynamicRegistration": false},
			},
		},
		"rootUri": fileURI(c.workDir),
	}

	_, err = c.callLocked(ctx, "initialize", initParams)
	if err != nil {
		_ = c.shutdown()
		return fmt.Errorf("LSP initialize failed: %w", err)
	}

	// Send initialized notification
	if err := c.notify(ctx, "initialized", map[string]any{}); err != nil {
		_ = c.shutdown()
		return fmt.Errorf("LSP initialized notification failed: %w", err)
	}

	c.initialized = true
	return nil
}

// SyncFiles tells the server about every file change since the last call, and
// opens target (an absolute path, or "") so the server answers from its current
// content. Agents edit files behind the server's back.
func (c *Client) SyncFiles(ctx context.Context, target string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.initialized {
		return fmt.Errorf("LSP client not initialized")
	}
	return c.docs.sync(target, func(method string, params any) error { return c.notify(ctx, method, params) })
}

// Call sends a JSON-RPC request and waits for the response.
func (c *Client) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	if !c.initialized {
		c.mu.Unlock()
		return nil, fmt.Errorf("LSP client not initialized")
	}

	id := c.nextID.Add(1)
	ch := make(chan *jsonRPCResponse, 1)
	c.pendingMu.Lock()
	c.pending[id] = ch
	c.pendingMu.Unlock()

	req := jsonRPCRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}

	if err := c.writeMessage(ctx, req); err != nil {
		c.mu.Unlock()
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return nil, err
	}

	// Capture readDone before releasing mu to avoid race with Close().
	readDone := c.readDone
	c.mu.Unlock()

	// Wait for response without holding mu — allows concurrent Close() and other calls.
	select {
	case resp := <-ch:
		if resp.Error != nil {
			return nil, resp.Error
		}
		return resp.Result, nil
	case <-ctx.Done():
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return nil, ctx.Err()
	case <-readDone:
		return nil, fmt.Errorf("LSP server connection closed")
	}
}

// callLocked sends a request while the mutex is held.
func (c *Client) callLocked(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)

	ch := make(chan *jsonRPCResponse, 1)
	c.pendingMu.Lock()
	c.pending[id] = ch
	c.pendingMu.Unlock()

	req := jsonRPCRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}

	if err := c.writeMessage(ctx, req); err != nil {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return nil, err
	}

	// Wait for response
	select {
	case resp := <-ch:
		if resp.Error != nil {
			return nil, resp.Error
		}
		return resp.Result, nil
	case <-ctx.Done():
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return nil, ctx.Err()
	case <-c.readDone:
		return nil, fmt.Errorf("LSP server connection closed")
	}
}

// notify sends a JSON-RPC notification (no response expected).
func (c *Client) notify(ctx context.Context, method string, params any) error {
	msg := struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}
	return c.writeMessage(ctx, msg)
}

// writeGrace is how long a canceled write may take to finish. A message written in
// part makes the connection useless.
const writeGrace = 250 * time.Millisecond

// writeMessage encodes and sends an LSP message with Content-Length header. If
// ctx ends and the server does not read the message, the server is killed.
func (c *Client) writeMessage(ctx context.Context, msg any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("marshaling message: %w", err)
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	stdin, process := c.stdin, c.process
	written := make(chan struct{})
	defer close(written)
	stop := context.AfterFunc(ctx, func() {
		select {
		case <-written:
		case <-time.After(writeGrace):
			_ = process.Kill()
			_ = stdin.Close()
		}
	})
	defer stop()
	header := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(data))
	if _, err := io.WriteString(stdin, header); err != nil {
		c.broken.Store(true)
		return fmt.Errorf("writing header: %w", err)
	}
	if _, err := stdin.Write(data); err != nil {
		c.broken.Store(true)
		return fmt.Errorf("writing body: %w", err)
	}
	return nil
}

// readLoop continuously reads LSP messages and dispatches responses.
func (c *Client) readLoop() {
	defer close(c.readDone)
	for {
		data, err := c.readMessage()
		if err != nil {
			return
		}

		// A request from the server has its own ID space; it must not be taken for
		// the answer to one of ours, and the server may wait for a reply.
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.Unmarshal(data, &req); err == nil && req.Method != "" {
			if len(req.ID) > 0 && string(req.ID) != "null" {
				// Not here: while the server waits for us to read, it reads nothing.
				go func() {
					_ = c.writeMessage(context.Background(), map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"error":   jsonRPCError{Code: -32601, Message: "method not supported: " + req.Method},
					})
				}()
			}
			continue
		}

		var resp jsonRPCResponse
		if err := json.Unmarshal(data, &resp); err != nil {
			continue // skip malformed messages
		}

		if resp.ID == 0 && resp.Result == nil && resp.Error == nil {
			continue // notification from server, ignore
		}

		c.pendingMu.Lock()
		ch, ok := c.pending[resp.ID]
		if ok {
			delete(c.pending, resp.ID)
		}
		c.pendingMu.Unlock()

		if ok {
			ch <- &resp
		}
	}
}

// readMessage reads a single LSP message (Content-Length header + body).
func (c *Client) readMessage() ([]byte, error) {
	contentLength := -1
	for {
		line, err := c.stdout.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimSpace(line)
		if line == "" {
			break // end of headers
		}
		if val, ok := strings.CutPrefix(line, "Content-Length:"); ok {
			n, err := strconv.Atoi(strings.TrimSpace(val))
			if err == nil {
				contentLength = n
			}
		}
	}

	if contentLength <= 0 {
		return nil, fmt.Errorf("missing or invalid Content-Length")
	}

	body := make([]byte, contentLength)
	if _, err := io.ReadFull(c.stdout, body); err != nil {
		return nil, err
	}
	return body, nil
}

// alive reports whether the server can still be asked. Only for a client whose
// EnsureInitialized succeeded.
func (c *Client) alive() bool {
	select {
	case <-c.readDone:
		return false
	default:
		return !c.broken.Load()
	}
}

// Close shuts down the LSP server.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.shutdown()
}

func (c *Client) shutdown() error {
	if c.cmd == nil {
		return nil
	}
	if c.stdin != nil {
		c.stdin.Close()
	}
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
	_ = c.stdoutPipe.Close() // a child of the server may still hold the other end
	<-c.exited
	c.cmd = nil
	c.initialized = false
	return nil
}
