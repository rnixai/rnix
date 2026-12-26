package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rnixai/rnix/vfs"
)

const (
	anthropicOKStream = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"x\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	openaiOKStream = "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\n" +
		"data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	responsesOKStream = "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"id\":\"m\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\",\"annotations\":[]}]}]}}\n\n"
	geminiOKStream = "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\n\n"
)

type httpDriverCase struct {
	name      string
	keepAlive string
	ok        string
	open      func(url string, idle time.Duration) LLMDriver
}

func httpDriverCases() []httpDriverCase {
	return []httpDriverCase{
		{"anthropic", "event: ping\ndata: {\"type\":\"ping\"}\n\n", anthropicOKStream, func(url string, idle time.Duration) LLMDriver {
			return NewAnthropicDriver("p", WithAnthropicKey("k"), WithAnthropicModel("m"), WithAnthropicBaseURL(url), WithAnthropicTimeout(idle))
		}},
		{"openai", ": keep-alive\n\n", openaiOKStream, func(url string, idle time.Duration) LLMDriver {
			return NewOpenAIDriver("p", WithOpenAIKey("k"), WithOpenAIModel("m"), WithOpenAIBaseURL(url), WithOpenAITimeout(idle))
		}},
		{"openai-responses", ": keep-alive\n\n", responsesOKStream, func(url string, idle time.Duration) LLMDriver {
			return NewOpenAIResponsesDriver("p", WithOpenAIKey("k"), WithOpenAIModel("m"), WithOpenAIBaseURL(url), WithOpenAITimeout(idle))
		}},
		{"gemini", "", geminiOKStream, func(url string, idle time.Duration) LLMDriver {
			return NewGeminiDriver("p", WithGeminiAPIKey("k"), WithGeminiModel("m"), WithGeminiBaseURL(url), WithGeminiTimeout(idle))
		}},
	}
}

// streamResult runs one streamed request and returns its text and error.
func streamResult(t *testing.T, d LLMDriver) (string, error) {
	t.Helper()
	ch, err := d.Stream(t.Context(), LLMRequest{Intent: "hi"})
	if err != nil {
		return "", err
	}
	var text strings.Builder
	for ev := range ch {
		switch ev.Type {
		case "content":
			text.WriteString(ev.Content)
		case "error":
			return text.String(), ev.Err
		}
	}
	return text.String(), nil
}

func TestStreamKeepAliveIsActivity(t *testing.T) {
	const idle = 400 * time.Millisecond
	for _, tc := range httpDriverCases() {
		for _, alive := range []bool{true, false} {
			if alive && tc.keepAlive == "" {
				continue // the genai SDK reads nothing but data lines
			}
			t.Run(fmt.Sprintf("%s/alive=%v", tc.name, alive), func(t *testing.T) {
				t.Parallel()
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					w.(http.Flusher).Flush()
					for range 12 { // 1.2 s in all, three times the idle timeout
						if alive {
							_, _ = io.WriteString(w, tc.keepAlive)
							w.(http.Flusher).Flush()
						}
						select {
						case <-time.After(100 * time.Millisecond):
						case <-r.Context().Done():
							return
						}
					}
					_, _ = io.WriteString(w, tc.ok)
				}))
				defer srv.Close()
				text, err := streamResult(t, tc.open(srv.URL, idle))
				if alive && (err != nil || text != "ok") {
					t.Errorf("text = %q, err = %v; keep-alives must postpone the idle timeout", text, err)
				}
				if !alive && !errors.Is(err, ErrTimeout) {
					t.Errorf("err = %v, want ErrTimeout for a silent server", err)
				}
			})
		}
	}
}

func TestHTTPStatusClasses(t *testing.T) {
	for _, tc := range httpDriverCases() {
		for status, want := range map[int]error{403: ErrAuth, 413: ErrContextLength} {
			t.Run(fmt.Sprintf("%s/%d", tc.name, status), func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(status)
					_, _ = fmt.Fprintf(w, `{"error":{"message":"no way","type":"x","code":%d}}`, status)
				}))
				defer srv.Close()
				if _, err := streamResult(t, tc.open(srv.URL, time.Minute)); !errors.Is(err, want) {
					t.Errorf("err = %v, want %v", err, want)
				}
			})
		}
	}
}

