package llm

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
)

// Story 79.6: provider-reported reasoning token counts reach LLMResponse /
// the done event, identically on Call and Stream, without touching any total.

func doneEvent(t *testing.T, ch <-chan StreamEvent) StreamEvent {
	t.Helper()
	var done StreamEvent
	for ev := range ch {
		if ev.Type == "error" {
			t.Fatalf("stream error: %v", ev.Err)
		}
		if ev.Type == "done" {
			done = ev
		}
	}
	return done
}

func checkReasoning(t *testing.T, name string, resp *LLMResponse, done StreamEvent, want, wantOut int) {
	t.Helper()
	if resp != nil {
		if resp.ReasoningTokens != want {
			t.Errorf("%s call ReasoningTokens = %d, want %d", name, resp.ReasoningTokens, want)
		}
		if resp.OutputTokens != wantOut {
			t.Errorf("%s call OutputTokens = %d, want %d (reasoning must not be folded in)", name, resp.OutputTokens, wantOut)
		}
	}
	if done.ReasoningTokens != want {
		t.Errorf("%s stream ReasoningTokens = %d, want %d", name, done.ReasoningTokens, want)
	}
	if done.OutputTokens != wantOut {
		t.Errorf("%s stream OutputTokens = %d, want %d", name, done.OutputTokens, wantOut)
	}
}

