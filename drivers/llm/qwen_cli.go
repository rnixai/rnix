package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rnixai/rnix/vfs"
)

const (
	// QwenDefaultModel is the default Qwen model to use.
	QwenDefaultModel = "qwen3-coder"
	// QwenDefaultTimeout is the default timeout for a single Qwen CLI invocation.
	QwenDefaultTimeout = CLIDefaultTimeout
)

// QwenCliDriver implements LLMDriver by invoking the Qwen Code CLI.
//
// Reasoning effort: Qwen3-Coder has NO reasoning-effort concept (non-thinking
// only). This driver therefore intentionally does NOT wire reasoning_effort; the
// factory logs a warning when it is configured (see factory.go DriverQwenCLI
// case). (Story 55.1 AC #10)
type QwenCliDriver struct {
	cliCommand     string
	defaultModel   string
	defaultTimeout time.Duration
	graceSec       int
	cmdBuilder     CommandBuilder
	extraArgs      []string
}

// QwenCliOption configures a QwenCliDriver.
type QwenCliOption func(*QwenCliDriver)

// QwenWithModel sets the default model for the driver.
func QwenWithModel(model string) QwenCliOption {
	return func(d *QwenCliDriver) {
		d.defaultModel = model
	}
}

// QwenWithTimeout sets the default timeout for the driver.
func QwenWithTimeout(timeout time.Duration) QwenCliOption {
	return func(d *QwenCliDriver) {
		d.defaultTimeout = timeout
	}
}

// QwenWithGrace sets the grace period (seconds) between SIGTERM and SIGKILL.
// 0 = DefaultGracePeriod.
func QwenWithGrace(graceSec int) QwenCliOption {
	return func(d *QwenCliDriver) {
		d.graceSec = graceSec
	}
}

// QwenWithCommand sets the CLI binary name for the driver.
func QwenWithCommand(cmd string) QwenCliOption {
	return func(d *QwenCliDriver) {
		d.cliCommand = cmd
	}
}

// QwenWithCommandBuilder sets a custom CommandBuilder for the driver.
func QwenWithCommandBuilder(cb CommandBuilder) QwenCliOption {
	return func(d *QwenCliDriver) {
		d.cmdBuilder = cb
	}
}

// QwenWithExtraArgs appends additional CLI arguments to every invocation.
func QwenWithExtraArgs(args []string) QwenCliOption {
	return func(d *QwenCliDriver) {
		d.extraArgs = args
	}
}

// NewQwenCliDriver creates a new QwenCliDriver with the given options.
func NewQwenCliDriver(opts ...QwenCliOption) *QwenCliDriver {
	d := &QwenCliDriver{
		cliCommand:     "qwen",
		defaultModel:   QwenDefaultModel,
		defaultTimeout: QwenDefaultTimeout,
		cmdBuilder:     defaultCommandBuilder,
	}
	for _, opt := range opts {
		opt(d)
	}
	return d
}

// qwenResultUsage is the nested usage object in Qwen CLI result messages.
type qwenResultUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	TotalTokens  int `json:"total_tokens,omitempty"`
}

