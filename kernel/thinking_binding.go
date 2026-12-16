package kernel

import (
	"errors"
	"log"
	"strings"
	"time"

	"github.com/rnixai/rnix/drivers/llm"
)

// Story 79.3 — Claude preserved-thinking prefix check: detection + recovery.
//
// rnix rewrites history (compact, Story 69.4 in-place pruning, non-frozen
// system-prompt sections, tool-list changes), which invalidates the signed
// thinking blocks of Claude 5.x models. The root fix (append-only) is Story
// 79.7; this file keeps a process alive when the API rejects the request.

// thinkingBindingFor returns the per-request ThinkingBinding value.
func thinkingBindingFor(proc *Process) string {
	if proc.GetThinkingBindingDrop() {
		return llm.ThinkingBindingDropBlock
	}
	if proc.GetPrefixRewritten() { // Story 79.7
		return llm.ThinkingBindingPrefixRewritten
	}
	return ""
}

// latchThinkingBindingDrop handles ErrThinkingBindingMismatch. It returns
// true when the caller should retry the step (first mismatch: latch set);
// false when err is something else or the process was already latched.
//
// source is "reason" (reasonStep) or "compact" (BuildCompactLLMCall) and is
// carried on the event.
func (k *KernelImpl) latchThinkingBindingDrop(proc *Process, step int, source string, err error) bool {
	if !errors.Is(err, llm.ErrThinkingBindingMismatch) || proc.GetThinkingBindingDrop() {
		return false
	}
	proc.SetThinkingBindingDrop(true)
	reason, _, _ := strings.Cut(err.Error(), "\n")
	k.emitEvent(proc, "ThinkingBinding", map[string]any{
		"step":   step,
		"action": "drop_block_latched",
		"source": source,
		"reason": reason,
	}, nil, nil, time.Duration(0))
	log.Printf("[kernel] pid=%d step=%d source=%s thinking binding mismatch → drop_block latched: %s",
		proc.PID, step, source, reason)
	return true
}

// observeThinkingDropped surfaces thinking blocks the API dropped (counted from
// input_transformations; only reported when the binding beta header was sent).
func (k *KernelImpl) observeThinkingDropped(proc *Process, step int, resp *llmResponse) {
	if resp.ThinkingDropped <= 0 {
		return
	}
	k.emitEvent(proc, "ThinkingBinding", map[string]any{
		"step":   step,
		"action": "dropped",
		"count":  resp.ThinkingDropped,
	}, nil, nil, time.Duration(0))
	log.Printf("[kernel] pid=%d step=%d thinking blocks dropped by API (prefix_binding_mismatch): %d",
		proc.PID, step, resp.ThinkingDropped)
}
