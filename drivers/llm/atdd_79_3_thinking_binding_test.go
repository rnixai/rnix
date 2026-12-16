package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/option"
)

// Story 79.3 — Claude preserved-thinking prefix check: detection, drop_block
// recovery shape, strict mode, and input_transformations reporting.

const bindingMismatch400 = `{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid ` +
	"`signature`" + ` in ` + "`thinking`" + ` block. The block is bound to a different conversation. Remove the block, or set ` +
	"`thinking.block_binding.prefix_mismatch_behavior`" + ` to \"drop_block\"."}}`

type captured struct {
	mu     sync.Mutex
	bodies []string
	betas  [][]string
}

func (c *captured) last() (string, []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bodies[len(c.bodies)-1], c.betas[len(c.betas)-1]
}

// bindingServer records each request and replies status/body (call) or a
// minimal SSE stream whose message_start carries msgExtra (stream).
func bindingServer(t *testing.T, status int, body, msgExtra string) (*httptest.Server, *captured) {
	t.Helper()
	c := &captured{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.bodies = append(c.bodies, string(b))
		c.betas = append(c.betas, r.Header.Values("anthropic-beta"))
		c.mu.Unlock()
		if status != 200 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return
		}
		if strings.Contains(string(b), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			emit := func(ev, data string) { _, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev, data) }
			emit("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","content":[],"model":"c","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":5,"output_tokens":0}`+msgExtra+`}}`)
			emit("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
			emit("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`)
			emit("content_block_stop", `{"type":"content_block_stop","index":0}`)
			emit("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`)
			emit("message_stop", `{"type":"message_stop"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":"m","type":"message","role":"assistant","model":"c","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":5,"output_tokens":1}%s}`, msgExtra)
	}))
	return ts, c
}

func bindingDriver(ts *httptest.Server, extra ...AnthropicOption) *AnthropicDriver {
	opts := append([]AnthropicOption{WithAnthropicKey("k"), WithAnthropicModel("claude-opus-5-5"),
		WithAnthropicBaseURL(ts.URL), WithAnthropicHTTPClient(ts.Client()), WithAnthropicMaxTokens(1024)}, extra...)
	return NewAnthropicDriver("a", opts...)
}

// History with a prior assistant turn carrying a signed thinking block.
func historyWithThinking() []Message {
	return []Message{
		{Role: "user", Content: "q1"},
		{Role: "assistant", Content: "a1", ReasoningBlocks: []ReasoningBlock{
			{Type: "thinking", Thinking: "reasoning", Signature: "sig-1"},
			{Type: "redacted_thinking", Data: "opaque"},
		}},
		{Role: "user", Content: "q2"},
	}
}

// AC1: the 400 is recognised by its one stable sentence, ahead of the
// context/token substring rule.
func TestATDD_79_3_ClassifyMismatch(t *testing.T) {
	ts, _ := bindingServer(t, 400, bindingMismatch400, "")
	defer ts.Close()
	_, err := bindingDriver(ts).Call(context.Background(), LLMRequest{Intent: "hi"})
	if !errors.Is(err, ErrThinkingBindingMismatch) {
		t.Fatalf("want ErrThinkingBindingMismatch, got %v", err)
	}
	if errors.Is(err, ErrContextLength) || IsTransient(err) {
		t.Errorf("mismatch must be neither context-length nor transient: %v", err)
	}

	// Ordering regression: same sentence plus the word "token".
	ts2, _ := bindingServer(t, 400, `{"type":"error","error":{"type":"invalid_request_error","message":"The block is bound to a different conversation. token budget note"}}`, "")
	defer ts2.Close()
	if _, err := bindingDriver(ts2).Call(context.Background(), LLMRequest{Intent: "hi"}); !errors.Is(err, ErrThinkingBindingMismatch) {
		t.Errorf("ordering: want mismatch ahead of context/token rule, got %v", err)
	}

	// Look-alike errors are NOT recoverable this way.
	ts3, _ := bindingServer(t, 400, `{"type":"error","error":{"type":"invalid_request_error","message":"Invalid `+"`signature`"+` in `+"`thinking`"+` block. Thinking blocks cannot be modified."}}`, "")
	defer ts3.Close()
	if _, err := bindingDriver(ts3).Call(context.Background(), LLMRequest{Intent: "hi"}); errors.Is(err, ErrThinkingBindingMismatch) {
		t.Errorf("'cannot be modified' must not classify as mismatch: %v", err)
	}
}