// qwenResultMessage is the result message within the Qwen CLI JSON output array.
type qwenResultMessage struct {
	Type       string          `json:"type"`
	Subtype    string          `json:"subtype"`
	Result     string          `json:"result"`
	IsError    bool            `json:"is_error"`
	DurationMS int             `json:"duration_ms"`
	NumTurns   int             `json:"num_turns"`
	Usage      qwenResultUsage `json:"usage"`
	Error      *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// qwenFailure classifies an error result.
func qwenFailure(msg string) error {
	if isQwenMaxTurns(msg) {
		return NewLLMError("qwen", 0, ErrMaxTurns)
	}
	return cliReportedError("qwen", msg)
}

// isQwenMaxTurns recognizes the message with which Qwen Code stops at
// --max-session-turns (handleMaxTurnsExceededError in its cli/src/utils/errors.ts).
func isQwenMaxTurns(msg string) bool {
	return strings.Contains(msg, "Reached max session turns for this session")
}

// Call executes a synchronous LLM request via the Qwen Code CLI.
func (d *QwenCliDriver) Call(ctx context.Context, req LLMRequest) (*LLMResponse, error) {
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
	// 56.3: build the prompt once and reuse for both stdin and raw capture
	// (story 56.3 review fix: was calling d.buildPrompt(req) twice).
	prompt := d.buildPrompt(req)
	cmd.Stdin = strings.NewReader(prompt)
	cleanup, err := passQwenSystemPrompt(cmd, req.SystemPrompt)
	if err != nil {
		return nil, NewLLMError("qwen", 0, err)
	}
	defer cleanup()

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	// 56.3 raw capture：qwen-cli prompt 走 stdin（cmd.Stdin = strings.NewReader），
	// 故 stdin = driver 构造的 prompt 字符串。
	sink := rawSinkFromContext(ctx)
	var rawCap *vfs.RawCapture
	if sink != nil {
		rawCap = newCLIRawCapture()
		fillCLIRequest(rawCap, d.cliCommand, args, prompt, nil)
		sink.set(rawCap)
	}

	err = cmd.Run()
	if sink != nil && rawCap != nil {
		fillCLIResponse(rawCap, stdout.String(), stderr.String(), processExitCode(cmd))
		sink.set(rawCap)
	}
	// Story 66.5: group SIGKILL backstop — establish "Run returned ⇒ group
	// empty". Idempotent no-op on the normal path (group already empty ⇒ ESRCH).
	reapCommandGroup(cmd)
	if ctx.Err() == context.DeadlineExceeded {
		return nil, NewLLMError("qwen", 0, ErrTimeout)
	}

	// Qwen JSON output is an array of messages; find the result message.
	result, parseErr := parseQwenJsonResult(stdout.Bytes())
	if parseErr == nil {
		if result.IsError {
			errMsg := result.Result
			if errMsg == "" && result.Error != nil {
				errMsg = result.Error.Message
			}
			if errMsg == "" {
				errMsg = "unknown error (empty result)"
			}
			return nil, qwenFailure(errMsg)
		}
		if result.Result == "" {
			return nil, NewLLMError("qwen", 0, fmt.Errorf("response truncated: no result (possible max_turns limit)"))
		}
		return &LLMResponse{
			Content:      result.Result,
			TokensUsed:   result.Usage.InputTokens + result.Usage.OutputTokens,
			InputTokens:  result.Usage.InputTokens,
			OutputTokens: result.Usage.OutputTokens,
		}, nil
	}

	// stdout has no valid JSON — fall back to stderr
	if err != nil {
		if isQwenMaxTurns(stderr.String()) {
			return nil, NewLLMError("qwen", 0, ErrMaxTurns)
		}
		return nil, NewLLMError("qwen", 0, fmt.Errorf("cli failed (exit %d): %s", cmd.ProcessState.ExitCode(), cliErrorText(stderr.String())))
	}

	return nil, NewLLMError("qwen", 0, fmt.Errorf("invalid json in stdout"))
}

// parseQwenJsonResult extracts the result message from a Qwen CLI JSON output.
// Qwen outputs a JSON array of messages; the result is the last item with type "result".
func parseQwenJsonResult(data []byte) (*qwenResultMessage, error) {
	// Try parsing as JSON array first (standard Qwen JSON output).
	var messages []json.RawMessage
	if err := json.Unmarshal(data, &messages); err == nil {
		// Scan from the end for the result message.
		for _, raw := range slices.Backward(messages) {
			var msg qwenResultMessage
			if json.Unmarshal(raw, &msg) == nil && msg.Type == "result" {
				return &msg, nil
			}
		}
		return nil, fmt.Errorf("no result message in json array")
	}

	// Fallback: try as single JSON object (in case Qwen outputs just the result).
	var single qwenResultMessage
	if err := json.Unmarshal(data, &single); err == nil && single.Type == "result" {
		return &single, nil
	}

	return nil, fmt.Errorf("unable to parse qwen json output")
}

// qwenStreamEvent is the JSON structure for a single Qwen CLI stream-json line.
// Qwen Code stream-json output uses the same type taxonomy as Claude Code:
// system, assistant, user, stream_event, result.
type qwenStreamEvent struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype,omitempty"`
	Message struct {
		Content []claudeContentBlock `json:"content,omitempty"`
		Role    string               `json:"role,omitempty"`
	} `json:"message,omitzero"`
	SessionID string `json:"session_id,omitempty"`

	Tools   []string        `json:"tools,omitempty"` // system:init tools list
	Event   json.RawMessage `json:"event,omitempty"` // raw stream event for stream_event type
	Result  string          `json:"result,omitempty"`
	IsError bool            `json:"is_error,omitempty"`
	Usage   qwenResultUsage `json:"usage,omitzero"`
	Error   *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
	DurationMS int `json:"duration_ms,omitempty"`
	NumTurns   int `json:"num_turns,omitempty"`
}