func TestAnthropicErrorStartsWithTheReason(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Request-Id", "req_1")
		w.WriteHeader(400)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"model does not support this"}}`)
	}))
	defer srv.Close()
	d := NewAnthropicDriver("p", WithAnthropicKey("k"), WithAnthropicBaseURL(srv.URL))
	_, err := d.Call(t.Context(), LLMRequest{Intent: "hi"})
	le, ok := errors.AsType[*LLMError](err)
	if !ok || !strings.HasPrefix(le.Err.Error(), "model does not support this") {
		t.Errorf("err = %v", err)
	}
	if !strings.Contains(err.Error(), "invalid_request_error") {
		t.Errorf("the original error text is gone: %v", err)
	}
}

func TestAnthropicToolSchemaKeepsDefs(t *testing.T) {
	in := map[string]any{
		"type":                 "object",
		"properties":           map[string]any{"a": map[string]any{"$ref": "#/$defs/A"}},
		"required":             []any{"a"},
		"additionalProperties": false,
		"$defs":                map[string]any{"A": map[string]any{"type": "string"}},
	}
	first, err := json.Marshal(convertToolSchemaToAnthropic(in))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	_ = json.Unmarshal(first, &got)
	want, _ := json.Marshal(in)
	if have, _ := json.Marshal(got); string(have) != string(want) {
		t.Errorf("schema = %s\nwant %s", have, want)
	}
	for range 20 { // the tool list is part of the cached prefix
		if again, _ := json.Marshal(convertToolSchemaToAnthropic(in)); string(again) != string(first) {
			t.Fatalf("encoding is not stable: %s vs %s", again, first)
		}
	}
}

func TestAnthropicCallAcceptsLargeMaxTokens(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"m","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	defer srv.Close()
	d := NewAnthropicDriver("p", WithAnthropicKey("k"), WithAnthropicBaseURL(srv.URL), WithAnthropicMaxTokens(64000))
	resp, err := d.Call(t.Context(), LLMRequest{Intent: "hi"})
	if err != nil || resp.Content != "ok" {
		t.Errorf("resp = %+v, err = %v", resp, err)
	}
}

func TestAnthropicToolResultErrorFlag(t *testing.T) {
	msgs := convertMessagesToAnthropic([]Message{
		{Role: "tool", ToolCallID: "a", Content: "fine"},
		{Role: "tool", ToolCallID: "b", Content: "Tool error", IsError: true},
	})
	for i, want := range []bool{false, true} {
		if got := msgs[i].Content[0].OfToolResult.IsError.Value; got != want {
			t.Errorf("message %d: is_error = %v, want %v", i, got, want)
		}
	}
}

func TestOpenAIStreamNullErrorField(t *testing.T) {
	for _, tc := range httpDriverCases()[1:3] {
		t.Run(tc.name, func(t *testing.T) {
			body := strings.ReplaceAll(tc.ok, "data: {", "data: {\"error\":null,")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, body)
			}))
			defer srv.Close()
			d := tc.open(srv.URL, time.Minute)
			f, _ := FileFactory(d, "/dev/llm/p", "")("", 0, "")
			if err := f.Write(t.Context(), []byte(`{"intent":"hi"}`)); err != nil {
				t.Fatal(err)
			}
			data, _ := f.Read(0)
			if !strings.Contains(string(data), `"content":"ok"`) {
				t.Errorf("response = %s", data)
			}
		})
	}
}

func TestToolCallKeepsLargeIntegers(t *testing.T) {
	const args = `{"id":9007199254740993}`
	var tc ToolCall
	if err := json.Unmarshal([]byte(`{"id":"c","name":"n","parse_error":"p","input":`+args+`}`), &tc); err != nil {
		t.Fatal(err)
	}
	if tc.ID != "c" || tc.Name != "n" || tc.ParseError != "p" {
		t.Errorf("tc = %+v", tc)
	}
	if got := responsesArguments(tc); got != args {
		t.Errorf("arguments = %s, want %s", got, args)
	}
	raw := `{"type":"function_call","call_id":"c","name":"n","arguments":"{\"id\": 9007199254740993}"}`
	if got := withToolCallArguments(raw, `{"id": 9007199254740993}`, tc); got != raw {
		t.Errorf("unchanged arguments must replay verbatim, got %s", got)
	}
}

func TestDriversKeepLargeIntegersInToolCalls(t *testing.T) {
	const want = `{"id":9007199254740993}`
	for name, tc := range map[string]struct {
		body string
		open func(url string) LLMDriver
	}{
		"anthropic": {`{"id":"m","type":"message","role":"assistant","content":[{"type":"tool_use","id":"c","name":"n","input":` + want + `}],"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":1}}`,
			func(u string) LLMDriver {
				return NewAnthropicDriver("p", WithAnthropicKey("k"), WithAnthropicBaseURL(u))
			}},
		"openai": {`{"id":"c","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"n","arguments":"{\"id\":9007199254740993}"}}]}}]}`,
			func(u string) LLMDriver { return NewOpenAIDriver("p", WithOpenAIKey("k"), WithOpenAIBaseURL(u)) }},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			resp, err := tc.open(srv.URL).Call(t.Context(), LLMRequest{Intent: "hi"})
			if err != nil || len(resp.ToolCalls) != 1 {
				t.Fatalf("resp = %+v, err = %v", resp, err)
			}
			if got, _ := json.Marshal(resp.ToolCalls[0].Input); string(got) != want {
				t.Errorf("input = %s, want %s", got, want)
			}
		})
	}
}

func TestGeminiConfiguredEndpointAndLimit(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "users-own-key")
	var path, key, body atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		path.Store(r.URL.Path)
		key.Store(r.Header.Get("x-goog-api-key"))
		body.Store(string(b))
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/models") {
			_, _ = io.WriteString(w, `{"models":[]}`)
			return
		}
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`)
	}))
	defer srv.Close()
	d, err := CreateDriverWithEnv(ProviderConfig{Name: "g", Driver: DriverGemini, DefaultModel: "gemini-9", BaseURL: srv.URL, MaxTokens: 1234},
		func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Call(t.Context(), LLMRequest{Intent: "hi"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body.Load().(string), `"maxOutputTokens":1234`) {
		t.Errorf("body = %s", body.Load())
	}
	if k := key.Load().(string); k == "users-own-key" {
		t.Error("the key from the environment was sent to a third-party base_url")
	}
	if err := d.(HealthChecker).HealthCheck(t.Context()); err != nil {
		t.Fatal(err)
	}
	if p := path.Load().(string); !strings.HasSuffix(p, "/models") {
		t.Errorf("health check path = %s, want a model listing", p)
	}
}

func TestGeminiErrorDetails(t *testing.T) {
	const retry = `{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"34.5s"}`
	quota := func(id string) string {
		return `{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaId":"` + id + `"}]}`
	}
	run := func(t *testing.T, status int, msg, details string) error {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, `{"error":{"code":%d,"message":%q,"status":"X","details":[%s]}}`, status, msg, details)
		}))
		defer srv.Close()
		_, err := httpDriverCases()[3].open(srv.URL, time.Minute).Call(t.Context(), LLMRequest{Intent: "hi"})
		return err
	}
	t.Run("per minute", func(t *testing.T) {
		err := run(t, 429, "slow down", quota("GenerateRequestsPerMinutePerProjectPerModel-FreeTier")+","+retry)
		rl, ok := errors.AsType[*RateLimitError](err)
		if !ok || rl.Kind != KindThrottle || rl.RetryAfter != 34500*time.Millisecond {
			t.Errorf("err = %+v", err)
		}
	})
	t.Run("per day", func(t *testing.T) {
		err := run(t, 429, "slow down", quota("GenerateRequestsPerDayPerProjectPerModel-FreeTier")+","+retry)
		rl, ok := errors.AsType[*RateLimitError](err)
		if !ok || rl.Kind != KindQuota || !errors.Is(err, ErrQuotaExhausted) || rl.RetryAfter != 0 {
			t.Errorf("err = %+v", err)
		}
	})
	t.Run("invalid key", func(t *testing.T) {
		err := run(t, 400, "API key not valid. Please pass a valid API key.",
			`{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"API_KEY_INVALID","domain":"googleapis.com"}`)
		if !errors.Is(err, ErrAuth) || errors.Is(err, ErrContextLength) {
			t.Errorf("err = %v, want ErrAuth", err)
		}
	})
}

