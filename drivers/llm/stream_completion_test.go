package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

func lastEvent(t *testing.T, d LLMDriver) StreamEvent {
	t.Helper()
	ch, err := d.Stream(context.Background(), LLMRequest{Intent: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	var last StreamEvent
	for ev := range ch {
		last = ev
	}
	return last
}

func httpStreamDrivers(url string, timeout time.Duration) map[string]LLMDriver {
	return map[string]LLMDriver{
		"openai":           NewOpenAIDriver("p", WithOpenAIBaseURL(url), WithOpenAIKey("k"), WithOpenAITimeout(timeout)),
		"openai-responses": NewOpenAIResponsesDriver("p", WithOpenAIBaseURL(url), WithOpenAIKey("k"), WithOpenAITimeout(timeout)),
		"anthropic":        NewAnthropicDriver("p", WithAnthropicBaseURL(url), WithAnthropicKey("k"), WithAnthropicTimeout(timeout)),
		"gemini":           NewGeminiDriver("p", WithGeminiModel("m"), WithGeminiBaseURL(url), WithGeminiAPIKey("k"), WithGeminiTimeout(timeout)),
	}
}

// partialFrames is a half-finished answer in each provider's wire format.
var partialFrames = map[string][]string{
	"openai": {`data: {"id":"c","object":"chat.completion.chunk","choices":[{"delta":{"content":"half an"},"index":0}]}`},
	"openai-responses": {
		`data: {"type":"response.output_text.delta","item_id":"m","output_index":0,"content_index":0,"delta":"half an","sequence_number":1}`,
	},
	"anthropic": {
		`event: message_start` + "\n" + `data: {"type":"message_start","message":{"id":"m","type":"message","role":"assistant","content":[],"model":"x","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":0}}}`,
		`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"half an"}}`,
	},
	"gemini": {`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"half an"}]}}]}`},
}

func partialServer(t *testing.T, frames []string, hang bool) *httptest.Server {
	t.Helper()
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, f := range frames {
			fmt.Fprintf(w, "%s\n\n", f)
		}
		w.(http.Flusher).Flush()
		if hang {
			select {
			case <-stop:
			case <-r.Context().Done():
			}
		}
	}))
	t.Cleanup(func() { close(stop); srv.Close() })
	return srv
}

// A stream that closes before the provider's stop reason is a prefix, not an answer.
func TestHTTPStream_CleanCloseWithoutStopReasonIsIncomplete(t *testing.T) {
	for name, frames := range partialFrames {
		t.Run(name, func(t *testing.T) {
			srv := partialServer(t, frames, false)
			ev := lastEvent(t, httpStreamDrivers(srv.URL, 5*time.Second)[name])
			if ev.Type != "error" || !errors.Is(ev.Err, ErrStreamIncomplete) {
				t.Errorf("last event = %s %v, want ErrStreamIncomplete", ev.Type, ev.Err)
			}
		})
	}
}

// The timeout error must always arrive. It used to race the already-cancelled
// stream context, so it was lost about half the time — hence the repetition.
func TestHTTPStream_IdleTimeoutAlwaysReported(t *testing.T) {
	for name, frames := range partialFrames {
		t.Run(name, func(t *testing.T) {
			srv := partialServer(t, frames, true)
			d := httpStreamDrivers(srv.URL, 60*time.Millisecond)[name]
			for i := range 12 {
				ev := lastEvent(t, d)
				if ev.Type != "error" || !errors.Is(ev.Err, ErrTimeout) {
					t.Fatalf("run %d: last event = %s %v, want ErrTimeout", i, ev.Type, ev.Err)
				}
			}
		})
	}
}

func TestGeminiStream_BlockedPromptReportsReason(t *testing.T) {
	srv := partialServer(t, []string{`data: {"promptFeedback":{"blockReason":"SAFETY"}}`}, false)
	ev := lastEvent(t, httpStreamDrivers(srv.URL, 5*time.Second)["gemini"])
	if ev.Type != "done" || ev.StopReason != "SAFETY" {
		t.Errorf("last event = %s stop=%q err=%v, want done/SAFETY", ev.Type, ev.StopReason, ev.Err)
	}
}

func cliStreamDrivers(script string, timeout time.Duration) map[string]LLMDriver {
	build := func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		if slices.Contains(args, "--help") { // claude's capability probe
			return exec.CommandContext(ctx, "true")
		}
		return exec.CommandContext(ctx, "sh", "-c", script)
	}
	claude, qwen, cursor := NewClaudeCliDriver(), NewQwenCliDriver(), NewCursorCliDriver()
	claude.cmdBuilder, qwen.cmdBuilder, cursor.cmdBuilder = build, build, build
	claude.resolvedBin = "claude" // the CLI need not be installed
	claude.defaultTimeout, qwen.defaultTimeout, cursor.defaultTimeout = timeout, timeout, timeout
	return map[string]LLMDriver{"claude": claude, "qwen": qwen, "cursor": cursor}
}