// Stream executes a streaming LLM request via the Qwen Code CLI.
//
// Timeout semantics (see streamtimeout.go): timeout is an idle timeout on the
// subprocess event stream, not wall-clock elapsed time.
func (d *QwenCliDriver) Stream(ctx context.Context, req LLMRequest) (<-chan StreamEvent, error) {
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
	// 56.3: build the prompt once and reuse for both stdin and raw capture
	// (story 56.3 review fix: was calling d.buildPrompt(req) twice).
	prompt := d.buildPrompt(req)
	cmd.Stdin = strings.NewReader(prompt)
	cleanup, err := passQwenSystemPrompt(cmd, req.SystemPrompt)
	if err != nil {
		cancel()
		return nil, NewLLMError("qwen", 0, err)
	}

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		cleanup()
		return nil, fmt.Errorf("failed to create stdout pipe: %w", err)
	}

	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		cancel()
		cleanup()
		return nil, fmt.Errorf("failed to start qwen cli: %w", err)
	}

	// 56.3 raw capture（Stream 路径，裁决 7）：qwen 同 claude，stdin=prompt；
	// tee stdoutPipe 累积原样 stream-json 字节；末尾 cmd.Wait 后 fillCLIResponse。
	sink := rawSinkFromContext(ctx)
	var rawCap *vfs.RawCapture
	var rawStdoutBuf bytes.Buffer
	scannerSrc := io.Reader(stdoutPipe)
	if sink != nil {
		rawCap = newCLIRawCapture()
		fillCLIRequest(rawCap, d.cliCommand, args, prompt, nil)
		sink.set(rawCap)
		scannerSrc = io.TeeReader(stdoutPipe, &rawStdoutBuf)
	}

	ch := make(chan StreamEvent, streamChanBuffer)

	go func() {
		defer close(ch)
		defer cleanup()
		// Story 66.5: group SIGKILL backstop on every goroutine exit path.
		// Registered right after close(ch) so LIFO runs it AFTER cancel() (group
		// SIGTERM) and after any inline cmd.Wait — clears subagent残留.
		defer reapCommandGroup(cmd)
		// Story 66.5 code-review F4: safety-net cmd.Wait on ALL goroutine exit
		// paths. The scanner-loop `case <-ctx.Done(): return` early-returns skip
		// the inline cmd.Wait below, so without this the reaped leader is never
		// wait()'d → zombie + stdout-pipe fd leak (cursor already does this;
		// align claude/codex/qwen). LIFO: registered before cancel so it runs
		// AFTER cancel's group SIGTERM and BEFORE reapCommandGroup's group SIGKILL.
		defer func() { _ = cmd.Wait() }()
		defer cancel()

		scanner := newStreamScanner(scannerSrc)
		for scanner.Scan() {
			idle.Reset()
			line := scanner.Bytes()
			if len(line) == 0 {
				continue
			}

			var evt qwenStreamEvent
			if err := json.Unmarshal(line, &evt); err != nil {
				select {
				case ch <- malformedLine("qwen", line, err):
				case <-ctx.Done():
				}
				continue
			}

			switch evt.Type {
			case "system":
				se := StreamEvent{
					Type:    "system",
					Content: evt.Subtype,
					Data:    systemFrameData(line, evt.Subtype, evt.SessionID, evt.Tools),
				}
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
			case "stream_event":
				// Raw streaming event — uses the same content_block format as Claude API.
				if se := extractClaudeStreamEvent(evt.Event); se != nil {
					select {
					case ch <- *se:
					case <-ctx.Done():
						return
					}
				}
			case "assistant":
				// Forward full message content for message history.
				data := map[string]any{"role": "assistant"}
				if len(evt.Message.Content) > 0 {
					data["content"] = contentBlocksToAny(evt.Message.Content)
				}
				se := StreamEvent{Type: "assistant", Data: data}
				select {
				case ch <- se:
				case <-ctx.Done():
					return
				}
				// Also emit text content events for existing consumers.
				// 消息级 content：subtype 使 kernel 落 events.jsonl（token 级
				// delta 仅刷 heartbeat）。
				for _, c := range evt.Message.Content {
					if c.Type == "text" {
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
					TokensUsed:   evt.Usage.InputTokens + evt.Usage.OutputTokens,
					InputTokens:  evt.Usage.InputTokens,
					OutputTokens: evt.Usage.OutputTokens,
				}
				if evt.IsError {
					se.Type = "error"
					errMsg := evt.Result
					if errMsg == "" && evt.Error != nil {
						errMsg = evt.Error.Message
					}
					if errMsg == "" {
						errMsg = "unknown error (empty result)"
					}
					se.Err = qwenFailure(errMsg)
				} else if evt.Result == "" {
					se.Type = "error"
					se.Err = NewLLMError("qwen", 0, fmt.Errorf("response truncated: no result (possible max_turns limit)"))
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

		scanErr := scanner.Err()

		// No result event received — check exit code and stderr.
		// Always an error: text streamed so far is not a finished answer.
		waitErr := cmd.Wait()
		stderrText := cliErrorText(stderrBuf.String())
		var endErr error
		switch {
		case IsStreamTimeout(ctx):
			endErr = fmt.Errorf("%w%s", ErrTimeout, cliFailureDetail(stderrText, processExitCode(cmd)))
		case scanErr != nil:
			endErr = fmt.Errorf("stream read error: %w", scanErr)
		case waitErr != nil && isQwenMaxTurns(stderrText):
			endErr = ErrMaxTurns
		case waitErr != nil && stderrText != "":
			endErr = errors.New(stderrText)
		case waitErr != nil:
			endErr = fmt.Errorf("qwen cli exited with error: %v", waitErr)
		case stderrText != "":
			endErr = fmt.Errorf("qwen cli stderr: %s", stderrText)
		default:
			endErr = fmt.Errorf("stream ended without a result event: %w", ErrStreamIncomplete)
		}
		sendFinal(parent, ch, StreamEvent{Type: "error", Err: NewLLMError("qwen", 0, endErr)})
		// 56.3 raw capture：no-result 路径同样填 Response。
		if sink != nil && rawCap != nil {
			fillCLIResponse(rawCap, rawStdoutBuf.String(), stderrBuf.String(), processExitCode(cmd))
			sink.set(rawCap)
		}
	}()

	return ch, nil
}

// Info returns metadata about this driver.
func (d *QwenCliDriver) Info() DriverInfo {
	return DriverInfo{
		Name:         "qwen-cli",
		Provider:     "qwen",
		DefaultModel: d.defaultModel,
		DriverType:   DriverQwenCLI,
	}
}

// buildArgs constructs CLI arguments for a Qwen Code CLI invocation.
// The prompt itself is delivered via stdin (qwen --prompt is deprecated in
// favor of positional arg / stdin). The system prompt goes into argv unless it
// is too long for that (see passQwenSystemPrompt).
func (d *QwenCliDriver) buildArgs(req LLMRequest, outputFormat string) []string {
	args := []string{"--output-format", outputFormat, "--yolo"}

	if outputFormat == "stream-json" {
		args = append(args, "--include-partial-messages")
	}

	if req.SystemPrompt != "" && len(req.SystemPrompt) <= maxCLIArgBytes {
		args = append(args, "--system-prompt", req.SystemPrompt)
	}

	model := req.Model
	if model == "" {
		model = d.defaultModel
	}
	if model != "" {
		args = append(args, "--model", model)
	}

	if req.MaxTurns > 0 {
		args = append(args, "--max-session-turns", strconv.Itoa(req.MaxTurns))
	}

	if req.Session != nil {
		args = append(args, "--resume", req.Session.ID)
	}

	args = append(args, d.extraArgs...)

	return args
}

// buildPrompt constructs the prompt for a CLI Agent invocation.
// CLI Agents manage their own agent loop internally, so each Call is an
// independent task, or continues the CLI's own session (LLMRequest.Session).
func (d *QwenCliDriver) buildPrompt(req LLMRequest) string {
	return req.Intent
}
