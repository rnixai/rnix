package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/openai/openai-go/v3/responses"
)

// --- fixtures -------------------------------------------------------------

const respCompletedJSON = `{"id":"resp_1","object":"response","status":"completed","model":"gpt-5.5",` +
	`"output":[{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"think "}]},` +
	`{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Hello","annotations":[]}]}],` +
	`"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":40},"output_tokens":20,"output_tokens_details":{"reasoning_tokens":8},"total_tokens":120}}`

const respIncompleteJSON = `{"id":"resp_2","object":"response","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"model":"gpt-5.5",` +
	`"output":[{"type":"message","id":"msg_1","role":"assistant","status":"incomplete","content":[{"type":"output_text","text":"Hel","annotations":[]}]}],` +
	`"usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":0},"output_tokens":16,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":26}}`

func sse(lines ...string) string {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString("data: " + l + "\n\n")
	}
	return b.String()
}

func streamOK(final string) string {
	return sse(
		`{"type":"response.created","sequence_number":0,"response":{"id":"resp_1","status":"in_progress","output":[]}}`,
		`{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","output_index":0,"summary_index":0,"delta":"think ","sequence_number":1}`,
		`{"type":"response.output_text.delta","item_id":"msg_1","output_index":1,"content_index":0,"delta":"Hel","sequence_number":2}`,
		`{"type":"response.output_text.delta","item_id":"msg_1","output_index":1,"content_index":0,"delta":"lo","sequence_number":3}`,
		`{"type":"response.completed","sequence_number":4,"response":`+final+`}`,
	)
}

type respCapture struct {
	mu     sync.Mutex
	bodies []string
}

func (c *respCapture) last() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.bodies) == 0 {
		return ""
	}
	return c.bodies[len(c.bodies)-1]
}

// respServer answers JSON for non-streaming and SSE for streaming requests.
func respServer(t *testing.T, status int, jsonBody, sseBody string) (*httptest.Server, *respCapture) {
	t.Helper()
	c := &respCapture{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.bodies = append(c.bodies, string(b))
		c.mu.Unlock()
		if r.URL.Path != "/responses" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if strings.Contains(string(b), `"stream":true`) && status == 200 {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = io.WriteString(w, sseBody)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, jsonBody)
	}))
	t.Cleanup(ts.Close)
	return ts, c
}

func respDriver(ts *httptest.Server, opts ...OpenAIOption) *OpenAIResponsesDriver {
	base := []OpenAIOption{WithOpenAIBaseURL(ts.URL), WithOpenAIKey("sk-test"), WithOpenAIModel("gpt-5.5")}
	return NewOpenAIResponsesDriver("oai", append(base, opts...)...)
}

func drainStream(t *testing.T, ch <-chan StreamEvent) (content, reasoning string, done StreamEvent, err error) {
	t.Helper()
	for ev := range ch {
		switch ev.Type {
		case "content":
			content += ev.Content
		case "reasoning":
			reasoning += ev.Content
		case "done":
			done = ev
		case "error":
			err = ev.Err
		}
	}
	return
}

// --- AC2 request shape ----------------------------------------------------

// Byte snapshot of the default request: store=false explicit, summary auto,
// no include / truncation / previous_response_id.
func TestATDD_79_5a_DefaultRequestSnapshot(t *testing.T) {
	p := buildResponsesParams(LLMRequest{Intent: "hi"}, responsesOptions{Model: "gpt-5.5"}, nil)
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	// Story 79.5b: include reasoning.encrypted_content joined the default
	// request (expected snapshot change).
	want := `{"store":false,"include":["reasoning.encrypted_content"],"input":[{"content":"hi","role":"user"}],"model":"gpt-5.5","reasoning":{"summary":"auto"}}`
	if string(b) != want {
		t.Errorf("default request drifted:\n got %s\nwant %s", b, want)
	}
}