func TestCLIStream_NoResultEventIsAlwaysAnError(t *testing.T) {
	const partial = `echo '{"type":"assistant","message":{"id":"m","content":[{"type":"text","text":"half an"}]}}'`
	for _, tc := range []struct {
		name, script string
		timeout      time.Duration
		want         error
	}{
		{"clean exit", partial, 5 * time.Second, ErrStreamIncomplete},
		{"idle timeout", partial + "; exec sleep 30", 300 * time.Millisecond, ErrTimeout},
	} {
		for name, d := range cliStreamDrivers(tc.script, tc.timeout) {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				if ev := lastEvent(t, d); ev.Type != "error" || !errors.Is(ev.Err, tc.want) {
					t.Errorf("last event = %s %v, want %v", ev.Type, ev.Err, tc.want)
				}
			})
		}
	}
}

// ---- credentials ----

func setVendorEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"OPENAI_API_KEY", "OPENAI_ADMIN_KEY", "OPENAI_ORG_ID", "OPENAI_PROJECT_ID", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"} {
		t.Setenv(k, "vendor-secret")
	}
	t.Setenv("OPENAI_CUSTOM_HEADERS", "X-Leak: vendor-secret")
	t.Setenv("ANTHROPIC_CUSTOM_HEADERS", "X-Leak: vendor-secret")
}

func TestThirdPartyEndpoint_NeverSeesVendorCredentials(t *testing.T) {
	setVendorEnv(t)
	for _, driver := range []string{"openai", "openai-responses", "anthropic"} {
		t.Run(driver, func(t *testing.T) {
			requests := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				for k, vs := range r.Header {
					if strings.Contains(strings.Join(vs, ","), "vendor-secret") {
						t.Errorf("header %s carries a vendor credential", k)
					}
				}
				w.WriteHeader(http.StatusBadRequest)
			}))
			defer srv.Close()

			d, err := CreateDriver(ProviderConfig{Name: "local", Driver: driver, BaseURL: srv.URL, DefaultModel: "m"})
			if err != nil {
				t.Fatal(err)
			}
			_, _ = d.Call(context.Background(), LLMRequest{Intent: "hi"})
			if requests == 0 {
				t.Fatal("no request reached the endpoint")
			}

			// Configured key variable that is unset: fail locally, send nothing.
			requests = 0
			d, err = CreateDriver(ProviderConfig{Name: "local", Driver: driver, BaseURL: srv.URL, DefaultModel: "m", APIKeyEnv: "RNIX_TEST_UNSET_KEY"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := d.Call(context.Background(), LLMRequest{Intent: "hi"}); !errors.Is(err, ErrAuth) || !strings.Contains(err.Error(), "RNIX_TEST_UNSET_KEY") {
				t.Errorf("Call err = %v, want ErrAuth naming the variable", err)
			}
			if _, err := d.Stream(context.Background(), LLMRequest{Intent: "hi"}); !errors.Is(err, ErrAuth) {
				t.Errorf("Stream err = %v, want ErrAuth", err)
			}
			if requests != 0 {
				t.Errorf("%d requests sent without a key", requests)
			}
		})
	}
}

func TestThirdPartyEndpoint_ConfiguredKeyIsSent(t *testing.T) {
	setVendorEnv(t)
	for _, driver := range []string{"openai", "openai-responses", "anthropic"} {
		t.Run(driver, func(t *testing.T) {
			var sent string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sent = r.Header.Get("Authorization") + r.Header.Get("X-Api-Key")
				w.WriteHeader(http.StatusBadRequest)
			}))
			defer srv.Close()
			d, err := CreateDriverWithEnv(ProviderConfig{Name: "local", Driver: driver, BaseURL: srv.URL, DefaultModel: "m", APIKeyEnv: "MY_KEY"},
				func(string) string { return "own-key" })
			if err != nil {
				t.Fatal(err)
			}
			_, _ = d.Call(context.Background(), LLMRequest{Intent: "hi"})
			if strings.TrimPrefix(sent, "Bearer ") != "own-key" {
				t.Errorf("auth sent = %q, want own-key", sent)
			}
		})
	}
}

func TestAnthropic_MinOutputTokens(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []AnthropicOption
		req  LLMRequest
		want int64
	}{
		{"official raises default", nil, LLMRequest{MinOutputTokens: 16000}, 16000},
		{"compatible host is bounded", []AnthropicOption{WithAnthropicBaseURL("https://example.test")}, LLMRequest{MinOutputTokens: 16000}, 8192},
		{"operator limit wins", []AnthropicOption{WithAnthropicMaxTokens(2000)}, LLMRequest{MinOutputTokens: 16000}, 2000},
		{"unset keeps default", nil, LLMRequest{}, anthropicBaseMaxTokens},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ANTHROPIC_BASE_URL", "")
			d := NewAnthropicDriver("a", append([]AnthropicOption{WithAnthropicKey("k"), WithAnthropicModel("claude-opus-5-6")}, tc.opts...)...)
			params, _ := d.buildParamsFor(tc.req, nil, false)
			if params.MaxTokens != tc.want {
				t.Errorf("max_tokens = %d, want %d", params.MaxTokens, tc.want)
			}
		})
	}
	b, _ := json.Marshal(LLMRequest{MinOutputTokens: 1})
	if !strings.Contains(string(b), `"min_output_tokens":1`) {
		t.Errorf("wire tag changed: %s", b)
	}
}