// AC8: no strict mode, no latch → byte-identical to the baseline shape.
func TestATDD_79_3_DefaultSendsNothing(t *testing.T) {
	ts, c := bindingServer(t, 200, "", "")
	defer ts.Close()
	d := bindingDriver(ts, WithAnthropicEffort("high"))
	if _, err := d.Call(context.Background(), LLMRequest{Messages: historyWithThinking()}); err != nil {
		t.Fatal(err)
	}
	body, betas := c.last()
	if strings.Contains(body, "block_binding") || strings.Contains(strings.Join(betas, ","), anthropicThinkingBindingBeta) {
		t.Errorf("default must send no binding controls: betas=%v body=%s", betas, body)
	}
}

// AC3: drop_block on adaptive → beta header (coexisting with others) + block_binding.
func TestATDD_79_3_DropBlockAdaptive(t *testing.T) {
	ts, c := bindingServer(t, 200, "", "")
	defer ts.Close()
	d := bindingDriver(ts, WithAnthropicEffort("high"),
		WithAnthropicSDKOption(option.WithHeaderAdd("anthropic-beta", "some-other-beta")))
	for _, mode := range []string{"call", "stream"} {
		req := LLMRequest{Messages: historyWithThinking(), ThinkingBinding: ThinkingBindingDropBlock}
		if mode == "call" {
			if _, err := d.Call(context.Background(), req); err != nil {
				t.Fatal(err)
			}
		} else {
			ch, err := d.Stream(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			for range ch {
			}
		}
		body, betas := c.last()
		all := strings.Join(betas, ",")
		if !strings.Contains(all, anthropicThinkingBindingBeta) || !strings.Contains(all, "some-other-beta") {
			t.Errorf("%s: beta headers = %v, want binding beta alongside existing ones", mode, betas)
		}
		if !strings.Contains(body, `"type":"adaptive"`) || !strings.Contains(body, `"block_binding":{"prefix_mismatch_behavior":"drop_block"}`) {
			t.Errorf("%s: body missing adaptive+block_binding: %s", mode, body)
		}
		if !strings.Contains(body, `"signature":"sig-1"`) {
			t.Errorf("%s: thinking blocks must still be sent (API drops them): %s", mode, body)
		}
	}
}

// AC3: no thinking field configured → adaptive is stated explicitly.
func TestATDD_79_3_DropBlockFromUnsetMode(t *testing.T) {
	ts, c := bindingServer(t, 200, "", "")
	defer ts.Close()
	if _, err := bindingDriver(ts).Call(context.Background(), LLMRequest{Messages: historyWithThinking(), ThinkingBinding: ThinkingBindingDropBlock}); err != nil {
		t.Fatal(err)
	}
	body, _ := c.last()
	if !strings.Contains(body, `"type":"adaptive"`) || !strings.Contains(body, `"prefix_mismatch_behavior":"drop_block"`) {
		t.Errorf("unset mode must become adaptive + drop_block: %s", body)
	}
}

// AC3: thinking off → no block_binding (would 400); strip every thinking
// block from the request copy, leaving the caller's messages untouched.
func TestATDD_79_3_DropBlockNonAdaptiveStrips(t *testing.T) {
	for _, mode := range []string{"disabled", "between_tools"} {
		t.Run(mode, func(t *testing.T) {
			ts, c := bindingServer(t, 200, "", "")
			defer ts.Close()
			msgs := historyWithThinking()
			d := bindingDriver(ts, WithAnthropicThinkingMode(mode))
			if _, err := d.Call(context.Background(), LLMRequest{Messages: msgs, ThinkingBinding: ThinkingBindingDropBlock}); err != nil {
				t.Fatal(err)
			}
			body, betas := c.last()
			if strings.Contains(body, "block_binding") || len(betas) > 0 && strings.Contains(strings.Join(betas, ","), anthropicThinkingBindingBeta) {
				t.Errorf("non-adaptive must not send binding controls: %s", body)
			}
			if strings.Contains(body, "sig-1") || strings.Contains(body, "redacted_thinking") {
				t.Errorf("thinking blocks must be stripped: %s", body)
			}
			if len(msgs[1].ReasoningBlocks) != 2 || msgs[1].ReasoningBlocks[0].Signature != "sig-1" {
				t.Errorf("caller's ReasoningBlocks were mutated: %#v", msgs[1].ReasoningBlocks)
			}
		})
	}
}

// AC4: strict mode sends header + "error" on every adaptive request; a
// latched request still wins with drop_block; disabled thinking sends nothing.
func TestATDD_79_3_StrictMode(t *testing.T) {
	ts, c := bindingServer(t, 200, "", "")
	defer ts.Close()
	d := bindingDriver(ts, WithAnthropicEffort("high"), WithAnthropicThinkingBinding("error"))
	if _, err := d.Call(context.Background(), LLMRequest{Intent: "hi"}); err != nil {
		t.Fatal(err)
	}
	body, betas := c.last()
	if !strings.Contains(body, `"prefix_mismatch_behavior":"error"`) || !strings.Contains(strings.Join(betas, ","), anthropicThinkingBindingBeta) {
		t.Errorf("strict: want header + error, got betas=%v body=%s", betas, body)
	}
	if _, err := d.Call(context.Background(), LLMRequest{Intent: "hi", ThinkingBinding: ThinkingBindingDropBlock}); err != nil {
		t.Fatal(err)
	}
	if body, _ := c.last(); !strings.Contains(body, `"prefix_mismatch_behavior":"drop_block"`) {
		t.Errorf("latched request must override strict error: %s", body)
	}

	for _, mode := range []string{"disabled", "omit"} {
		d2 := bindingDriver(ts, WithAnthropicThinkingMode(mode), WithAnthropicThinkingBinding("error"))
		if _, err := d2.Call(context.Background(), LLMRequest{Intent: "hi"}); err != nil {
			t.Fatal(err)
		}
		if body, _ := c.last(); strings.Contains(body, "block_binding") || strings.Contains(body, `"thinking"`) && mode == "omit" {
			t.Errorf("strict mode with thinking_mode=%s must send no binding controls: %s", mode, body)
		}
	}
}

// AC5: input_transformations prefix_binding_mismatch entries are counted on
// both paths; unknown reasons are ignored.
func TestATDD_79_3_InputTransformationsCounted(t *testing.T) {
	extra := `,"input_transformations":[` +
		`{"type":"thinking_dropped","path":"messages.1.content.0","reason":"prefix_binding_mismatch"},` +
		`{"type":"thinking_dropped","path":"messages.3.content.0","reason":"prefix_binding_mismatch"},` +
		`{"type":"thinking_dropped","path":"messages.5.content.0","reason":"model_binding_mismatch"},` +
		`{"type":"future_thing","path":"x","reason":"whatever"}]`
	ts, _ := bindingServer(t, 200, "", extra)
	defer ts.Close()
	d := bindingDriver(ts)
	req := LLMRequest{Messages: historyWithThinking(), ThinkingBinding: ThinkingBindingDropBlock}

	resp, err := d.Call(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.ThinkingDropped != 2 {
		t.Errorf("call ThinkingDropped = %d, want 2", resp.ThinkingDropped)
	}
	ch, err := d.Stream(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	var got int
	for evt := range ch {
		if evt.Type == "done" {
			got = evt.ThinkingDropped
		}
	}
	if got != 2 {
		t.Errorf("stream ThinkingDropped = %d, want 2", got)
	}
}

func TestATDD_79_3_ConfigValidate(t *testing.T) {
	cfg := DefaultProvidersConfig()
	cfg.Providers[0].ThinkingBinding = "drop_block"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "thinking_binding") {
		t.Errorf("global drop_block must be rejected, got %v", err)
	}
	cfg.Providers[0].ThinkingBinding = "error"
	if err := cfg.Validate(); err != nil {
		t.Errorf("error must be accepted: %v", err)
	}
}

// The driver↔kernel seam through the real VFS LLMFile (stream mode, the
// kernel's default): the sentinel survives LLMFile.Write's error chain, and
// the kernel's JSON tag "thinking_binding" reaches the driver.
func TestATDD_79_3_VFSFileSeam(t *testing.T) {
	ts, _ := bindingServer(t, 400, bindingMismatch400, "")
	defer ts.Close()
	f := openLLMFile(t, bindingDriver(ts), "")
	defer f.Close()
	if err := f.Write(context.Background(), []byte(`{"intent":"hi"}`)); !errors.Is(err, ErrThinkingBindingMismatch) {
		t.Errorf("LLMFile.Write error = %v, want ErrThinkingBindingMismatch on the chain", err)
	}

	ts2, c := bindingServer(t, 200, "", "")
	defer ts2.Close()
	f2 := openLLMFile(t, bindingDriver(ts2), "")
	defer f2.Close()
	writeStringReq(t, f2, `{"intent":"hi","thinking_binding":"drop_block"}`)
	if body, _ := c.last(); !strings.Contains(body, `"prefix_mismatch_behavior":"drop_block"`) {
		t.Errorf("thinking_binding JSON tag did not reach the driver: %s", body)
	}
}
