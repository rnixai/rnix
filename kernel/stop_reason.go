package kernel

import (
	"log"
	"strings"
	"time"
)

// Story 79.2 — stop-reason observability.
//
// Drivers report the provider's stop/finish reason VERBATIM (Anthropic
// stop_reason, OpenAI/DeepSeek finish_reason, Gemini FinishReason). This table
// classifies those values for OBSERVATION ONLY: it never gates, rewrites or
// rejects a request, so it does not conflict with the Epic 55 passthrough
// principle. Unrecognised non-empty values classify as "unknown" and are still
// surfaced (fail-open), so a vendor-added value shows up instead of vanishing.
var stopReasonClasses = map[string]string{
	// normal completion → "" (no event)
	"":                          "",
	"end_turn":                  "",
	"stop_sequence":             "",
	"tool_use":                  "",
	"stop":                      "",
	"tool_calls":                "",
	"function_call":             "",
	"STOP":                      "",
	"FINISH_REASON_UNSPECIFIED": "",
	"max_turns":                 "", // claude-cli; handled by its own branch in reason.go
	"completed":                 "", // OpenAI Responses status (Story 79.5a)

	// output cut off before the model finished
	"max_tokens":                    "truncated",
	"length":                        "truncated",
	"model_context_window_exceeded": "truncated",
	"MAX_TOKENS":                    "truncated",
	"max_output_tokens":             "truncated", // OpenAI Responses incomplete_details.reason

	// model or provider declined / filtered
	"refusal":                  "refusal",
	"content_filter":           "refusal",
	"SAFETY":                   "refusal",
	"RECITATION":               "refusal",
	"BLOCKLIST":                "refusal",
	"PROHIBITED_CONTENT":       "refusal",
	"SPII":                     "refusal",
	"IMAGE_SAFETY":             "refusal",
	"IMAGE_PROHIBITED_CONTENT": "refusal",
	"IMAGE_RECITATION":         "refusal",
	"MODEL_ARMOR":              "refusal", // Gemini prompt block reasons
	"JAILBREAK":                "refusal",

	// turn ended for a provider-side or protocol reason, output incomplete
	"insufficient_system_resource": "incomplete", // DeepSeek
	"aborted":                      "incomplete", // DeepSeek
	"pause_turn":                   "incomplete", // Anthropic server-tool pause
	"MALFORMED_FUNCTION_CALL":      "incomplete",
	"UNEXPECTED_TOOL_CALL":         "incomplete",
	// OpenAI Responses incomplete_details.reason (Story 79.5a); content_filter
	// is shared with Chat Completions above.
	"max_messages":                "incomplete",
	"steered":                     "incomplete",
	"reasoning_deadline_exceeded": "incomplete",
}

// classifyStopReason returns "" for a normal stop, otherwise one of
// truncated / refusal / incomplete / unknown.
func classifyStopReason(stopReason string) string {
	if class, ok := stopReasonClasses[stopReason]; ok {
		return class
	}
	return "unknown"
}

// missingAnswer reports whether a turn without tool calls was refused or cut off
// before any answer text. Reasoning alone, which the driver layer puts into an
// empty Content, is not an answer then. Unknown stop reasons pass.
func missingAnswer(resp *llmResponse) bool {
	switch classifyStopReason(resp.StopReason) {
	case "", "unknown":
		return false
	}
	return strings.TrimSpace(resp.Content) == "" || resp.Content == resp.Reasoning
}

// observeStopReason emits at most one StopReason event (plus a log line) for
// an abnormal stop. It is purely observational: no state change, no exit,
// no suspension (Story 79.2 D1/D2).
func (k *KernelImpl) observeStopReason(proc *Process, step int, resp *llmResponse) {
	class := classifyStopReason(resp.StopReason)
	if class == "" {
		return
	}
	k.emitEvent(proc, "StopReason", map[string]any{
		"step":        step,
		"stop_reason": resp.StopReason,
		"class":       class,
		"tool_calls":  len(resp.ToolCalls),
	}, nil, nil, time.Duration(0))
	log.Printf("[kernel] pid=%d step=%d stop_reason=%s class=%s tool_calls=%d",
		proc.PID, step, resp.StopReason, class, len(resp.ToolCalls))
}
