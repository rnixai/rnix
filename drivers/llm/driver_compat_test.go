package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// recordingServer answers every request with frames and keeps the bodies.
func recordingServer(t *testing.T, frames ...string) (*httptest.Server, *[]string) {
	t.Helper()
	bodies := &[]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		*bodies = append(*bodies, string(b))
		w.Header().Set("Content-Type", "text/event-stream")
		for _, f := range frames {
			_, _ = io.WriteString(w, f+"\n\n")
		}
	}))
	t.Cleanup(srv.Close)
	return srv, bodies
}

// ---- OpenAI ----

func TestOpenAI_ReplayedHistoryShape(t *testing.T) {
	srv, bodies := recordingServer(t, "data: [DONE]")
	d := httpStreamDrivers(srv.URL, 5*time.Second)["openai"]
	ch, err := d.Stream(context.Background(), LLMRequest{SystemPrompt: "s", Messages: []Message{
		{Role: "user", Content: "u"},
		{Role: "assistant", Reasoning: "why <1>", ToolCalls: []ToolCall{{ID: "c1", Name: "TaskList"}}},
		{Role: "tool", ToolCallID: "c1", Content: "none"},
		{Role: "assistant", Content: "text", Reasoning: "why 2"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	for range ch { //nolint:revive // drain
	}
	var body struct {
		Messages []struct {
			Role             string
			Content          any
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string
			ToolCalls        []struct {
				Function struct{ Arguments string }
			} `json:"tool_calls"`
		}
	}
	if err := json.Unmarshal([]byte((*bodies)[0]), &body); err != nil {
		t.Fatal(err)
	}
	m := body.Messages
	if len(m) != 5 {
		t.Fatalf("messages = %d, want 5", len(m))
	}
	if got := m[2].ToolCalls[0].Function.Arguments; got != "{}" {
		t.Errorf("arguments of a call without input = %q, want {}", got)
	}
	if m[2].ReasoningContent != "why <1>" || m[2].Reasoning != "why <1>" || m[4].ReasoningContent != "why 2" || m[4].Content != "text" {
		t.Errorf("reasoning not attached to its own message: %s", (*bodies)[0])
	}
}

func TestOpenAI_InStreamErrorsAreClassified(t *testing.T) {
	for _, tc := range []struct {
		name, errObj string
		check        func(error) bool
	}{
		{"rate limit", `{"message":"slow down","type":"rate_limit_error","code":"rate_limit_exceeded"}`, kindIs(KindThrottle)},
		{"quota", `{"message":"no credit","type":"insufficient_quota","code":"insufficient_quota"}`, kindIs(KindQuota)},
		{"numeric 429", `{"message":"upstream busy","code":429}`, kindIs(KindThrottle)},
		{"numeric 502", `{"message":"Provider returned error","code":502}`, kindIs(KindOverload)},
		{"server error", `{"message":"oops","type":"server_error","code":null}`, kindIs(KindOverload)},
		{"context", `{"message":"too long","type":"invalid_request_error","code":"context_length_exceeded"}`, func(err error) bool { return errors.Is(err, ErrContextLength) }},
		{"bad request", `{"message":"bad stream option","type":"invalid_request_error","code":null}`, func(err error) bool { return errors.Is(err, ErrStreamFailed) }},
		{"auth", `{"message":"bad key","code":401}`, func(err error) bool { return errors.Is(err, ErrAuth) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := recordingServer(t, partialFrames["openai"][0], "data: {\"error\":"+tc.errObj+"}")
			ev := lastEvent(t, httpStreamDrivers(srv.URL, 5*time.Second)["openai"])
			if ev.Type != "error" || !tc.check(ev.Err) {
				t.Errorf("last event = %s %v", ev.Type, ev.Err)
			}
		})
	}
}

func kindIs(want RateLimitKind) func(error) bool {
	return func(err error) bool {
		kind, ok := RateLimitKindOf(err)
		return ok && kind == want
	}
}

// ---- Anthropic ----

func TestAnthropic_InStreamErrorsAreClassified(t *testing.T) {
	for errType, check := range map[string]func(error) bool{
		"overloaded_error":     kindIs(KindOverload),
		"api_error":            kindIs(KindOverload),
		"rate_limit_error":     kindIs(KindThrottle),
		"authentication_error": func(err error) bool { return errors.Is(err, ErrAuth) },
	} {
		t.Run(errType, func(t *testing.T) {
			frames := append(slices.Clone(partialFrames["anthropic"]),
				"event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\""+errType+"\",\"message\":\"sorry\"}}")
			srv, _ := recordingServer(t, frames...)
			ev := lastEvent(t, httpStreamDrivers(srv.URL, 5*time.Second)["anthropic"])
			if ev.Type != "error" || !check(ev.Err) {
				t.Errorf("last event = %s %v", ev.Type, ev.Err)
			}
		})
	}
}

func anthropicToolFrames(stop string, fragments ...string) []string {
	frames := []string{
		partialFrames["anthropic"][0],
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"t1\",\"name\":\"Write\",\"input\":{}}}",
	}
	for _, f := range fragments {
		q, _ := json.Marshal(f)
		frames = append(frames, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":"+string(q)+"}}")
	}
	return append(frames,
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}",
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\""+stop+"\",\"stop_sequence\":null},\"usage\":{\"output_tokens\":9}}",
		"event: message_stop\ndata: {\"type\":\"message_stop\"}")
}

func TestAnthropic_CutOffToolArgumentsAreReported(t *testing.T) {
	for _, tc := range []struct {
		name      string
		frames    []string
		wantError bool
	}{
		{"cut mid-arguments", anthropicToolFrames("max_tokens", "{\"path\":\"a\",", "\"content\":\"half"), true},
		{"cut before arguments", anthropicToolFrames("max_tokens"), true},
		{"complete", anthropicToolFrames("tool_use", "{\"path\":", "\"a\"}"), false},
		{"no arguments", anthropicToolFrames("tool_use"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := recordingServer(t, tc.frames...)
			ev := lastEvent(t, httpStreamDrivers(srv.URL, 5*time.Second)["anthropic"])
			if ev.Type != "done" || len(ev.ToolCalls) != 1 {
				t.Fatalf("last event = %s %v calls=%d", ev.Type, ev.Err, len(ev.ToolCalls))
			}
			if got := ev.ToolCalls[0].ParseError; (got != "") != tc.wantError {
				t.Errorf("ParseError = %q, want error %v", got, tc.wantError)
			}
		})
	}
}

func TestAnthropic_StreamingMaxTokensDefault(t *testing.T) {
	t.Setenv("ANTHROPIC_BASE_URL", "")
	for _, tc := range []struct {
		model     string
		req       LLMRequest
		streaming bool
		want      int64
	}{
		{"claude-opus-5-6", LLMRequest{}, true, 32000},
		{"claude-opus-5-6", LLMRequest{MinOutputTokens: 40000}, true, 40000},
		{"claude-opus-5-6", LLMRequest{}, false, 4096},
		{"claude-3-haiku-20240307", LLMRequest{}, true, 4096},
	} {
		d := NewAnthropicDriver("a", WithAnthropicKey("k"), WithAnthropicModel(tc.model))
		params, _ := d.buildParamsFor(tc.req, nil, tc.streaming)
		if params.MaxTokens != tc.want {
			t.Errorf("%s streaming=%v min=%d: max_tokens = %d, want %d", tc.model, tc.streaming, tc.req.MinOutputTokens, params.MaxTokens, tc.want)
		}
	}
}

// ---- Gemini ----

type geminiWire struct {
	Contents []struct {
		Role  string
		Parts []struct {
			ThoughtSignature string
			Text             string
			FunctionCall     *struct{ ID, Name string }
			FunctionResponse *struct{ ID, Name string }
		}
	}
}

// Two parallel calls without IDs, as Gemini returns them: signatures and names
// must survive the round trip, in one call turn and one response turn.
func TestGemini_ParallelCallsRoundTrip(t *testing.T) {
	srv, bodies := recordingServer(t, "data: {\"candidates\":[{\"finishReason\":\"STOP\",\"content\":{\"role\":\"model\",\"parts\":["+
		"{\"functionCall\":{\"name\":\"Read\",\"args\":{\"path\":\"a\"}},\"thoughtSignature\":\"c2ln\"},"+
		"{\"functionCall\":{\"name\":\"Glob\",\"args\":{}}}]}}]}")
	d := NewGeminiDriver("p", WithGeminiModel("gemini-3-pro"), WithGeminiBaseURL(srv.URL), WithGeminiAPIKey("k"), WithGeminiTimeout(5*time.Second))
	first := lastEvent(t, d)
	if len(first.ToolCalls) != 2 || first.ToolCalls[0].ID == "" || first.ToolCalls[0].ID == first.ToolCalls[1].ID {
		t.Fatalf("calls need distinct IDs: %+v", first.ToolCalls)
	}
	ch, err := d.Stream(context.Background(), LLMRequest{Messages: []Message{
		{Role: "user", Content: "u"},
		{Role: "assistant", ToolCalls: first.ToolCalls, ReasoningBlocks: first.ReasoningBlocks},
		{Role: "tool", ToolCallID: first.ToolCalls[0].ID, Content: "A"},
		{Role: "tool", ToolCallID: first.ToolCalls[1].ID, Content: "B"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	for range ch { //nolint:revive // drain
	}
	raw := (*bodies)[1]
	var w geminiWire
	if err := json.Unmarshal([]byte(raw), &w); err != nil {
		t.Fatal(err)
	}
	if len(w.Contents) != 3 || len(w.Contents[1].Parts) != 2 || len(w.Contents[2].Parts) != 2 {
		t.Fatalf("want user / 2 calls / 2 responses: %s", raw)
	}
	calls, results := w.Contents[1].Parts, w.Contents[2].Parts
	if calls[0].ThoughtSignature != "c2ln" || calls[1].ThoughtSignature != "" {
		t.Errorf("signatures = %q, %q; want the original on the first call only", calls[0].ThoughtSignature, calls[1].ThoughtSignature)
	}
	if results[0].FunctionResponse.Name != "Read" || results[1].FunctionResponse.Name != "Glob" {
		t.Errorf("responses matched to the wrong calls: %s", raw)
	}
	if calls[0].FunctionCall.ID != "" || results[0].FunctionResponse.ID != "" {
		t.Errorf("made-up IDs must not be sent: %s", raw)
	}
}

func TestGemini_ForeignCallsGetPlaceholderSignature(t *testing.T) {
	history := []Message{
		{Role: "user", Content: "old"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "x", Name: "Read"}}},
		{Role: "tool", ToolCallID: "x", Content: "r"},
		{Role: "user", Content: "new"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "y", Name: "Read"}, {ID: "z", Name: "Read"}}},
		{Role: "tool", ToolCallID: "y", Content: "r"},
		{Role: "tool", ToolCallID: "z", Content: "r"},
	}
	for model, want := range map[string]string{"gemini-3.5-flash": "skip_thought_signature_validator", "gemini-2.5-pro": ""} {
		srv, bodies := recordingServer(t, partialFrames["gemini"][0])
		ch, err := NewGeminiDriver("p", WithGeminiModel(model), WithGeminiBaseURL(srv.URL), WithGeminiAPIKey("k")).
			Stream(context.Background(), LLMRequest{Messages: history})
		if err != nil {
			t.Fatal(err)
		}
		for range ch { //nolint:revive // drain
		}
		var w geminiWire
		if err := json.Unmarshal([]byte((*bodies)[0]), &w); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, c := range w.Contents {
			for _, p := range c.Parts {
				if p.FunctionCall != nil {
					// genai encodes []byte as standard base64; same bytes.
					got = append(got, strings.NewReplacer("/", "_", "+", "-").Replace(p.ThoughtSignature))
				}
			}
		}
		if !slices.Equal(got, []string{"", want, ""}) {
			t.Errorf("%s: signatures = %q, want only the first call of the current turn to be %q", model, got, want)
		}
	}
}

func TestGemini_RetriesServerErrors(t *testing.T) {
	old := geminiRetryDelay
	geminiRetryDelay = func(int) time.Duration { return time.Millisecond }
	t.Cleanup(func() { geminiRetryDelay = old })
	for _, tc := range []struct{ status, wantRequests int }{{500, 3}, {502, 3}, {429, 1}, {503, 1}, {400, 1}} {
		var bodies []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			bodies = append(bodies, string(b))
			w.WriteHeader(tc.status)
		}))
		_, err := httpStreamDrivers(srv.URL, 5*time.Second)["gemini"].Call(context.Background(), LLMRequest{Intent: "hi"})
		srv.Close()
		if err == nil || len(bodies) != tc.wantRequests {
			t.Errorf("status %d: %d requests (err %v), want %d", tc.status, len(bodies), err, tc.wantRequests)
		}
		if bodies[len(bodies)-1] != bodies[0] || bodies[0] == "" {
			t.Errorf("status %d: retry sent a different body", tc.status)
		}
	}
}

