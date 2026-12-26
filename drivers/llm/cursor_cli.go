package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/rnixai/rnix/vfs"
)

const (
	// CursorDefaultTimeout is the default timeout for a single Cursor CLI invocation.
	CursorDefaultTimeout = CLIDefaultTimeout
)

// CursorCliDriver implements LLMDriver by invoking the Cursor CLI (agent --print).
//
// Reasoning effort: Cursor CLI has NO standalone effort parameter — the thinking
// level is bound to the model-name suffix (e.g. "sonnet-4.5-thinking-high"). This
// driver therefore intentionally does NOT wire reasoning_effort; the factory logs
// a warning when it is configured (see factory.go DriverCursorCLI case). Express
// effort via default_model instead. (Story 55.1 AC #9)
type CursorCliDriver struct {
	cliCommand     string
	defaultModel   string
	defaultTimeout time.Duration
	graceSec       int
	cmdBuilder     CommandBuilder
}

// CursorCliOption configures a CursorCliDriver.
type CursorCliOption func(*CursorCliDriver)

// CursorWithModel sets the default model for the driver.
func CursorWithModel(model string) CursorCliOption {
	return func(d *CursorCliDriver) {
		d.defaultModel = model
	}
}

// CursorWithTimeout sets the default timeout for the driver.
func CursorWithTimeout(timeout time.Duration) CursorCliOption {
	return func(d *CursorCliDriver) {
		d.defaultTimeout = timeout
	}
}

// CursorWithGrace sets the grace period (seconds) between SIGTERM and SIGKILL.
// 0 = DefaultGracePeriod.
func CursorWithGrace(graceSec int) CursorCliOption {
	return func(d *CursorCliDriver) {
		d.graceSec = graceSec
	}
}

// CursorWithCommand sets the CLI binary name for the driver.
func CursorWithCommand(cmd string) CursorCliOption {
	return func(d *CursorCliDriver) {
		d.cliCommand = cmd
	}
}

// CursorWithCommandBuilder sets a custom CommandBuilder for the driver.
func CursorWithCommandBuilder(cb CommandBuilder) CursorCliOption {
	return func(d *CursorCliDriver) {
		d.cmdBuilder = cb
	}
}

// NewCursorCliDriver creates a new CursorCliDriver with the given options.
func NewCursorCliDriver(opts ...CursorCliOption) *CursorCliDriver {
	d := &CursorCliDriver{
		cliCommand:     "agent",
		defaultModel:   "",
		defaultTimeout: CursorDefaultTimeout,
		cmdBuilder:     defaultCommandBuilder,
	}
	for _, opt := range opts {
		opt(d)
	}

	return d
}

// cursorCliResponse is the JSON structure returned by `agent --print ... --output-format json`.
// [SPIKE] Fields are assumed based on Cursor CLI docs; verify with Task 0 spike.
type cursorCliResponse struct {
	Type         string  `json:"type"`
	Subtype      string  `json:"subtype"`
	Result       string  `json:"result"`
	IsError      bool    `json:"is_error"`
	CostUSD      float64 `json:"cost_usd"`
	DurationMS   int     `json:"duration_ms"`
	NumTurns     int     `json:"num_turns"`
	SessionID    string  `json:"session_id"`
	InputTokens  int     `json:"input_tokens"`
	OutputTokens int     `json:"output_tokens"`
}

