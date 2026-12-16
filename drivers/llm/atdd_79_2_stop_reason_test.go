package llm

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Story 79.2 — HTTP drivers report the provider's stop reason verbatim
// (no case folding, no aliasing) on both the call and stream paths.

func doneStopReason(t *testing.T, ch <-chan StreamEvent) string {
	t.Helper()
	var got string
	var sawDone bool
	for evt := range ch {
		if evt.Type == "error" {
			t.Fatalf("stream error: %v", evt.Err)
		}
		if evt.Type == "done" {
			sawDone = true
			got = evt.StopReason
		}
	}
	if !sawDone {
		t.Fatal("no done event")
	}
	return got
}

// isStreamBody reports whether the request body asks for streaming
// ("stream":true), restoring the body for any later reader.
func isStreamBody(r *http.Request) bool {
	b, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(b))
	return bytes.Contains(b, []byte(`"stream":true`))
}

// --- anthropic ---------------------------------------------------------------

func anthropicServer(t *testing.T, stopReason string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isStreamBody(r) {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			emit := func(event, data string) {
				_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
				if fl != nil {
					fl.Flush()
				}
			}
			emit("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","content":[],"model":"c","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":5,"output_tokens":0}}}`)
			emit("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
			emit("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}`)
			emit("content_block_stop", `{"type":"content_block_stop","index":0}`)
			emit("message_delta", fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":%q},"usage":{"output_tokens":1}}`, stopReason))
			emit("message_stop", `{"type":"message_stop"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":"m","type":"message","role":"assistant","model":"c","content":[{"type":"text","text":"partial"}],"stop_reason":%q,"stop_sequence":null,"usage":{"input_tokens":5,"output_tokens":1}}`, stopReason)
	}))
}

func newAnthropicFor(ts *httptest.Server) *AnthropicDriver {
	return NewAnthropicDriver("a", WithAnthropicKey("k"), WithAnthropicModel("c"),
		WithAnthropicBaseURL(ts.URL), WithAnthropicHTTPClient(ts.Client()), WithAnthropicMaxTokens(128))
}

func TestATDD_79_2_Anthropic_StopReason(t *testing.T) {
	for _, sr := range []string{"max_tokens", "refusal", "end_turn"} {
		t.Run(sr, func(t *testing.T) {
			ts := anthropicServer(t, sr)
			defer ts.Close()
			d := newAnthropicFor(ts)

			resp, err := d.Call(context.Background(), LLMRequest{Intent: "hi"})
			if err != nil {
				t.Fatalf("Call: %v", err)
			}
			if resp.StopReason != sr {
				t.Errorf("call StopReason = %q, want %q", resp.StopReason, sr)
			}
			ch, err := d.Stream(context.Background(), LLMRequest{Intent: "hi"})
			if err != nil {
				t.Fatalf("Stream: %v", err)
			}
			if got := doneStopReason(t, ch); got != sr {
				t.Errorf("stream StopReason = %q, want %q", got, sr)
			}
		})
	}
}

// --- openai / deepseek -------------------------------------------------------

func TestATDD_79_2_OpenAI_FinishReason(t *testing.T) {
	for _, fr := range []string{"length", "insufficient_system_resource", "stop"} {
		t.Run(fr, func(t *testing.T) {
			d, _, cleanup := newTestOpenAIDriver(func(w http.ResponseWriter, r *http.Request) {
				if isStreamBody(r) {
					w.Header().Set("Content-Type", "text/event-stream")
					writeSSE(w, `{"id":"c","object":"chat.completion.chunk","choices":[{"delta":{"content":"partial"},"index":0}]}`)
					writeSSE(w, fmt.Sprintf(`{"id":"c","object":"chat.completion.chunk","choices":[{"delta":{},"index":0,"finish_reason":%q}]}`, fr))
					writeSSE(w, "[DONE]")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"id":"c","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"partial"},"finish_reason":%q}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, fr)
			})
			defer cleanup()

			resp, err := d.Call(context.Background(), LLMRequest{Intent: "hi"})
			if err != nil {
				t.Fatalf("Call: %v", err)
			}
			if resp.StopReason != fr {
				t.Errorf("call StopReason = %q, want %q", resp.StopReason, fr)
			}
			ch, err := d.Stream(context.Background(), LLMRequest{Intent: "hi"})
			if err != nil {
				t.Fatalf("Stream: %v", err)
			}
			if got := doneStopReason(t, ch); got != fr {
				t.Errorf("stream StopReason = %q, want %q", got, fr)
			}
		})
	}
}

// --- gemini ------------------------------------------------------------------

// The SAFETY case carries NO content — the regression this story guards: the
// driver used to return early on Content == nil and lose the refusal.
func TestATDD_79_2_Gemini_FinishReason(t *testing.T) {
	cases := map[string]string{
		"MAX_TOKENS": `{"candidates":[{"content":{"parts":[{"text":"partial"}],"role":"model"},"finishReason":"MAX_TOKENS","index":0}]}`,
		"SAFETY":     `{"candidates":[{"finishReason":"SAFETY","index":0}]}`,
	}
	for fr, chunk := range cases {
		t.Run(fr, func(t *testing.T) {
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
				t.Fatalf("Call: %v", err)
			}
			if resp.StopReason != fr {
				t.Errorf("call StopReason = %q, want %q", resp.StopReason, fr)
			}
			ch, err := d.Stream(context.Background(), LLMRequest{Intent: "hi"})
			if err != nil {
				t.Fatalf("Stream: %v", err)
			}
			if got := doneStopReason(t, ch); got != fr {
				t.Errorf("stream StopReason = %q, want %q", got, fr)
			}
		})
	}
}