func TestATDD_79_5a_RequestMapping(t *testing.T) {
	ts, c := respServer(t, 200, respCompletedJSON, "")
	temp := 0.3
	_, err := respDriver(ts, WithOpenAIReasoningEffort("high"), WithOpenAIMaxTokens(500)).Call(context.Background(), LLMRequest{
		SystemPrompt: "be brief",
		Temperature:  &temp,
		Messages: []Message{
			{Role: "user", Content: "q1"},
			{Role: "assistant", Content: "a1", ToolCalls: []ToolCall{{ID: "call_9", Name: "Read", Input: map[string]any{"path": "x"}}}},
			{Role: "tool", ToolCallID: "call_9", Content: "file body"},
			{Role: "user", Content: "q2"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	body := c.last()
	for _, want := range []string{
		`"store":false`, `"instructions":"be brief"`, `"max_output_tokens":500`,
		`"effort":"high"`, `"summary":"auto"`, `"model":"gpt-5.5"`, `"temperature":0.3`,
		`{"content":"a1","role":"assistant"}`,
		`"call_id":"call_9"`, `"type":"function_call"`, `"arguments":"{\"path\":\"x\"}"`,
		`"type":"function_call_output"`, `"output":"file body"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("request missing %s:\n%s", want, body)
		}
	}
	for _, banned := range []string{"previous_response_id", "truncation", "max_tokens\"", "max_completion_tokens", "messages"} {
		if strings.Contains(body, banned) {
			t.Errorf("request must not carry %s:\n%s", banned, body)
		}
	}
	// The function_call must come after the assistant text and before its output.
	ia, ic, io := strings.Index(body, `"a1"`), strings.Index(body, `"function_call"`), strings.Index(body, `"function_call_output"`)
	if ia >= ic || ic >= io {
		t.Errorf("history order broken (assistant=%d call=%d output=%d)", ia, ic, io)
	}
}

func TestATDD_79_5a_PerRequestOverrides(t *testing.T) {
	ts, c := respServer(t, 200, respCompletedJSON, "")
	_, err := respDriver(ts, WithOpenAIReasoningEffort("low"), WithOpenAIMaxTokens(100)).Call(context.Background(),
		LLMRequest{Intent: "hi", Model: "gpt-6", ReasoningEffort: "xhigh", MaxTokens: 9000})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"model":"gpt-6"`, `"effort":"xhigh"`, `"max_output_tokens":9000`} {
		if !strings.Contains(c.last(), want) {
			t.Errorf("override missing %s: %s", want, c.last())
		}
	}
}

func TestATDD_79_5a_SummaryConfig(t *testing.T) {
	ts, c := respServer(t, 200, respCompletedJSON, "")
	if _, err := respDriver(ts, WithOpenAIReasoningSummary(ResponsesSummaryOff)).Call(context.Background(), LLMRequest{Intent: "hi"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(c.last(), "summary") {
		t.Errorf("summary=off must send no summary field: %s", c.last())
	}
	if _, err := respDriver(ts, WithOpenAIReasoningSummary("detailed")).Call(context.Background(), LLMRequest{Intent: "hi"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c.last(), `"summary":"detailed"`) {
		t.Errorf("summary must pass through verbatim: %s", c.last())
	}
}

// --- AC3 response mapping, Call == Stream ---------------------------------

func TestATDD_79_5a_CallStreamConsistent(t *testing.T) {
	for _, tc := range []struct {
		name, final, wantContent, wantReasoning, wantStop string
		in, out, cached, total                            int
	}{
		{"completed", respCompletedJSON, "Hello", "think ", "completed", 100, 20, 40, 120},
		{"incomplete", respIncompleteJSON, "Hel", "", "max_output_tokens", 10, 16, 0, 26},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sseBody := streamOK(tc.final)
			if tc.name == "incomplete" {
				sseBody = sse(
					`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"Hel","sequence_number":1}`,
					`{"type":"response.incomplete","sequence_number":2,"response":`+tc.final+`}`)
			}
			ts, _ := respServer(t, 200, tc.final, sseBody)
			d := respDriver(ts)

			r, err := d.Call(context.Background(), LLMRequest{Intent: "hi"})
			if err != nil {
				t.Fatal(err)
			}
			ch, err := d.Stream(context.Background(), LLMRequest{Intent: "hi"})
			if err != nil {
				t.Fatal(err)
			}
			content, reasoning, done, serr := drainStream(t, ch)
			if serr != nil {
				t.Fatal(serr)
			}
			for _, got := range []struct {
				name                     string
				content, reasoning, stop string
				in, out, cached, total   int
			}{
				{"call", r.Content, r.Reasoning, r.StopReason, r.InputTokens, r.OutputTokens, r.CachedInputTokens, r.TokensUsed},
				{"stream", content, reasoning, done.StopReason, done.InputTokens, done.OutputTokens, done.CachedInputTokens, done.TokensUsed},
			} {
				if got.content != tc.wantContent || got.reasoning != tc.wantReasoning || got.stop != tc.wantStop ||
					got.in != tc.in || got.out != tc.out || got.cached != tc.cached || got.total != tc.total {
					t.Errorf("%s: got %+v", got.name, got)
				}
			}
		})
	}
}

// Reasoning summaries are not answers: no back-fill into empty Content.
func TestATDD_79_5a_NoReasoningBackfill(t *testing.T) {
	only := `{"id":"r","object":"response","status":"completed","model":"m","output":[{"type":"reasoning","id":"rs","summary":[{"type":"summary_text","text":"why"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2,"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":1}}}`
	ts, _ := respServer(t, 200, only, "")
	r, err := respDriver(ts).Call(context.Background(), LLMRequest{Intent: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if r.Content != "" || r.Reasoning != "why" {
		t.Errorf("content=%q reasoning=%q", r.Content, r.Reasoning)
	}
}

// --- AC4 errors -----------------------------------------------------------

func TestATDD_79_5a_InStreamErrors(t *testing.T) {
	failed := func(code, msg string) string {
		return `{"type":"response.failed","sequence_number":2,"response":{"id":"r","object":"response","status":"failed","model":"m","output":[],` +
			`"error":{"code":"` + code + `","message":"` + msg + `"}}}`
	}
	errEv := func(code, msg string) string {
		return `{"type":"error","code":"` + code + `","message":"` + msg + `","param":null,"sequence_number":2}`
	}
	partial := `{"type":"response.output_text.delta","item_id":"m","output_index":0,"content_index":0,"delta":"half","sequence_number":1}`
	for _, tc := range []struct {
		name string
		line string
		want error
	}{
		{"error/rate_limit", errEv("rate_limit_exceeded", "slow down"), ErrRateLimitThrottle},
		{"error/quota", errEv("insufficient_quota", "no money"), ErrQuotaExhausted},
		{"error/spend_limit", errEv("project_spend_limit_exceeded", "cap"), ErrQuotaExhausted},
		{"failed/server_error", failed("server_error", "oops"), ErrServerOverloaded},
		{"error/context", errEv("context_length_exceeded", "too long"), ErrContextLength},
		{"failed/unknown", failed("invalid_prompt", "upstream stream connection timeout"), ErrStreamFailed},
		// Non-standard data line: the SDK turns a top-level "error" key into a StreamError.
		{"nonstandard/quota", `{"error":"You exceeded your current quota: insufficient_quota"}`, ErrQuotaExhausted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := respServer(t, 200, "", sse(partial, tc.line))
			ch, err := respDriver(ts).Stream(context.Background(), LLMRequest{Intent: "hi"})
			if err != nil {
				t.Fatal(err)
			}
			_, _, done, serr := drainStream(t, ch)
			if done.Type == "done" {
				t.Fatal("a failed stream must not produce a done event")
			}
			if !errors.Is(serr, tc.want) {
				t.Errorf("err = %v, want %v", serr, tc.want)
			}
		})
	}
}

func TestATDD_79_5a_UnknownFailureNotRateLimit(t *testing.T) {
	err := responsesStreamFailure("oai", "invalid_prompt", "rate limit words inside a prompt error")
	if !errors.Is(err, ErrStreamFailed) || errors.Is(err, ErrRateLimit) {
		t.Errorf("a coded failure must be decided by its code, not message words: %v", err)
	}
}

// A stream that ends without a terminal event is an interrupted response.
func TestATDD_79_5a_IncompleteStream(t *testing.T) {
	ts, _ := respServer(t, 200, "", sse(
		`{"type":"response.output_text.delta","item_id":"m","output_index":0,"content_index":0,"delta":"half","sequence_number":1}`))
	ch, err := respDriver(ts).Stream(context.Background(), LLMRequest{Intent: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	content, _, done, serr := drainStream(t, ch)
	if done.Type == "done" || !errors.Is(serr, ErrStreamIncomplete) {
		t.Errorf("content=%q done=%v err=%v: want ErrStreamIncomplete and no done", content, done.Type, serr)
	}
}

func TestATDD_79_5a_HTTPErrorsShareClassifier(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   error
	}{
		{429, `{"error":{"message":"You exceeded your current quota","type":"insufficient_quota","code":"insufficient_quota"}}`, ErrQuotaExhausted},
		{429, `{"error":{"message":"Rate limit reached","type":"requests","code":"rate_limit_exceeded"}}`, ErrRateLimitThrottle},
		{400, `{"error":{"message":"too long","type":"invalid_request_error","code":"context_length_exceeded"}}`, ErrContextLength},
		{401, `{"error":{"message":"bad key","type":"invalid_request_error","code":"invalid_api_key"}}`, ErrAuth},
	} {
		ts, _ := respServer(t, tc.status, tc.body, "")
		if _, err := respDriver(ts).Call(context.Background(), LLMRequest{Intent: "hi"}); !errors.Is(err, tc.want) {
			t.Errorf("%d: err=%v want %v", tc.status, err, tc.want)
		}
		ch, err := respDriver(ts).Stream(context.Background(), LLMRequest{Intent: "hi"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, serr := drainStream(t, ch); !errors.Is(serr, tc.want) {
			t.Errorf("%d stream: err=%v want %v", tc.status, serr, tc.want)
		}
	}
}

// Non-streamed status "failed" is an error, not an empty success.
func TestATDD_79_5a_CallFailedStatus(t *testing.T) {
	ts, _ := respServer(t, 200, `{"id":"r","object":"response","status":"failed","model":"m","output":[],"error":{"code":"rate_limit_exceeded","message":"x"}}`, "")
	if _, err := respDriver(ts).Call(context.Background(), LLMRequest{Intent: "hi"}); !errors.Is(err, ErrRateLimitThrottle) {
		t.Errorf("err = %v", err)
	}
}

// --- VFS seam ---------------------------------------------------------------

func TestATDD_79_5a_VFSFileSeam(t *testing.T) {
	ts, c := respServer(t, 200, respCompletedJSON, streamOK(respCompletedJSON))
	f := openLLMFile(t, respDriver(ts), "")
	defer f.Close()
	writeStringReq(t, f, `{"intent":"hi","reasoning_effort":"medium"}`)
	data, err := f.Read(0)
	if err != nil {
		t.Fatal(err)
	}
	var resp LLMResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Content != "Hello" || resp.StopReason != "completed" || resp.InputTokens != 100 {
		t.Errorf("VFS response = %+v", resp)
	}
	if !strings.Contains(c.last(), `"effort":"medium"`) {
		t.Errorf("reasoning_effort JSON tag did not reach the driver: %s", c.last())
	}

	ts2, _ := respServer(t, 200, "", sse(`{"type":"error","code":"insufficient_quota","message":"no","param":null,"sequence_number":1}`))
	f2 := openLLMFile(t, respDriver(ts2), "")
	defer f2.Close()
	if err := f2.Write(context.Background(), []byte(`{"intent":"hi"}`)); !errors.Is(err, ErrQuotaExhausted) {
		t.Errorf("LLMFile.Write err = %v, want ErrQuotaExhausted on the chain", err)
	}
}

// --- AC5 registration --------------------------------------------------------

func TestATDD_79_5a_Registration(t *testing.T) {
	cfg := ProvidersConfig{Providers: []ProviderConfig{{Name: "oai", Driver: DriverOpenAIResponses, DefaultModel: "gpt-5.5"}}}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("openai-responses must validate: %v", err)
	}
	drv, err := CreateDriverWithEnv(ProviderConfig{Name: "oai", Driver: DriverOpenAIResponses, DefaultModel: "gpt-5.5", ReasoningSummary: "off"},
		func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	rd, ok := drv.(*OpenAIResponsesDriver)
	if !ok {
		t.Fatalf("factory returned %T", drv)
	}
	if rd.Info().DriverType != DriverOpenAIResponses || rd.reasoningSummary != "off" {
		t.Errorf("info=%+v summary=%q", rd.Info(), rd.reasoningSummary)
	}
	// Story 79.5b: tool capability is declared.
	if _, isTool := drv.(ToolCallingDriver); !isTool {
		t.Error("openai-responses must implement ToolCallingDriver since 79.5b")
	}
}

// Raw capture (Story 56.2 contract): request with redacted auth, the
// provider's complete response bytes, Call and Stream.
func TestATDD_79_5a_RawCapture(t *testing.T) {
	sseBody := streamOK(respCompletedJSON)
	ts, _ := respServer(t, 200, respCompletedJSON, sseBody)
	d := NewOpenAIResponsesDriver("oai", WithOpenAIBaseURL(ts.URL), WithOpenAIKey("sk-test-key-1234567890abcdef"),
		WithOpenAIModel("gpt-5.5"), WithOpenAIHTTPClient(ts.Client()))

	fc := openLLMFile(t, d, ModeCall)
	defer fc.Close()
	writeStringReq(t, fc, `{"intent":"hi"}`)
	c := fc.LastRawCapture()
	if c == nil || c.Kind != "api" {
		t.Fatalf("call capture = %+v", c)
	}
	if body := captureReqBody(t, c); !strings.Contains(body, `"store":false`) {
		t.Errorf("captured request body: %s", body)
	}
	if auth := captureHeader(t, c, "Authorization"); strings.Contains(auth, "sk-test-key") {
		t.Errorf("Authorization leaked: %q", auth)
	}
	if got := captureRespBody(t, c); got != respCompletedJSON {
		t.Errorf("call response body not verbatim:\n%s", got)
	}

	fs := openLLMFile(t, d, "")
	defer fs.Close()
	writeStringReq(t, fs, `{"intent":"hi"}`)
	if got := captureRespBody(t, fs.LastRawCapture()); got != sseBody {
		t.Errorf("stream capture must keep the provider's bytes verbatim:\n%q", got)
	}
}

// A terminal event decides the outcome: a bad line or transport error after
// response.completed must not turn the answer into a failure.
func TestATDD_79_5a_TerminalWinsOverTrailingError(t *testing.T) {
	ts, _ := respServer(t, 200, "", streamOK(respCompletedJSON)+sse(`{"error":"connection reset"}`))
	ch, err := respDriver(ts).Stream(context.Background(), LLMRequest{Intent: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	content, _, done, serr := drainStream(t, ch)
	if serr != nil || done.Type != "done" || content != "Hello" {
		t.Errorf("content=%q done=%q err=%v", content, done.Type, serr)
	}
	st := &responsesStream{name: "oai"}
	r := responses.Response{Status: "completed"}
	st.terminal = &r
	if ev := st.finish(errors.New("late transport error"), func(e error) error { return e }); ev.Type != "done" {
		t.Errorf("finish with terminal + transport error = %+v, want done", ev)
	}
}

// Multi-part reasoning summaries: Call joins parts with a blank line; the
// stream must produce byte-identical reasoning.
func TestATDD_79_5a_MultiPartSummaryConsistent(t *testing.T) {
	final := `{"id":"r","object":"response","status":"completed","model":"m","output":[` +
		`{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"part one"},{"type":"summary_text","text":"part two"}]},` +
		`{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok","annotations":[]}]}],` +
		`"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2,"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":1}}}`
	stream := sse(
		`{"type":"response.reasoning_summary_part.added","item_id":"rs_1","output_index":0,"summary_index":0,"part":{"type":"summary_text","text":""},"sequence_number":1}`,
		`{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","output_index":0,"summary_index":0,"delta":"part one","sequence_number":2}`,
		`{"type":"response.reasoning_summary_part.added","item_id":"rs_1","output_index":0,"summary_index":1,"part":{"type":"summary_text","text":""},"sequence_number":3}`,
		`{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","output_index":0,"summary_index":1,"delta":"part two","sequence_number":4}`,
		`{"type":"response.output_text.delta","item_id":"msg_1","output_index":1,"content_index":0,"delta":"ok","sequence_number":5}`,
		`{"type":"response.completed","sequence_number":6,"response":`+final+`}`)
	ts, _ := respServer(t, 200, final, stream)
	r, err := respDriver(ts).Call(context.Background(), LLMRequest{Intent: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	ch, _ := respDriver(ts).Stream(context.Background(), LLMRequest{Intent: "hi"})
	_, reasoning, _, serr := drainStream(t, ch)
	if serr != nil || reasoning != r.Reasoning || r.Reasoning != "part one\n\npart two" {
		t.Errorf("call=%q stream=%q err=%v", r.Reasoning, reasoning, serr)
	}
}

// response.failed has no quota code: a quota failure under
// rate_limit_exceeded is split by its message, like the HTTP 429 path.
func TestATDD_79_5a_RateLimitCodeQuotaMessage(t *testing.T) {
	if err := responsesStreamFailure("oai", "rate_limit_exceeded", "You exceeded your current quota (insufficient_quota)"); !errors.Is(err, ErrQuotaExhausted) {
		t.Errorf("quota message under rate_limit_exceeded = %v", err)
	}
	if err := responsesStreamFailure("oai", "rate_limit_exceeded", "Rate limit reached for requests"); !errors.Is(err, ErrRateLimitThrottle) {
		t.Errorf("plain throttle = %v", err)
	}
}

// When the history already opens with a system message, SystemPrompt is not
// sent twice (mirrors the Chat Completions driver).
func TestATDD_79_5a_SystemNotDuplicated(t *testing.T) {
	instr, items := inputNoModel(LLMRequest{SystemPrompt: "S", Messages: []Message{{Role: "system", Content: "S"}, {Role: "user", Content: "u"}}})
	if instr != "" || len(items) != 2 {
		t.Errorf("instructions=%q items=%d", instr, len(items))
	}
	instr, _ = inputNoModel(LLMRequest{SystemPrompt: "S", Messages: []Message{{Role: "user", Content: "u"}}})
	if instr != "S" {
		t.Errorf("instructions=%q, want S", instr)
	}
}

func TestATDD_79_5a_FactoryWarnings(t *testing.T) {
	out := captureFactoryLog(t, ProviderConfig{Name: "o", Driver: DriverOpenAI, DefaultModel: "m", ReasoningSummary: "auto"})
	if !strings.Contains(out, "reasoning_summary") {
		t.Errorf("reasoning_summary on the openai driver must warn, log=%q", out)
	}
	out = captureFactoryLog(t, ProviderConfig{Name: "r", Driver: DriverOpenAIResponses, DefaultModel: "m", MaxTokensField: "max_completion_tokens"})
	if !strings.Contains(out, "max_output_tokens") {
		t.Errorf("max_tokens_field on openai-responses must warn, log=%q", out)
	}
	if out := captureFactoryLog(t, ProviderConfig{Name: "r", Driver: DriverOpenAIResponses, DefaultModel: "m", ReasoningSummary: "detailed"}); strings.Contains(out, "reasoning_summary") {
		t.Errorf("reasoning_summary on openai-responses must not warn, log=%q", out)
	}
}
