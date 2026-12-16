package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/openai/openai-go/v3/option"
)

// Story 79.4 — SDK upgrade (anthropic v1.84 / openai v3.111) regressions,
// rate-limit responses bypass SDK retry (kernel Epic 73 owns them), and
// max_tokens_field.

// countingServer replies status+body to every request and counts them.
func countingServer(status int, body string) (*httptest.Server, *atomic.Int32) {
	var n atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	return ts, &n
}

// streamErr runs d.Stream and returns the error from Stream() itself or from
// the first error event.
func streamErr(t *testing.T, d LLMDriver) error {
	t.Helper()
	ch, err := d.Stream(context.Background(), LLMRequest{Intent: "hi"})
	if err != nil {
		return err
	}
	for evt := range ch {
		if evt.Type == "error" {
			return evt.Err
		}
	}
	return nil
}

func newOpenAIAt(ts *httptest.Server, extra ...OpenAIOption) *OpenAIDriver {
	opts := append([]OpenAIOption{WithOpenAIKey("k"), WithOpenAIModel("m"),
		WithOpenAIBaseURL(ts.URL), WithOpenAIHTTPClient(ts.Client())}, extra...)
	return NewOpenAIDriver("o", opts...)
}

func newAnthropicAt(ts *httptest.Server) *AnthropicDriver {
	return NewAnthropicDriver("a", WithAnthropicKey("k"), WithAnthropicModel("c"),
		WithAnthropicBaseURL(ts.URL), WithAnthropicHTTPClient(ts.Client()), WithAnthropicMaxTokens(64))
}

// AC2 (D1 revised): 429/503/529 reach the kernel after exactly one request —
// no SDK retry, no SDK Retry-After wait — on both drivers and both paths.
func TestATDD_79_4_RateLimitBypassesSDKRetry(t *testing.T) {
	for _, status := range []int{429, 503, 529} {
		for _, drv := range []string{"openai", "anthropic"} {
			for _, mode := range []string{"call", "stream"} {
				t.Run(fmt.Sprintf("%s_%s_%d", drv, mode, status), func(t *testing.T) {
					var n atomic.Int32
					ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						n.Add(1)
						w.Header().Set("Content-Type", "application/json")
						w.Header().Set("Retry-After", "5") // SDK would wait 5s if it retried
						w.WriteHeader(status)
						_, _ = w.Write([]byte(`{"error":{"message":"slow down","type":"rate_limit_error"}}`))
					}))
					defer ts.Close()
					var d LLMDriver = newOpenAIAt(ts)
					if drv == "anthropic" {
						d = newAnthropicAt(ts)
					}
					var err error
					if mode == "call" {
						_, err = d.Call(context.Background(), LLMRequest{Intent: "hi"})
					} else {
						err = streamErr(t, d)
					}
					if got := n.Load(); got != 1 {
						t.Errorf("requests = %d, want 1 (rate limit must bypass SDK retry)", got)
					}
					if !IsRateLimited(err) {
						t.Errorf("want rate-limit error for the kernel, got %v", err)
					}
				})
			}
		}
	}
}

// AC2 (D1 revised): 5xx keeps the SDK's backoff retries (default 2 → 3
// requests). Call sites outside reasonStep (compact, intent, fallback) have no
// kernel retry, so this is their only protection.
func TestATDD_79_4_5xxKeepsSDKRetry(t *testing.T) {
	for _, drv := range []string{"openai", "anthropic"} {
		t.Run(drv, func(t *testing.T) {
			ts, n := countingServer(502, `{"error":{"message":"bad gateway"}}`)
			defer ts.Close()
			var d LLMDriver = newOpenAIAt(ts)
			if drv == "anthropic" {
				d = newAnthropicAt(ts)
			}
			_, _ = d.Call(context.Background(), LLMRequest{Intent: "hi"})
			if got := n.Load(); got != 3 {
				t.Errorf("requests = %d, want 3 (SDK default 2 retries for 5xx)", got)
			}
		})
	}
}

// The SDK retry budget stays tunable through the SDK option passthrough.
func TestATDD_79_4_SDKRetryOverridable(t *testing.T) {
	ts, n := countingServer(500, `{"error":{"message":"x"}}`)
	defer ts.Close()
	d := newOpenAIAt(ts, WithOpenAISDKOption(option.WithMaxRetries(0)))
	_, _ = d.Call(context.Background(), LLMRequest{Intent: "hi"})
	if got := n.Load(); got != 1 {
		t.Errorf("requests = %d, want 1 (explicit WithMaxRetries(0) must win)", got)
	}
}