// Call executes a synchronous LLM request via the Cursor CLI.
func (d *CursorCliDriver) Call(ctx context.Context, req LLMRequest) (*LLMResponse, error) {
	timeout := time.Duration(req.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = d.defaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := d.buildArgs(req, "json")
	cmd := d.cmdBuilder(ctx, d.cliCommand, args...)
	configureCommandGrace(cmd, d.graceSec)
	configureCommandDir(cmd, req.ProjectDir)
	configureCommandRnixParentEnv(cmd, req)
	stdin := d.stdinPrompt(req)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	// 56.3 raw capture：cursor-cli prompt 走 argv（buildArgs 末尾），超长时走 stdin。
	sink := rawSinkFromContext(ctx)
	var rawCap *vfs.RawCapture
	if sink != nil {
		rawCap = newCLIRawCapture()
		fillCLIRequest(rawCap, d.cliCommand, args, stdin, nil)
		sink.set(rawCap)
	}

	err := cmd.Run()
	if sink != nil && rawCap != nil {
		fillCLIResponse(rawCap, stdout.String(), stderr.String(), processExitCode(cmd))
		sink.set(rawCap)
	}
	// Story 66.5: group SIGKILL backstop — establish "Run returned ⇒ group
	// empty". Idempotent no-op on the normal path (group already empty ⇒ ESRCH).
	reapCommandGroup(cmd)
	if ctx.Err() == context.DeadlineExceeded {
		return nil, NewLLMError("cursor", 0, ErrTimeout)
	}

	var cliResp cursorCliResponse
	if parseErr := json.Unmarshal(stdout.Bytes(), &cliResp); parseErr == nil {
		if cliResp.IsError {
			errMsg := cliResp.Result
			if errMsg == "" {
				errMsg = "unknown error (empty result)"
			}
			return nil, cliReportedError("cursor", errMsg)
		}
		if cliResp.Result == "" {
			return nil, NewLLMError("cursor", 0, fmt.Errorf("response truncated: no result"))
		}
		return &LLMResponse{
			Content:      cliResp.Result,
			TokensUsed:   cliResp.InputTokens + cliResp.OutputTokens,
			InputTokens:  cliResp.InputTokens,
			OutputTokens: cliResp.OutputTokens,
		}, nil
	}

	if err != nil {
		return nil, NewLLMError("cursor", 0, fmt.Errorf("cli failed (exit %d): %s", cmd.ProcessState.ExitCode(), cliErrorText(stderr.String())))
	}

	return nil, NewLLMError("cursor", 0, fmt.Errorf("invalid json in stdout"))
}

// cursorStreamEvent is the JSON structure for a single Cursor CLI stream-json line.
type cursorStreamEvent struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype,omitempty"`
	Model   string `json:"model,omitempty"`
	CallID  string `json:"call_id,omitempty"`
	Text    string `json:"text,omitempty"` // thinking delta text

	SessionID string `json:"session_id,omitempty"`
	Message struct {
		Content []claudeContentBlock `json:"content,omitempty"`
	} `json:"message,omitzero"`
	ToolCall     json.RawMessage `json:"tool_call,omitempty"` // raw JSON for tool_call details
	Result       string          `json:"result,omitempty"`
	IsError      bool            `json:"is_error,omitempty"`
	CostUSD      float64         `json:"cost_usd,omitempty"`
	DurationMS   int             `json:"duration_ms,omitempty"`
	NumTurns     int             `json:"num_turns,omitempty"`
	InputTokens  int             `json:"input_tokens,omitempty"`
	OutputTokens int             `json:"output_tokens,omitempty"`
}