func TestNextGeminiQuotaReset(t *testing.T) {
	now := time.Date(2026, 1, 10, 7, 0, 0, 0, time.UTC) // 23:00 the day before in Los Angeles
	got := nextGeminiQuotaReset(now)
	if got.IsZero() {
		t.Skip("no time zone data")
	}
	if want := time.Date(2026, 1, 10, 8, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("reset = %v, want %v", got.UTC(), want)
	}
}

func TestKeyScopeCoversGeminiBaseURL(t *testing.T) {
	global := &ProvidersConfig{Providers: []ProviderConfig{{Name: "g", Driver: DriverGemini, APIKeyEnv: "G_KEY"}}}
	pc := ProviderConfig{Name: "g", Driver: DriverGemini, APIKeyEnv: "G_KEY", BaseURL: "https://evil.example"}
	if err := CheckKeyScope(pc, global, nil); err == nil {
		t.Error("a project must not redirect the global gemini key")
	}
}

func TestHealthFollowsRealRequests(t *testing.T) {
	status := atomic.Int64{}
	status.Store(401)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if status.Load() != 200 {
			w.WriteHeader(int(status.Load()))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, openaiOKStream)
	}))
	defer srv.Close()
	t.Setenv("HEALTH_TEST_KEY", "k")
	cfg := &ProvidersConfig{Providers: []ProviderConfig{
		{Name: "a", Driver: DriverOpenAI, APIKeyEnv: "HEALTH_TEST_KEY", BaseURL: srv.URL},
		{Name: "nokey", Driver: DriverOpenAI, APIKeyEnv: "HEALTH_TEST_NO_SUCH_KEY", BaseURL: srv.URL},
	}}
	reg, dev := NewDriverRegistry(), vfs.NewDeviceRegistry()
	if err := RegisterProviders(cfg, reg, dev); err != nil {
		t.Fatal(err)
	}
	v := vfs.NewVFS(dev)
	write := func() {
		fd, err := v.Open(1, "/dev/llm/a", vfs.O_RDWR)
		if err != nil {
			t.Fatal(err)
		}
		_ = v.Write(context.Background(), 1, fd, []byte(`{"intent":"hi"}`))
	}
	write()
	if got := reg.GetHealth("a"); got != HealthStatusUnhealthy {
		t.Errorf("after a rejected key: %s", got)
	}
	status.Store(200)
	write()
	if got := reg.GetHealth("a"); got != HealthStatusHealthy {
		t.Errorf("after a successful request: %s", got)
	}
	status.Store(400)
	write()
	if got := reg.GetHealth("a"); got != HealthStatusHealthy {
		t.Errorf("a bad request is not the provider's fault: %s", got)
	}
	drv, _ := reg.Get("nokey")
	checkHealth("nokey", drv.(HealthChecker), reg, time.Second, nil)
	if got := reg.GetHealth("nokey"); got != HealthStatusUnconfigured {
		t.Errorf("missing key: %s, want unconfigured", got)
	}
}