// Stream path (the kernel default): the error-body shim and the structured
// 429 quota classification must hold there too.
func TestATDD_79_4_OpenAI_StreamPathClassification(t *testing.T) {
	t.Run("401_string_error", func(t *testing.T) {
		ts, _ := countingServer(401, `{"error":"unauthorized"}`)
		defer ts.Close()
		if err := streamErr(t, newOpenAIAt(ts)); !errors.Is(err, ErrAuth) {
			t.Errorf("want ErrAuth, got %v", err)
		}
	})
	t.Run("429_quota", func(t *testing.T) {
		ts, _ := countingServer(429, `{"error":{"message":"You exceeded your current quota.","type":"insufficient_quota","code":"insufficient_quota"}}`)
		defer ts.Close()
		err := streamErr(t, newOpenAIAt(ts))
		if k, _ := RateLimitKindOf(err); k != KindQuota {
			t.Errorf("kind = %v, want quota (err=%v)", k, err)
		}
	})
}

// AC3: openai-go v3.111 Error() no longer embeds the body; the structured
// type/code + raw JSON must still drive quota vs throttle and context length.
func TestATDD_79_4_OpenAI_StructuredClassification(t *testing.T) {
	t.Run("429_insufficient_quota_by_type", func(t *testing.T) {
		ts, _ := countingServer(429, `{"error":{"message":"You exceeded your current quota.","type":"insufficient_quota","code":"insufficient_quota"}}`)
		defer ts.Close()
		d := NewOpenAIDriver("o", WithOpenAIKey("k"), WithOpenAIModel("m"),
			WithOpenAIBaseURL(ts.URL), WithOpenAIHTTPClient(ts.Client()))
		_, err := d.Call(context.Background(), LLMRequest{Intent: "hi"})
		if k, _ := RateLimitKindOf(err); k != KindQuota {
			t.Errorf("kind = %v, want quota (err=%v)", k, err)
		}
		if !strings.Contains(err.Error(), "exceeded your current quota") {
			t.Errorf("provider text must be kept for exit_reason, got %v", err)
		}
	})
	t.Run("400_context_length_exceeded_by_code", func(t *testing.T) {
		ts, _ := countingServer(400, `{"error":{"message":"Input too long.","type":"invalid_request_error","code":"context_length_exceeded"}}`)
		defer ts.Close()
		d := NewOpenAIDriver("o", WithOpenAIKey("k"), WithOpenAIModel("m"),
			WithOpenAIBaseURL(ts.URL), WithOpenAIHTTPClient(ts.Client()))
		_, err := d.Call(context.Background(), LLMRequest{Intent: "hi"})
		if !errors.Is(err, ErrContextLength) {
			t.Errorf("want ErrContextLength, got %v", err)
		}
	})
	t.Run("400_compat_endpoint_message_only", func(t *testing.T) {
		ts, _ := countingServer(400, `{"error":{"message":"This model's maximum context length is 131072 tokens.","type":"invalid_request_error"}}`)
		defer ts.Close()
		d := NewOpenAIDriver("o", WithOpenAIKey("k"), WithOpenAIModel("m"),
			WithOpenAIBaseURL(ts.URL), WithOpenAIHTTPClient(ts.Client()))
		_, err := d.Call(context.Background(), LLMRequest{Intent: "hi"})
		if !errors.Is(err, ErrContextLength) {
			t.Errorf("want ErrContextLength, got %v", err)
		}
	})
	t.Run("400_other_is_not_context", func(t *testing.T) {
		ts, _ := countingServer(400, `{"error":{"message":"Invalid value for temperature.","type":"invalid_request_error","code":"invalid_value"}}`)
		defer ts.Close()
		d := NewOpenAIDriver("o", WithOpenAIKey("k"), WithOpenAIModel("m"),
			WithOpenAIBaseURL(ts.URL), WithOpenAIHTTPClient(ts.Client()))
		_, err := d.Call(context.Background(), LLMRequest{Intent: "hi"})
		if errors.Is(err, ErrContextLength) {
			t.Errorf("plain 400 misclassified as context length: %v", err)
		}
	})
}

// AC4: anthropic-sdk-go Error() still carries the response body — the 429
// quota/throttle split depends on it. Lock that premise so a future SDK change
// like openai-go v3.67's (body dropped from Error()) fails loudly here.
func TestATDD_79_4_Anthropic_ErrorKeepsBody(t *testing.T) {
	ts, _ := countingServer(429, `{"type":"error","error":{"type":"rate_limit_error","message":"Usage limit reached for this workspace, quota will reset at 12:00 UTC."}}`)
	defer ts.Close()
	d := NewAnthropicDriver("a", WithAnthropicKey("k"), WithAnthropicModel("c"),
		WithAnthropicBaseURL(ts.URL), WithAnthropicHTTPClient(ts.Client()), WithAnthropicMaxTokens(64))
	_, err := d.Call(context.Background(), LLMRequest{Intent: "hi"})
	if err == nil || !strings.Contains(err.Error(), "quota will reset") {
		t.Fatalf("anthropic error text lost the response body: %v", err)
	}
	if k, _ := RateLimitKindOf(err); k != KindQuota {
		t.Errorf("kind = %v, want quota (err=%v)", k, err)
	}
}

