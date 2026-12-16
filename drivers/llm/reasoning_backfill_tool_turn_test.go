package llm

import (
	"context"
	"net/http"
	"testing"
)

// Audit X3, confirmed on the real DeepSeek API (2026-12-16): a thinking-mode
// tool-call turn has empty content by nature. Backfilling the reasoning into
// Content replayed it as visible assistant text next to reasoning_content.
// Only a reasoning-only FINAL answer (no tool calls) is backfilled.

const x3Reasoning = "先读文件再回答。"

func TestReasoningNotBackfilledOnToolTurn_Call(t *testing.T) {
	d, _, cleanup := newTestOpenAIDriver(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, `{"id":"c","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"","reasoning_content":"先读文件再回答。","tool_calls":[{"id":"call_1","type":"function","function":{"name":"Read","arguments":"{\"path\":\"go.mod\"}"}}]},"finish_reason":"tool_calls"}],"usage":{}}`)
	})
	defer cleanup()
	resp, err := d.Call(context.Background(), LLMRequest{Intent: "x"})
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if resp.Reasoning != x3Reasoning || len(resp.ToolCalls) != 1 {
		t.Fatalf("reasoning=%q toolCalls=%d", resp.Reasoning, len(resp.ToolCalls))
	}
	if resp.Content != "" {
		t.Errorf("tool-call turn Content = %q, want empty (no reasoning backfill)", resp.Content)
	}
}

func TestReasoningNotBackfilledOnToolTurn_Stream(t *testing.T) {
	d, _, cleanup := newTestOpenAIDriver(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, `{"id":"c","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"先读文件再回答。"}}]}`)
		writeSSE(w, `{"id":"c","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Read","arguments":"{\"path\":\"go.mod\"}"}}]}}]}`)
		writeSSE(w, `{"id":"c","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)
		writeSSE(w, `[DONE]`)
	})
	defer cleanup()
	f := openLLMFile(t, d, "")
	defer f.Close()
	writeStringReq(t, f, `{"intent":"x"}`)
	resp := readBufferedResponse(t, f)
	if resp.Reasoning != x3Reasoning || len(resp.ToolCalls) != 1 {
		t.Fatalf("reasoning=%q toolCalls=%d", resp.Reasoning, len(resp.ToolCalls))
	}
	if resp.Content != "" {
		t.Errorf("streamed tool-call turn Content = %q, want empty (no reasoning backfill)", resp.Content)
	}
}

// Control: a reasoning-only final answer through the stream path is still
// backfilled (the non-stream control is TestOpenAIDriver_Call_ReasoningOnlyBackfillsContent).
func TestReasoningStillBackfilledOnFinalAnswer_Stream(t *testing.T) {
	d, _, cleanup := newTestOpenAIDriver(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, `{"id":"c","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"先读文件再回答。"}}]}`)
		writeSSE(w, `{"id":"c","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)
		writeSSE(w, `[DONE]`)
	})
	defer cleanup()
	f := openLLMFile(t, d, "")
	defer f.Close()
	writeStringReq(t, f, `{"intent":"x"}`)
	if resp := readBufferedResponse(t, f); resp.Content != x3Reasoning {
		t.Errorf("reasoning-only final answer Content = %q, want backfill %q", resp.Content, x3Reasoning)
	}
}