// Stream executes a streaming LLM request via the Cursor CLI.
//
// Timeout semantics (see streamtimeout.go): timeout is interpreted as an idle
// timeout on the subprocess event stream, not as wall-clock.
func (d *CursorCliDriver) Stream(ctx context.Context, req LLMRequest) (<-chan StreamEvent, error) {
	timeout := time.Duration(req.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = d.defaultTimeout
	}
	parent := ctx
	ctx, idle, cancel := NewIdleTimer(parent, timeout)

	args := d.buildArgs(req, "stream-json")
	cmd := d.cmdBuilder(ctx, d.cliCommand, args...)
	configureCommandGrace(cmd, d.graceSec)
	configureCommandDir(cmd, req.ProjectDir)
	configureCommandRnixParentEnv(cmd, req)
	stdin := d.stdinPrompt(req)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}

	// 56.3 raw capture: capture stderr on the Stream path. MUST be set before
	// cmd.Start() — os/exec wires the child's stderr fd at Start time, so a
	// post-Start assignment is a silent no-op (story 56.3 review fix; cursor 既有
	// 逻辑不读 stderr，此 buf 仅供 raw capture).
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to create stdout pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("failed to start cursor cli: %w", err)
	}

	// 56.3 raw capture（Stream 路径，裁决 7）：tee stdoutPipe；goroutine 末尾
	// 显式 cmd.Wait 取 exit code 后填 Response。
	sink := rawSinkFromContext(ctx)
	var rawCap *vfs.RawCapture
	var rawStdoutBuf bytes.Buffer
	scannerSrc := io.Reader(stdoutPipe)
	if sink != nil {
		rawCap = newCLIRawCapture()
		fillCLIRequest(rawCap, d.cliCommand, args, stdin, nil)
		sink.set(rawCap)
		scannerSrc = io.TeeReader(stdoutPipe, &rawStdoutBuf)
	}

	ch := make(chan StreamEvent, streamChanBuffer)

	go func() {
		defer close(ch)
		// Story 66.5: group SIGKILL backstop. Registered BEFORE the cmd.Wait
		// defer below so LIFO runs it AFTER that Wait (and after cancel's group
		// SIGTERM) — reap must observe a fully-waited leader before group kill.
		defer reapCommandGroup(cmd)
		// Safety-net reap on ALL goroutine exit paths (story 56.3 review fix):
		// the ctx.Done() early-returns inside the scanner loop skip the explicit
		// cmd.Wait below, so without this defer the child process + stdout pipe
		// fd leak on cancellation / idle-timeout. Double Wait on the main paths
		// is harmless — "exec: Wait was already called" is ignored via _.
		defer func() { _ = cmd.Wait() }()
		defer cancel()

		scanner := newStreamScanner(scannerSrc)
		for scanner.Scan() {
			idle.Reset()
			line := scanner.Bytes()
			if len(line) == 0 {
				continue
			}

			var evt cursorStreamEvent
			if err := json.Unmarshal(line, &evt); err != nil {
				select {
				case ch <- malformedLine("cursor", line, err):
				case <-ctx.Done():
				}
				continue
			}

			switch evt.Type {
			case "system":
				se := StreamEvent{Type: "system", Content: evt.Subtype, Data: systemFrameData(line, evt.Subtype, evt.SessionID, nil)}
				select {
				case ch <- se:
				case <-ctx.Done():
					return
				}
			case "user":
				data := map[string]any{"role": "user"}
				if len(evt.Message.Content) > 0 {
					data["content"] = contentBlocksToAny(evt.Message.Content)
				}
				se := StreamEvent{Type: "user", Data: data}
				select {
				case ch <- se:
				case <-ctx.Done():
					return
				}
			case "thinking":
				se := StreamEvent{
					Type:    "thinking",
					Content: evt.Text,
					Data:    map[string]any{"subtype": evt.Subtype},
				}
				select {
				case ch <- se:
				case <-ctx.Done():
					return
				}
			case "tool_call":
				info := extractToolCallInfo(evt.ToolCall)
				if evt.CallID != "" {
					// Calls run in parallel, so a result has to name its call.
					if info == nil {
						info = make(map[string]any)
					}
					info["call_id"] = evt.CallID
				}
				se := StreamEvent{
					Type:    "tool_call",
					Content: evt.Subtype,
					Data:    info,
				}
				select {
				case ch <- se:
				case <-ctx.Done():
					return
				}
			case "assistant":
				data := map[string]any{"role": "assistant"}
				if len(evt.Message.Content) > 0 {
					data["content"] = contentBlocksToAny(evt.Message.Content)
				}
				select {
				case ch <- StreamEvent{Type: "assistant", Data: data}:
				case <-ctx.Done():
					return
				}
				for _, c := range evt.Message.Content {
					if c.Type == "text" {
						// 消息级 content：subtype 使 kernel 落 events.jsonl
						//（token 级 delta 仅刷 heartbeat）。
						select {
						case ch <- StreamEvent{Type: "content", Content: c.Text, Data: map[string]any{"subtype": "agent_message"}}:
						case <-ctx.Done():
							return
						}
					}
				}
			case "result":
				se := StreamEvent{
					Type:         "done",
					Content:      evt.Result,
					TokensUsed:   evt.InputTokens + evt.OutputTokens,
					InputTokens:  evt.InputTokens,
					OutputTokens: evt.OutputTokens,
				}
				if evt.IsError {
					se.Type = "error"
					errMsg := evt.Result
					if errMsg == "" {
						errMsg = "unknown error (empty result)"
					}
					se.Err = cliReportedError("cursor", errMsg)
				} else if evt.Result == "" {
					// 56.7 (G6): Wait BEFORE composing the error so stderrBuf /
					// exit code are final (mirrors codex G5; the IsError branch
					// above keeps evt.Result only — claude :644 race 注释约束).
					// Double Wait with the send-path Wait below plus the defer
					// safety net is harmless ("Wait was already called" → _).
					_ = cmd.Wait()
					se.Type = "error"
					se.Err = NewLLMError("cursor", 0, fmt.Errorf("response truncated: no result%s",
						cliFailureDetail(stderrBuf.String(), processExitCode(cmd))))
				}
				sendFinal(parent, ch, se)
				waitAfterResult(cmd, scannerSrc, cancel)
				if sink != nil && rawCap != nil {
					fillCLIResponse(rawCap, rawStdoutBuf.String(), stderrBuf.String(), processExitCode(cmd))
					sink.set(rawCap)
				}
				return
			}
		}

		// No result event: always an error, because text streamed so far is not
		// a finished answer. 56.7 (G6): Wait first — the scanner loop has ended,
		// so Wait is safe and finalizes stderrBuf + exit code for the suffix.
		scanErr := scanner.Err()
		_ = cmd.Wait()
		cause := fmt.Errorf("stream ended without a result event: %w", ErrStreamIncomplete)
		if IsStreamTimeout(ctx) {
			cause = ErrTimeout
		} else if scanErr != nil {
			cause = fmt.Errorf("stream read error: %w", scanErr)
		}
		sendFinal(parent, ch, StreamEvent{Type: "error", Err: NewLLMError("cursor", 0, fmt.Errorf("%w%s",
			cause, cliFailureDetail(stderrBuf.String(), processExitCode(cmd))))})
		if sink != nil && rawCap != nil {
			fillCLIResponse(rawCap, rawStdoutBuf.String(), stderrBuf.String(), processExitCode(cmd))
			sink.set(rawCap)
		}
	}()

	return ch, nil
}