// AC6: max_tokens_field selects the wire field on the openai driver.
func TestATDD_79_4_MaxTokensField(t *testing.T) {
	for _, tc := range []struct{ field, want, absent string }{
		{"", `"max_tokens":321`, `"max_completion_tokens"`},
		{"max_tokens", `"max_tokens":321`, `"max_completion_tokens"`},
		{"max_completion_tokens", `"max_completion_tokens":321`, `"max_tokens"`},
	} {
		t.Run("field="+tc.field, func(t *testing.T) {
			var body string
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				body = string(raw)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"c","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
			}))
			defer ts.Close()
			d := NewOpenAIDriver("o", WithOpenAIKey("k"), WithOpenAIModel("m"),
				WithOpenAIBaseURL(ts.URL), WithOpenAIHTTPClient(ts.Client()),
				WithOpenAIMaxTokensField(tc.field))
			if _, err := d.Call(context.Background(), LLMRequest{Intent: "hi", MaxTokens: 321}); err != nil {
				t.Fatalf("Call: %v", err)
			}
			if !strings.Contains(body, tc.want) {
				t.Errorf("body missing %s:\n%s", tc.want, body)
			}
			if strings.Contains(body, tc.absent) {
				t.Errorf("body must not contain %s:\n%s", tc.absent, body)
			}
		})
	}
}

func TestATDD_79_4_MaxTokensField_Validate(t *testing.T) {
	cfg := DefaultProvidersConfig()
	cfg.Providers[0].MaxTokensField = "max_output_tokens"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "max_tokens_field") {
		t.Errorf("Validate must reject unknown max_tokens_field, got %v", err)
	}
	cfg.Providers[0].MaxTokensField = "max_completion_tokens"
	if err := cfg.Validate(); err != nil {
		t.Errorf("valid value rejected: %v", err)
	}
}

// openai-go v3.111 rejects a non-object "error" and drops the HTTP status;
// the shim must keep status + provider text for every body shape.
func TestATDD_79_4_OpenAI_ErrorBodyShapesKeepStatus(t *testing.T) {
	cases := []struct{ body, keep string }{
		{`{"error":"unauthorized"}`, "unauthorized"},
		{`{"error":123}`, "123"},
		{`{"error":["a"]}`, "a"},
		{`{"error":{"message":"bad key"}}`, "bad key"},
		{`{"message":"no error key here"}`, "no error key here"},
		{`<html>401 Authorization Required</html>`, "Authorization Required"},
		{``, ""},
	}
	for _, tc := range cases {
		t.Run(tc.body, func(t *testing.T) {
			ts, _ := countingServer(401, tc.body)
			defer ts.Close()
			d := NewOpenAIDriver("o", WithOpenAIKey("k"), WithOpenAIModel("m"),
				WithOpenAIBaseURL(ts.URL), WithOpenAIHTTPClient(ts.Client()))
			_, err := d.Call(context.Background(), LLMRequest{Intent: "hi"})
			if !errors.Is(err, ErrAuth) {
				t.Errorf("want ErrAuth (status kept), got %v", err)
			}
			if !strings.Contains(err.Error(), tc.keep) {
				t.Errorf("provider text %q lost: %v", tc.keep, err)
			}
		})
	}
}

// The shim rewrites the body only for the SDK; raw capture must still record
// the provider's original bytes (provenance).
func TestATDD_79_4_OpenAI_ShimKeepsRawCaptureOriginal(t *testing.T) {
	ts, _ := countingServer(401, `{"error":"unauthorized"}`)
	defer ts.Close()
	d := NewOpenAIDriver("o", WithOpenAIKey("k"), WithOpenAIModel("m"),
		WithOpenAIBaseURL(ts.URL), WithOpenAIHTTPClient(ts.Client()))
	f := openLLMFile(t, d, ModeCall)
	defer f.Close()
	_ = f.Write(context.Background(), []byte(`{"intent":"hi"}`))
	cap := f.LastRawCapture()
	if cap == nil {
		t.Fatal("no raw capture")
	}
	if got := captureRespBody(t, cap); got != `{"error":"unauthorized"}` {
		t.Errorf("raw capture body = %q, want the original provider bytes", got)
	}
}