func TestATDD_79_6_Anthropic(t *testing.T) {
	usage := `"usage":{"input_tokens":5,"output_tokens":40,"output_tokens_details":{"thinking_tokens":30}}`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isStreamBody(r) {
			w.Header().Set("Content-Type", "text/event-stream")
			emit := func(event, data string) { _, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data) }
			emit("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","content":[],"model":"c","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":5,"output_tokens":0}}}`)
			emit("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
			emit("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`)
			emit("content_block_stop", `{"type":"content_block_stop","index":0}`)
			// thinking_tokens arrives on message_delta, as on the wire.
			emit("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},`+usage+`}`)
			emit("message_stop", `{"type":"message_stop"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"id":"m","type":"message","role":"assistant","model":"c","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","stop_sequence":null,`+usage+`}`)
	}))
	defer ts.Close()
	d := newAnthropicFor(ts)
	resp, err := d.Call(context.Background(), LLMRequest{Intent: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	ch, err := d.Stream(context.Background(), LLMRequest{Intent: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	checkReasoning(t, "anthropic", resp, doneEvent(t, ch), 30, 40)
	if resp.TokensUsed != 45 {
		t.Errorf("TokensUsed = %d, want 45 (input+output, unchanged)", resp.TokensUsed)
	}
}

func TestATDD_79_6_OpenAIChat(t *testing.T) {
	usage := `"usage":{"prompt_tokens":10,"completion_tokens":50,"total_tokens":60,"completion_tokens_details":{"reasoning_tokens":35}}`
	d, _, cleanup := newTestOpenAIDriver(func(w http.ResponseWriter, r *http.Request) {
		if isStreamBody(r) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"id":"c","object":"chat.completion.chunk","choices":[{"delta":{"content":"ok"},"index":0,"finish_reason":"stop"}]}`)
			writeSSE(w, `{"id":"c","object":"chat.completion.chunk","choices":[],`+usage+`}`)
			writeSSE(w, "[DONE]")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"id":"c","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],`+usage+`}`)
	})
	defer cleanup()
	resp, err := d.Call(context.Background(), LLMRequest{Intent: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	ch, err := d.Stream(context.Background(), LLMRequest{Intent: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	checkReasoning(t, "openai", resp, doneEvent(t, ch), 35, 50)
}

func TestATDD_79_6_Responses(t *testing.T) {
	final := `{"id":"r","object":"response","status":"completed","model":"gpt-5.5","output":[{"type":"message","id":"m","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok","annotations":[]}]}],` +
		`"usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":0},"output_tokens":70,"output_tokens_details":{"reasoning_tokens":64},"total_tokens":80}}`
	ts, _ := respServer(t, 200, final, sse(`{"type":"response.completed","sequence_number":1,"response":`+final+`}`))
	d := respDriver(ts)
	resp, err := d.Call(context.Background(), LLMRequest{Intent: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	ch, err := d.Stream(context.Background(), LLMRequest{Intent: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	checkReasoning(t, "responses", resp, doneEvent(t, ch), 64, 70)
}

// Gemini reports thoughts separately from candidates: OutputTokens stays the
// candidates count, ReasoningTokens is thoughtsTokenCount.
func TestATDD_79_6_Gemini(t *testing.T) {
	chunk := `{"candidates":[{"content":{"parts":[{"text":"ok"}],"role":"model"},"finishReason":"STOP","index":0}],` +
		`"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"thoughtsTokenCount":90,"totalTokenCount":105}}`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("alt") == "sse" {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, chunk)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(chunk))
	}))
	defer ts.Close()
	d := NewGeminiDriver("g", WithGeminiAPIKey("AIza-test"), WithGeminiModel("gemini-3-pro"),
		WithGeminiBaseURL(ts.URL), WithGeminiHTTPClient(ts.Client()))
	resp, err := d.Call(context.Background(), LLMRequest{Intent: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	ch, err := d.Stream(context.Background(), LLMRequest{Intent: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	checkReasoning(t, "gemini", resp, doneEvent(t, ch), 90, 5)
}

func TestHelperProcessCodexReasoning796(t *testing.T) {
	if os.Getenv("GO_TEST_PROCESS_796_CODEX") != "1" {
		return
	}
	for _, l := range []string{
		`{"type":"thread.started","thread_id":"tid-796"}`,
		`{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":0,"output_tokens":30,"reasoning_output_tokens":20}}`,
		`{"type":"turn.completed","usage":{"input_tokens":50,"cached_input_tokens":0,"output_tokens":20,"reasoning_output_tokens":15}}`,
		`{"type":"item.completed","item":{"id":"i","type":"agent_message","text":"done"}}`,
	} {
		_, _ = os.Stdout.WriteString(l + "\n")
	}
	os.Exit(0)
}

func TestHelperProcessClaudeReasoning796(t *testing.T) {
	if os.Getenv("GO_TEST_PROCESS_796_CLAUDE") != "1" {
		return
	}
	_, _ = os.Stdout.WriteString(`{"type":"result","subtype":"success","result":"done","is_error":false,"usage":{"input_tokens":200,"output_tokens":50,"output_tokens_details":{"thinking_tokens":44}}}` + "\n")
	os.Exit(0)
}

func helperBuilder(test, env string) CommandBuilder {
	return func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=" + test, "--"}, args...)...)
		cmd.Env = append(os.Environ(), env+"=1")
		return cmd
	}
}

// codex-cli accumulates reasoning_output_tokens per turn, like output_tokens.
func TestATDD_79_6_CodexCLI(t *testing.T) {
	d := NewCodexCliDriver(CodexWithCommandBuilder(helperBuilder("TestHelperProcessCodexReasoning796", "GO_TEST_PROCESS_796_CODEX")))
	ch, err := d.Stream(context.Background(), LLMRequest{Intent: "x"})
	if err != nil {
		t.Fatal(err)
	}
	checkReasoning(t, "codex-cli", nil, doneEvent(t, ch), 35, 50)
}

func TestATDD_79_6_ClaudeCLI(t *testing.T) {
	d := NewClaudeCliDriver(WithCommandBuilder(helperBuilder("TestHelperProcessClaudeReasoning796", "GO_TEST_PROCESS_796_CLAUDE")))
	ch, err := d.Stream(context.Background(), LLMRequest{Intent: "x"})
	if err != nil {
		t.Fatal(err)
	}
	checkReasoning(t, "claude-cli", nil, doneEvent(t, ch), 44, 50)
}

// No data source → zero, never estimated: payloads without any reasoning
// field leave the count at 0 even with nonzero output.
func TestATDD_79_6_NoSourceStaysZero(t *testing.T) {
	ts := anthropicServer(t, "end_turn")
	defer ts.Close()
	resp, err := newAnthropicFor(ts).Call(context.Background(), LLMRequest{Intent: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.OutputTokens == 0 || resp.ReasoningTokens != 0 {
		t.Errorf("anthropic without output_tokens_details: out=%d reasoning=%d", resp.OutputTokens, resp.ReasoningTokens)
	}
	d := NewCodexCliDriver(CodexWithCommandBuilder(codexUsage666CmdBuilder()))
	ch, _ := d.Stream(context.Background(), LLMRequest{Intent: "x"})
	if done := doneEvent(t, ch); done.OutputTokens == 0 || done.ReasoningTokens != 0 {
		t.Errorf("codex without reasoning_output_tokens: out=%d reasoning=%d", done.OutputTokens, done.ReasoningTokens)
	}
}

// The VFS bridge (vfsfile.go) hand-copies every field from the done event
// into the LLMResponse the kernel decodes: a driver unit test cannot see it.
func TestATDD_79_6_VFSBridgeCarriesReasoning(t *testing.T) {
	d := NewCodexCliDriver(CodexWithCommandBuilder(helperBuilder("TestHelperProcessCodexReasoning796", "GO_TEST_PROCESS_796_CODEX")))
	f := openLLMFile(t, d, "")
	defer f.Close()
	var usageReasoning []any
	f.SetStreamHandler(func(m map[string]any) {
		if m["type"] == "usage" {
			usageReasoning = append(usageReasoning, m["reasoning_tokens"])
		}
	})
	writeStringReq(t, f, `{"intent":"hi"}`)
	resp := readBufferedResponse(t, f)
	if resp.ReasoningTokens != 35 || resp.OutputTokens != 50 {
		t.Errorf("VFS response reasoning=%d output=%d, want 35/50", resp.ReasoningTokens, resp.OutputTokens)
	}
	if len(usageReasoning) != 2 || fmt.Sprint(usageReasoning) != "[20 15]" {
		t.Errorf("mid-stream usage events reasoning_tokens = %v, want [20 15]", usageReasoning)
	}
}

func TestHelperProcessClaudeCallReasoning796(t *testing.T) {
	if os.Getenv("GO_TEST_PROCESS_796_CLAUDE_CALL") != "1" {
		return
	}
	_, _ = os.Stdout.WriteString(`{"type":"result","subtype":"success","result":"ok","is_error":false,"usage":{"input_tokens":100,"output_tokens":20,"output_tokens_details":{"thinking_tokens":12}}}`)
	os.Exit(0)
}

// claude-cli JSON mode (Call path) reads the same structured usage block.
func TestATDD_79_6_ClaudeCLICall(t *testing.T) {
	d := NewClaudeCliDriver(WithCommandBuilder(helperBuilder("TestHelperProcessClaudeCallReasoning796", "GO_TEST_PROCESS_796_CLAUDE_CALL")))
	resp, err := d.Call(context.Background(), LLMRequest{Intent: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.ReasoningTokens != 12 || resp.OutputTokens != 20 {
		t.Errorf("claude-cli call reasoning=%d output=%d, want 12/20", resp.ReasoningTokens, resp.OutputTokens)
	}
}

// Replay (the agtest driver) carries the scripted count on Call and Stream.
func TestATDD_79_6_Replay(t *testing.T) {
	script := writeReplayScript741(t, `version: "1"
responses:
  - content: "done"
    usage:
      input_tokens: 12
      output_tokens: 8
      reasoning_tokens: 6
  - content: "again"
    usage:
      input_tokens: 12
      output_tokens: 8
      reasoning_tokens: 6
`)
	d := NewReplayDriver("replay-test")
	resp, err := d.Call(t.Context(), LLMRequest{Model: script, CallerUUID: "proc-796-call"})
	if err != nil {
		t.Fatal(err)
	}
	ch, err := d.Stream(t.Context(), LLMRequest{Model: script, CallerUUID: "proc-796-stream"})
	if err != nil {
		t.Fatal(err)
	}
	checkReasoning(t, "replay", resp, doneEvent(t, ch), 6, 8)
	if resp.TokensUsed != 20 {
		t.Errorf("replay TokensUsed = %d, want 20 (reasoning not folded in)", resp.TokensUsed)
	}
}

// cursor-cli and qwen-cli have no reasoning source: nonzero usage, zero count.
func TestATDD_79_6_CursorQwenStayZero(t *testing.T) {
	cr, err := NewCursorCliDriver(CursorWithCommandBuilder(cursorMockCmdBuilder("cursor_success"))).Call(context.Background(), LLMRequest{Intent: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if cr.OutputTokens == 0 || cr.ReasoningTokens != 0 {
		t.Errorf("cursor-cli out=%d reasoning=%d, want out>0 reasoning=0", cr.OutputTokens, cr.ReasoningTokens)
	}
	var done *StreamEvent
	for _, ev := range collectStream741(t, NewQwenCliDriver(QwenWithCommandBuilder(qwenMockCmdBuilder("qwen_stream_success")))) {
		if ev.Type == "done" {
			e := ev
			done = &e
		}
	}
	if done == nil || done.OutputTokens == 0 || done.ReasoningTokens != 0 {
		t.Errorf("qwen-cli done = %+v, want out>0 reasoning=0", done)
	}
}