// Real providers speak HTTP/2, whose transport reports a cancelled request
// differently from HTTP/1.
func TestHTTPStream_IdleTimeoutOverHTTP2(t *testing.T) {
	for name, frames := range partialFrames {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, strings.Join(frames, "\n\n")+"\n\n")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			srv.EnableHTTP2 = true
			srv.StartTLS()
			defer srv.Close()
			const idle = 80 * time.Millisecond
			d := map[string]LLMDriver{
				"openai":           NewOpenAIDriver("p", WithOpenAIBaseURL(srv.URL), WithOpenAIKey("k"), WithOpenAITimeout(idle), WithOpenAIHTTPClient(srv.Client())),
				"openai-responses": NewOpenAIResponsesDriver("p", WithOpenAIBaseURL(srv.URL), WithOpenAIKey("k"), WithOpenAITimeout(idle), WithOpenAIHTTPClient(srv.Client())),
				"anthropic":        NewAnthropicDriver("p", WithAnthropicBaseURL(srv.URL), WithAnthropicKey("k"), WithAnthropicTimeout(idle), WithAnthropicHTTPClient(srv.Client())),
				"gemini":           NewGeminiDriver("p", WithGeminiModel("m"), WithGeminiBaseURL(srv.URL), WithGeminiAPIKey("k"), WithGeminiTimeout(idle), WithGeminiHTTPClient(srv.Client())),
			}[name]
			for range 5 {
				if ev := lastEvent(t, d); ev.Type != "error" || !errors.Is(ev.Err, ErrTimeout) {
					t.Fatalf("last event = %s %v, want ErrTimeout", ev.Type, ev.Err)
				}
			}
		})
	}
}

