package llm

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/rnixai/rnix/vfs"
)

const (
	// CodexDefaultModel is the default Codex model to use.
	CodexDefaultModel = "codex-mini-latest"
	// CodexDefaultSandboxMode preserves the old `--full-auto` exec sandbox
	// behavior without using the deprecated alias.
	CodexDefaultSandboxMode = "workspace-write"
	// CodexDefaultTimeout is the default timeout for a single Codex CLI invocation.
	// Codex exec tasks with tool use can take several minutes.
	CodexDefaultTimeout = CLIDefaultTimeout
)

// CodexCliDriver implements LLMDriver by invoking the Codex CLI (codex exec).
type CodexCliDriver struct {
	cliCommand     string
	defaultModel   string
	defaultTimeout time.Duration
	graceSec       int
	cmdBuilder     CommandBuilder
	extraArgs      []string
	effort         string
	sandboxMode    string
}

// CodexCliOption configures a CodexCliDriver.
type CodexCliOption func(*CodexCliDriver)

// CodexWithModel sets the default model for the driver.
func CodexWithModel(model string) CodexCliOption {
	return func(d *CodexCliDriver) {
		d.defaultModel = model
	}
}

// CodexWithTimeout sets the default timeout for the driver.
func CodexWithTimeout(timeout time.Duration) CodexCliOption {
	return func(d *CodexCliDriver) {
		d.defaultTimeout = timeout
	}
}

// CodexWithGrace sets the grace period (seconds) between SIGTERM and SIGKILL.
// 0 = DefaultGracePeriod.
func CodexWithGrace(graceSec int) CodexCliOption {
	return func(d *CodexCliDriver) {
		d.graceSec = graceSec
	}
}

// CodexWithCommand sets the CLI binary name for the driver.
func CodexWithCommand(cmd string) CodexCliOption {
	return func(d *CodexCliDriver) {
		d.cliCommand = cmd
	}
}

// CodexWithCommandBuilder sets a custom CommandBuilder for the driver.
func CodexWithCommandBuilder(cb CommandBuilder) CodexCliOption {
	return func(d *CodexCliDriver) {
		d.cmdBuilder = cb
	}
}

// CodexWithExtraArgs appends additional CLI arguments to every invocation.
func CodexWithExtraArgs(args []string) CodexCliOption {
	return func(d *CodexCliDriver) {
		d.extraArgs = args
	}
}

// CodexWithReasoningEffort appends `-c model_reasoning_effort=<value>` to every
// invocation when set. The value is passed through verbatim (no validation/
// mapping); Codex itself validates. Appended before extraArgs and the prompt.
// Empty = no flag.
func CodexWithReasoningEffort(effort string) CodexCliOption {
	return func(d *CodexCliDriver) {
		d.effort = effort
	}
}

// CodexWithSandboxMode appends `--sandbox <mode>` to every invocation when set.
// Empty = default workspace-write in buildArgs.
func CodexWithSandboxMode(mode string) CodexCliOption {
	return func(d *CodexCliDriver) {
		d.sandboxMode = mode
	}
}

// resolveEffort returns the per-request reasoning effort override, or the
// driver instance default (d.effort) when the request leaves it empty.
// Value is passed through verbatim (no validation/mapping). Computed per call
// (buildArgs already receives req).
func (d *CodexCliDriver) resolveEffort(req LLMRequest) string {
	if req.ReasoningEffort != "" {
		return req.ReasoningEffort
	}
	return d.effort
}

func (d *CodexCliDriver) resolveSandboxMode() string {
	if d.sandboxMode != "" {
		return d.sandboxMode
	}
	return CodexDefaultSandboxMode
}

// NewCodexCliDriver creates a new CodexCliDriver with the given options.
func NewCodexCliDriver(opts ...CodexCliOption) *CodexCliDriver {
	d := &CodexCliDriver{
		cliCommand:     "codex",
		defaultModel:   CodexDefaultModel,
		defaultTimeout: CodexDefaultTimeout,
		cmdBuilder:     defaultCommandBuilder,
	}
	for _, opt := range opts {
		opt(d)
	}
	return d
}