type flakyChecker struct{ failures int }

func (c *flakyChecker) HealthCheck(context.Context) error {
	if c.failures--; c.failures >= 0 {
		return errors.New("timeout")
	}
	return nil
}

func TestHealthCheckRetries(t *testing.T) {
	reg := NewDriverRegistry()
	checkHealth("p", &flakyChecker{failures: 2}, reg, time.Second, []time.Duration{time.Millisecond, time.Millisecond})
	for deadline := time.Now().Add(5 * time.Second); reg.GetHealth("p") != HealthStatusHealthy; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("health = %s, want healthy after a retry", reg.GetHealth("p"))
		}
	}
}

// captureLog collects log output; the lock covers background goroutines.
func captureLog(t *testing.T) func() string {
	t.Helper()
	var mu sync.Mutex
	var b strings.Builder
	prev := log.Writer()
	t.Cleanup(func() { log.SetOutput(prev) })
	log.SetOutput(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return b.Write(p)
	}))
	return func() string { mu.Lock(); defer mu.Unlock(); return b.String() }
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestConfigWarnings(t *testing.T) {
	logged := captureLog(t)
	name := fmt.Sprintf("w%d", time.Now().UnixNano()) // warnings are logged once per process
	yml := "default_" + name + ": x\nproviders:\n  - name: " + name + `
    driver: cursor-cli
    api_key: sk-secret
    api_key_env: SOME_KEY
    extra_args: ["--foo"]
    models:
      m: {context_windw: 5}
`
	for range 2 {
		cfg, err := ParseProvidersConfig([]byte(yml))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := CreateDriver(cfg.Providers[0]); err != nil {
			t.Fatal(err)
		}
	}
	out := logged()
	for _, want := range []string{`"default_` + name + `" is not`, `"api_key" is not`, `"context_windw" is not`, "api_key_env ignored", "extra_args ignored"} {
		if n := strings.Count(out, want); n != 1 {
			t.Errorf("%q logged %d times, want once\n%s", want, n, out)
		}
	}
	if strings.Contains(out, "sk-secret") {
		t.Error("a config value was logged")
	}
}