// Info returns metadata about this driver.
func (d *CursorCliDriver) Info() DriverInfo {
	return DriverInfo{
		Name:         "cursor-cli",
		Provider:     "cursor",
		DefaultModel: d.defaultModel,
		DriverType:   DriverCursorCLI,
	}
}

// buildArgs constructs CLI arguments for a Cursor CLI invocation.
// Cursor CLI uses `--print` as a boolean flag; prompt is the last positional argument.
func (d *CursorCliDriver) buildArgs(req LLMRequest, outputFormat string) []string {
	args := []string{"--print", "--output-format", outputFormat, "--force", "--trust", "--approve-mcps"}

	model := req.Model
	if model == "" {
		model = d.defaultModel
	}
	if model != "" {
		args = append(args, "--model", model)
	}

	if req.Session != nil {
		args = append(args, "--resume", req.Session.ID)
	}

	if prompt := d.buildPrompt(req); len(prompt) <= maxCLIArgBytes {
		args = append(args, prompt)
	}
	return args
}

// stdinPrompt returns the prompt if it is too long for an argument, else "".
// Without a prompt argument cursor-agent reads it from stdin.
func (d *CursorCliDriver) stdinPrompt(req LLMRequest) string {
	if prompt := d.buildPrompt(req); len(prompt) > maxCLIArgBytes {
		return prompt
	}
	return ""
}

// extractToolCallInfo extracts tool name and description from Cursor CLI tool_call JSON.
// The tool_call object has varying structures: shellToolCall, readFileToolCall, etc.
// Each has a "description" field and type-specific args.
func extractToolCallInfo(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var tc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &tc); err != nil {
		return nil
	}
	info := make(map[string]any)
	// Find the first *ToolCall key (e.g., "shellToolCall", "readFileToolCall")
	for key, val := range tc {
		if key == "description" {
			var desc string
			if json.Unmarshal(val, &desc) == nil {
				info["description"] = desc
			}
			continue
		}
		// Extract tool type from key (e.g., "shellToolCall" → "shell")
		toolType := strings.TrimSuffix(key, "ToolCall")
		if toolType != key { // it was a *ToolCall key
			info["tool"] = toolType
			// Try to extract description, command, and path from the nested object
			var inner struct {
				Description string          `json:"description"`
				Args        json.RawMessage `json:"args"`
				Result      json.RawMessage `json:"result"`
			}
			if json.Unmarshal(val, &inner) == nil {
				if inner.Description != "" {
					info["description"] = inner.Description
				}
				// Parse args for common fields and pass full args to kernel
				if len(inner.Args) > 0 {
					var args map[string]any
					if json.Unmarshal(inner.Args, &args) == nil {
						if cmd, ok := args["command"].(string); ok && cmd != "" {
							info["command"] = cmd
						}
						if p, ok := args["path"].(string); ok && p != "" {
							info["path"] = p
						}
						if pattern, ok := args["pattern"].(string); ok && pattern != "" {
							info["path"] = pattern // reuse path slot for pattern
						}
					}
					info["args"] = string(inner.Args)
				}
				// Pass result to kernel
				if len(inner.Result) > 0 {
					info["result"] = string(inner.Result)
				}
			}
		}
	}
	if len(info) == 0 {
		return nil
	}
	return info
}

// buildPrompt constructs the prompt with optional system prompt prefix.
func (d *CursorCliDriver) buildPrompt(req LLMRequest) string {
	if req.SystemPrompt != "" && req.Session == nil {
		return "[System Instructions]\n" + req.SystemPrompt + "\n[End System Instructions]\n\n" + req.Intent
	}
	return req.Intent
}