// ---- CLI ----

func shBuilder(script string) CommandBuilder {
	return func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		if slices.Contains(args, "--help") {
			return exec.CommandContext(ctx, "echo", "--permission-mode")
		}
		return exec.CommandContext(ctx, "sh", "-c", script)
	}
}

func jsonLines(lines ...string) string {
	return "cat <<'EOF'\n" + strings.Join(lines, "\n") + "\nEOF\n"
}

func TestCodex_ErrorLinesDoNotEndTheTurn(t *testing.T) {
	const (
		reconnect = "{\"type\":\"error\",\"message\":\"Reconnecting... 2/5\"}"
		answer    = "{\"type\":\"item.completed\",\"item\":{\"id\":\"i\",\"type\":\"agent_message\",\"text\":\"the answer\"}}"
		completed = "{\"type\":\"turn.completed\",\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}"
		limit     = "You've hit your usage limit. Try again later."
	)
	d := NewCodexCliDriver(CodexWithCommandBuilder(shBuilder(jsonLines(reconnect, answer, completed))))
	if ev := lastEvent(t, d); ev.Type != "done" || ev.Content != "the answer" {
		t.Errorf("recovered session: last event = %s %q %v", ev.Type, ev.Content, ev.Err)
	}
	for name, lines := range map[string][]string{
		"turn.failed": {reconnect, "{\"type\":\"turn.failed\",\"error\":{\"message\":\"" + limit + "\"}}"},
		"error only":  {"{\"type\":\"error\",\"message\":\"" + limit + "\"}"},
	} {
		d := NewCodexCliDriver(CodexWithCommandBuilder(shBuilder(jsonLines(lines...) + "exit 1")))
		if ev := lastEvent(t, d); ev.Type != "error" || !kindIs(KindQuota)(ev.Err) {
			t.Errorf("%s: last event = %s %v, want a quota error", name, ev.Type, ev.Err)
		}
	}
}