// codexItem is one entry of the thread (codex-rs exec/src/exec_events.rs).
type codexItem struct {
	ID      string `json:"id,omitempty"`
	Type    string `json:"type,omitempty"`
	Text    string `json:"text,omitempty"`
	Command string `json:"command,omitempty"`
	Status  string `json:"status,omitempty"`
	// Codex 0.14x 实测 schema（调查 codex-cli-observability-parity）：
	// command_execution 的输出字段是 aggregated_output（非 output），
	// 另携带 exit_code；collab_tool_call（multi_agent_v2）携带 tool
	// （wait/spawn_agent/...）；error item 携带 message。
	AggregatedOutput string `json:"aggregated_output,omitempty"`
	ExitCode         *int   `json:"exit_code,omitempty"`
	Tool             string `json:"tool,omitempty"`
	Message          string `json:"message,omitempty"`

	Changes []codexFileChange `json:"changes,omitempty"` // file_change

	// mcp_tool_call
	Server    string          `json:"server,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Result    *struct {
		Content           []map[string]any `json:"content"`
		StructuredContent json.RawMessage  `json:"structured_content"`
	} `json:"result,omitempty"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`

	Query  string          `json:"query,omitempty"`  // web_search
	Action json.RawMessage `json:"action,omitempty"` // web_search
	Items  json.RawMessage `json:"items,omitempty"`  // todo_list
}

type codexFileChange struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
}

// codexStreamEvent represents a single JSONL event from `codex exec --json`.
type codexStreamEvent struct {
	Type     string     `json:"type"`
	ThreadID string     `json:"thread_id,omitempty"`
	Item     *codexItem `json:"item,omitempty"`
	Usage    *struct {
		InputTokens       int `json:"input_tokens"`
		CachedInputTokens int `json:"cached_input_tokens,omitempty"`
		OutputTokens      int `json:"output_tokens"`
		// Story 79.6: codex-rs exec_events.rs Usage.reasoning_output_tokens
		// (subset of output_tokens). Absent in older CLIs → 0.
		ReasoningOutputTokens int `json:"reasoning_output_tokens,omitempty"`
	} `json:"usage,omitempty"`
	Message string `json:"message,omitempty"` // error event message
	Error   *struct {
		Message string `json:"message,omitempty"`
	} `json:"error,omitempty"` // turn.failed
}

// codexFailure classifies a failure message reported by codex.
func codexFailure(msg string) error {
	return cliReportedError("codex", msg)
}

// Call executes a synchronous LLM request via the Codex CLI.
// In non-JSON mode, Codex streams progress to stderr and prints only the final
// agent message to stdout.
func (d *CodexCliDriver) Call(ctx context.Context, req LLMRequest) (*LLMResponse, error) {
	timeout := time.Duration(req.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = d.defaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := d.buildArgs(req, false)
	prompt := d.buildPrompt(req)
	cmd := d.cmdBuilder(ctx, d.cliCommand, args...)
	configureCommandGrace(cmd, d.graceSec)
	configureCommandDir(cmd, req.ProjectDir)
	configureCommandRnixParentEnv(cmd, req)
	cmd.Stdin = strings.NewReader(prompt)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	// 56.3 raw capture: 在 buildArgs 之后、cmd.Run() 之前填 Request（保留请求形态
	// 即便后续执行失败）；cmd.Run 返回后再填 Response（stdout/stderr 此时已为终态）。
	// codex-cli 的 prompt 走 stdin（argv 末尾是 "-"）。
	sink := rawSinkFromContext(ctx)
	var rawCap *vfs.RawCapture
	if sink != nil {
		rawCap = newCLIRawCapture()
		fillCLIRequest(rawCap, d.cliCommand, args, prompt, nil)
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
		return nil, NewLLMError("codex", 0, ErrTimeout)
	}

	content := strings.TrimSpace(stdout.String())

	if err != nil {
		errMsg := cliErrorText(stderr.String())
		if errMsg == "" {
			errMsg = content
		}
		if errMsg == "" {
			errMsg = fmt.Sprintf("codex cli exited with error: %v", err)
		}
		return nil, codexFailure(errMsg)
	}

	if content == "" {
		return nil, NewLLMError("codex", 0, fmt.Errorf("response truncated: no output from codex exec"))
	}

	// Non-JSON mode: no token usage available.
	return &LLMResponse{
		Content: content,
	}, nil
}

// Stream executes a streaming LLM request via the Codex CLI with --json output.
//
// Timeout semantics (see streamtimeout.go): the timeout value applies as an
// idle timeout — the context is cancelled only when no event flows from the
// codex subprocess for `timeout`. Long agent loops that continuously emit
// tool calls and messages will NOT be killed by wall-clock elapsed time.
func (d *CodexCliDriver) Stream(ctx context.Context, req LLMRequest) (<-chan StreamEvent, error) {
	timeout := time.Duration(req.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = d.defaultTimeout
	}
	parent := ctx
	ctx, idle, cancel := NewIdleTimer(parent, timeout)

	args := d.buildArgs(req, true)
	prompt := d.buildPrompt(req)
	cmd := d.cmdBuilder(ctx, d.cliCommand, args...)
	configureCommandGrace(cmd, d.graceSec)
	configureCommandDir(cmd, req.ProjectDir)
	configureCommandRnixParentEnv(cmd, req)
	cmd.Stdin = strings.NewReader(prompt)

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to create stdout pipe: %w", err)
	}

	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("failed to start codex cli: %w", err)
	}

	// 56.3 raw capture（Stream 路径，裁决 7 时序铁律）：
	//   1. 先填 Request（buildArgs 之后即可，prompt 走 stdin）
	//   2. tee stdoutPipe → rawStdoutBuf 累积原样 stream-json 字节
	//   3. goroutine 末尾（scanner 循环之后、close(ch) 触发之前）显式 cmd.Wait
	//      取 exit code → fillCLIResponse → sink.set；不塞 defer（LIFO 易错）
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

		var lastUsage struct {
			inputTokens       int
			outputTokens      int
			cachedInputTokens int
			reasoningTokens   int
		}
		var lastAgentMessage string
		var sawTurnCompleted, usageRebased bool
		var turnFailure string // turn.failed message; "" = the turn did not fail
		var lastErrorLine string
		var scanErr error
		items := codexItems{started: make(map[string]bool)}

		scanner := newStreamScanner(scannerSrc)
		for scanner.Scan() {
			idle.Reset()
			line := scanner.Bytes()
			if len(line) == 0 {
				continue
			}

			var evt codexStreamEvent
			if err := json.Unmarshal(line, &evt); err != nil {
				select {
				case ch <- malformedLine("codex", line, err):
				case <-ctx.Done():
				}
				continue
			}

			switch evt.Type {
			case "thread.started":
				data := map[string]any{"subtype": "init"}
				if evt.ThreadID != "" {
					data["thread_id"] = evt.ThreadID
				}
				se := StreamEvent{
					Type:    "system",
					Content: "init",
					Data:    data,
				}
				select {
				case ch <- se:
				case <-ctx.Done():
					return
				}

			case "item.started", "item.updated", "item.completed":
				if evt.Item == nil {
					continue
				}
				if evt.Type == "item.completed" && evt.Item.Type == "agent_message" {
					lastAgentMessage = evt.Item.Text
				}
				for _, se := range items.events(evt.Type, evt.Item) {
					select {
					case ch <- se:
					case <-ctx.Done():
						return
					}
				}

			case "turn.completed":
				sawTurnCompleted = true
				turnFailure = ""
				if evt.Usage != nil {
					// A continued thread reports totals since it was created.
					if s := req.Session; s != nil && !usageRebased {
						usageRebased = true
						if evt.Usage.InputTokens >= s.InputTokens && evt.Usage.OutputTokens >= s.OutputTokens {
							evt.Usage.InputTokens -= s.InputTokens
							evt.Usage.OutputTokens -= s.OutputTokens
							evt.Usage.CachedInputTokens = max(evt.Usage.CachedInputTokens-s.CachedInputTokens, 0)
							evt.Usage.ReasoningOutputTokens = max(evt.Usage.ReasoningOutputTokens-s.ReasoningTokens, 0)
						}
					}
					lastUsage.inputTokens += evt.Usage.InputTokens
					lastUsage.outputTokens += evt.Usage.OutputTokens
					lastUsage.cachedInputTokens += evt.Usage.CachedInputTokens
					lastUsage.reasoningTokens += evt.Usage.ReasoningOutputTokens
					// Story 66.6: emit this turn's usage as a mid-stream delta
					// (evt.Usage is per-turn — the `+=` accumulation above is the
					// proof) so the kernel previews token growth during the long
					// codex session. The `done` event still carries the authoritative
					// accumulated total; this is discarded at the step boundary.
					// code-review: skip zero-usage turns (mirror the claude_cli.go
					// guard) so we don't emit a spurious usage{0} event that only
					// re-stamps provenance without moving the counter.
					if evt.Usage.InputTokens != 0 || evt.Usage.OutputTokens != 0 {
						select {
						case ch <- StreamEvent{
							Type:              "usage",
							TokensUsed:        evt.Usage.InputTokens + evt.Usage.OutputTokens,
							InputTokens:       evt.Usage.InputTokens,
							OutputTokens:      evt.Usage.OutputTokens,
							CachedInputTokens: evt.Usage.CachedInputTokens,
							ReasoningTokens:   evt.Usage.ReasoningOutputTokens,
						}:
						case <-ctx.Done():
							return
						}
					}
				}

			case "turn.failed":
				turnFailure = cmp.Or(evt.Message, lastErrorLine, "turn failed")
				if evt.Error != nil && evt.Error.Message != "" {
					turnFailure = evt.Error.Message
				}

			case "error":
				// Not terminal: codex also reports recoverable trouble this way
				// ("Reconnecting... 2/5") and carries on with the turn. Only
				// turn.completed / turn.failed / a missing end decide the outcome.
				lastErrorLine = cmp.Or(evt.Message, "unknown error")
				select {
				case ch <- StreamEvent{Type: "item", Content: "error", Data: map[string]any{"item_type": "error", "message": lastErrorLine}}:
				case <-ctx.Done():
					return
				}
			}
		}

		if err := scanner.Err(); err != nil {
			scanErr = err
		}

		// Emit done event with the last agent message and accumulated usage.
		se := StreamEvent{
			Type:              "done",
			Content:           lastAgentMessage,
			TokensUsed:        lastUsage.inputTokens + lastUsage.outputTokens,
			InputTokens:       lastUsage.inputTokens,
			OutputTokens:      lastUsage.outputTokens,
			CachedInputTokens: lastUsage.cachedInputTokens,
			ReasoningTokens:   lastUsage.reasoningTokens,
		}
		if IsStreamTimeout(ctx) {
			_ = cmd.Wait()
			se.Type = "error"
			se.Err = NewLLMError("codex", 0, fmt.Errorf("%w%s",
				ErrTimeout, cliFailureDetail(stderrBuf.String(), processExitCode(cmd))))
		} else if scanErr != nil {
			_ = cmd.Wait()
			se.Type = "error"
			se.Err = NewLLMError("codex", 0, fmt.Errorf("stream read error: %w%s",
				scanErr, cliFailureDetail(stderrBuf.String(), processExitCode(cmd))))
		} else if turnFailure != "" {
			_ = cmd.Wait()
			se.Type = "error"
			se.Err = codexFailure(turnFailure)
		} else if !sawTurnCompleted && lastErrorLine != "" {
			_ = cmd.Wait()
			se.Type = "error"
			se.Err = codexFailure(lastErrorLine)
		} else if lastAgentMessage == "" {
			// 56.7 (G5): Wait BEFORE composing the error — the scanner loop is
			// done so stdout is drained and Wait is safe (claude no-result 路径
			// 范本); reading stderrBuf without Wait would race the subprocess.
			// The done path below keeps its original send-then-Wait order so
			// normal completion is never delayed. Double Wait is harmless
			// ("Wait was already called" is discarded via _).
			_ = cmd.Wait()
			se.Type = "error"
			se.Err = NewLLMError("codex", 0, fmt.Errorf("response truncated: no agent message received%s",
				cliFailureDetail(stderrBuf.String(), processExitCode(cmd))))
		} else if !sawTurnCompleted {
			_ = cmd.Wait()
			se.Type = "error"
			se.Err = NewLLMError("codex", 0, fmt.Errorf("response truncated: stream ended before turn.completed%s",
				cliFailureDetail(stderrBuf.String(), processExitCode(cmd))))
		}
		sendFinal(parent, ch, se)

		_ = cmd.Wait()

		// 56.3 raw capture（Stream 路径裁决 7）：scanner 循环 + cmd.Wait 完成后
		// 才填 Response——此刻 stream-json 已被 tee 累积到 rawStdoutBuf，stderr
		// 已收尾，exit code 经 cmd.ProcessState 可用。set 必须在 close(ch)
		// （defer LIFO 最先执行）触发前完成，否则 LLMFile.range ch 退出后
		// sink.get() 取到的可能是仅含 Request 的过早态。
		if sink != nil && rawCap != nil {
			fillCLIResponse(rawCap, rawStdoutBuf.String(), stderrBuf.String(), processExitCode(cmd))
			sink.set(rawCap)
		}
	}()

	return ch, nil
}

// Info returns metadata about this driver.
func (d *CodexCliDriver) Info() DriverInfo {
	return DriverInfo{
		Name:            "codex-cli",
		Provider:        "codex",
		DefaultModel:    d.defaultModel,
		DriverType:      DriverCodexCLI,
		ReasoningEffort: d.effort,
	}
}

// buildArgs constructs CLI arguments for a Codex exec invocation.
func (d *CodexCliDriver) buildArgs(req LLMRequest, jsonMode bool) []string {
	args := []string{"exec", "--sandbox", d.resolveSandboxMode()}

	if jsonMode {
		args = append(args, "--json")
	}

	model := req.Model
	if model == "" {
		model = d.defaultModel
	}
	if model != "" {
		args = append(args, "-m", model)
	}

	// Reasoning effort: passthrough via `-c model_reasoning_effort=<value>`,
	// only when configured (no validation). Before extraArgs and prompt.
	if effort := d.resolveEffort(req); effort != "" {
		args = append(args, "-c", "model_reasoning_effort="+effort)
	}

	// Codex refuses to run outside a git repository unless told otherwise. The
	// working directory was chosen by whoever ran the task, and the sandbox mode
	// is what limits codex, so a plain directory is fine.
	if !slices.Contains(d.extraArgs, "--skip-git-repo-check") {
		args = append(args, "--skip-git-repo-check")
	}

	args = append(args, d.extraArgs...)

	if req.Session != nil {
		sub := "resume"
		if req.Session.Fork {
			sub = "fork"
		}
		args = append(args, sub, req.Session.ID)
	}

	// "-" makes codex read the prompt from stdin. As an argument it would fail
	// from 128 KiB on, the Linux limit for a single one.
	args = append(args, "-")

	return args
}

// buildPrompt constructs the prompt for a CLI Agent invocation.
// Codex CLI has no --system-prompt flag, so system instructions are prepended to the prompt.
// CLI Agents manage their own agent loop internally, so each Call is an
// independent task, or continues the CLI's own session (LLMRequest.Session).
func (d *CodexCliDriver) buildPrompt(req LLMRequest) string {
	if req.SystemPrompt != "" && req.Session == nil {
		return fmt.Sprintf("[System Instructions]\n%s\n\n[Task]\n%s", req.SystemPrompt, req.Intent)
	}
	return req.Intent
}