func TestCLI_SubscriptionLimitTexts(t *testing.T) {
	for _, msg := range []string{
		"You've hit your session limit · resets 3pm",
		"You've hit your weekly limit · resets Mon",
		"You've hit your Opus limit",
		"You're out of extra usage",
		"You've hit your usage limit. Upgrade to Pro",
		"Quota exceeded. Check your plan and billing details.",
	} {
		if _, err := classifyCliError(msg); !kindIs(KindQuota)(err) {
			t.Errorf("%q classified as %v, want quota", msg, err)
		}
	}
	for _, msg := range []string{
		"API Error: Server is temporarily limiting requests (not your usage limit) · Rate limited",
		"wrote docs about the usage limit",
	} {
		if _, err := classifyCliError(msg); kindIs(KindQuota)(err) {
			t.Errorf("%q must not be a quota error", msg)
		}
	}
}

func TestClaude_RateLimitEventCarriesResetTime(t *testing.T) {
	reset := time.Now().Add(3 * time.Hour).Truncate(time.Second)
	event := func(status string) string {
		return "{\"type\":\"rate_limit_event\",\"rate_limit_info\":{\"status\":\"" + status + "\",\"resetsAt\":" + jsonInt(reset.Unix()) + ",\"rateLimitType\":\"five_hour\"}}"
	}
	const failed = "{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":true,\"result\":\"You've hit your session limit\"}"
	stream := NewClaudeCliDriver(WithCommandBuilder(shBuilder(jsonLines(event("rejected"), failed))))
	ev := lastEvent(t, stream)
	call := NewClaudeCliDriver(WithCommandBuilder(shBuilder(jsonLines("[" + event("rejected") + "," + failed + "]"))))
	_, callErr := call.Call(context.Background(), LLMRequest{Intent: "hi"})
	for name, err := range map[string]error{"stream": ev.Err, "call": callErr} {
		_, resetAt, _, ok := RateLimitWaitOf(err)
		if !kindIs(KindQuota)(err) || !ok || !resetAt.Equal(reset) {
			t.Errorf("%s: err = %v reset = %v (%v), want quota until %v", name, err, resetAt, ok, reset)
		}
	}
	// A warning must not turn an unrelated failure into a quota error.
	other := NewClaudeCliDriver(WithCommandBuilder(shBuilder(jsonLines(event("allowed_warning"),
		"{\"type\":\"result\",\"is_error\":true,\"result\":\"tool crashed\"}"))))
	if ev := lastEvent(t, other); ev.Type != "error" || kindIs(KindQuota)(ev.Err) {
		t.Errorf("last event = %s %v, want a plain error", ev.Type, ev.Err)
	}
}

func jsonInt(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestClaude_BinaryInstalledLaterIsFound(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	t.Setenv("HOME", dir)
	d := NewClaudeCliDriver(WithFallbackBins([]string{"rnix-test-claude"}))
	if ev, err := d.Stream(context.Background(), LLMRequest{Intent: "hi"}); err == nil {
		for range ev { //nolint:revive // drain
		}
		t.Skip("a real claude binary is reachable on this machine")
	}
	script := "#!/bin/sh\ncase \"$*\" in *--help*) echo --permission-mode;; *) echo '{\"type\":\"result\",\"result\":\"ok\"}';; esac\n"
	if err := os.WriteFile(filepath.Join(dir, "rnix-test-claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if ev := lastEvent(t, d); ev.Type != "done" || ev.Content != "ok" {
		t.Errorf("last event = %s %q %v, want the new binary to be used", ev.Type, ev.Content, ev.Err)
	}
}

func TestClaude_ProbeDoesNotWaitForLeftoverChildren(t *testing.T) {
	d := NewClaudeCliDriver(WithCommandBuilder(func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "sh", "-c", "echo --permission-mode; sleep 20 &")
	}))
	start := time.Now()
	caps := d.ensureCapabilities()
	if el := time.Since(start); el > 10*time.Second || !caps.permissionMode {
		t.Errorf("probe took %v, caps %+v", el, caps)
	}
}
