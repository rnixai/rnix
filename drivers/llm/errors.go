package llm

import (
	"errors"
	"fmt"
	"strings"
)

// Sentinel errors for LLM-specific failure categories.
var (
	ErrRateLimit        = errors.New("llm: rate limit exceeded")
	ErrAuth             = errors.New("llm: authentication failed")
	ErrLoginRequired    = errors.New("llm: login required")
	ErrContextLength    = errors.New("llm: context length exceeded")
	ErrModelNotFound    = errors.New("llm: model not found")
	ErrTimeout          = errors.New("llm: request timed out")
	ErrTransient        = errors.New("llm: transient error")
	ErrStreamIncomplete = errors.New("llm: stream ended without result")
	ErrMaxTurns         = errors.New("llm: agent loop exhausted max turns")
	// ErrSessionUnavailable: the CLI could not reopen the conversation named by
	// LLMRequest.Session and did no work. The kernel starts the task over.
	ErrSessionUnavailable = errors.New("llm: cli session unavailable")
	// ErrThinkingBindingMismatch: a Claude 5.x thinking block failed the
	// prefix check ("The block is bound to a different conversation") —
	// system/tools/an earlier message changed after the block was produced.
	// Not transient: resending the same history cannot pass. The kernel
	// recovers by latching the process to drop_block (Story 79.3).
	// ErrStreamFailed — Story 79.5a: the provider reported a failure inside
	// an HTTP 200 stream (Responses `error` / `response.failed`) whose code
	// maps to no retryable class. Permanent: unlike ErrStreamIncomplete the
	// server answered, and resending the same request gets the same answer.
	ErrStreamFailed = errors.New("llm: provider reported a stream failure")

	ErrThinkingBindingMismatch = errors.New("llm: thinking block bound to a different conversation")
)

// ThinkingBindingDropBlock is the LLMRequest.ThinkingBinding value the kernel
// sets on a process latched after ErrThinkingBindingMismatch (Story 79.3).
const ThinkingBindingDropBlock = "drop_block"

// ThinkingBindingPrefixRewritten is the LLMRequest.ThinkingBinding value the
// kernel sets after IT rewrote the request prefix of a process whose history
// holds signed thinking blocks (Story 79.7). Unlike the 79.3 latch it is a
// request, not an order: a driver honours it only where it is free — the
// anthropic driver turns it into drop_block on an endpoint with binding
// controls and adaptive thinking, and otherwise leaves the request untouched
// (never the manual strip-all fallback the latch uses).
const ThinkingBindingPrefixRewritten = "prefix_rewritten"

// Rate-limit trichotomy sentinels (Story 73.1 / AC2). They form the stable
// errors.Is judgement surface; the structured payload that carries wait
// durations lives in *RateLimitError (ratelimit.go).
//
// ErrRateLimitThrottle and ErrQuotaExhausted both wrap ErrRateLimit so the
// public sentinel established by Architecture Decision 4 stays on the Unwrap
// chain — eight existing driver tests assert errors.Is(err, ErrRateLimit) and
// downstream consumers (ipc/http_openai.go formatUpstreamError) key off it.
// ErrServerOverloaded deliberately does NOT wrap ErrRateLimit: 529/503 mean
// "the server is momentarily unavailable", not "your allowance is spent", and
// merging the two would let Story 73.3's terminal-quota suspension swallow a
// transient service blip.
var (
	// ErrRateLimitThrottle — retryable throttle: the provider states a short
	// wait is enough to recover.
	ErrRateLimitThrottle = fmt.Errorf("%w (retryable throttle)", ErrRateLimit)
	// ErrQuotaExhausted — terminal quota exhaustion: a whole window is spent,
	// recovery requires waiting for the reset instant.
	ErrQuotaExhausted = fmt.Errorf("%w (quota window exhausted)", ErrRateLimit)
	// ErrServerOverloaded — 529/503: the server is temporarily unavailable.
	ErrServerOverloaded = errors.New("llm: server overloaded")
)

// IsTransient returns true if the error is a transient LLM error that may
// succeed on retry (socket disconnect, connection reset, overloaded, etc.).
//
// Story 73.1 / AC1: rate limits are deliberately NOT part of this set. They
// need a wait before the retry, whereas everything here is safe to retry with
// zero delay. The kernel claims the rate-limit family separately via
// IsRateLimited so the two can carry different backoff policies (Story 73.2).
func IsTransient(err error) bool {
	return errors.Is(err, ErrTransient) ||
		errors.Is(err, ErrTimeout) ||
		errors.Is(err, ErrStreamIncomplete)
}

// StreamInterruptedError indicates the LLM stream was interrupted by context
// cancellation before a "done" event was received. Partial carries any text
// content accumulated before the interruption. This error is NOT transient
// (retry is pointless when the process is being killed).
type StreamInterruptedError struct {
	Partial string
}

func (e *StreamInterruptedError) Error() string {
	n := len(e.Partial)
	return fmt.Sprintf("llm: stream interrupted by cancellation (%d bytes partial content)", n)
}

// LLMError represents a typed error from an LLM driver.
type LLMError struct {
	Provider   string            // "claude", "openai", "gemini", "ollama"
	StatusCode int               // HTTP status code (0 if not applicable)
	Err        error             // underlying sentinel or raw error
	Meta       map[string]string // optional structured context (e.g., login_url)
}

// Error formats the error as "llm [provider] (status N): message".
// When StatusCode is 0, the "(status N)" part is omitted.
func (e *LLMError) Error() string {
	if e.StatusCode != 0 {
		return fmt.Sprintf("llm [%s] (status %d): %s", e.Provider, e.StatusCode, e.Err)
	}
	return fmt.Sprintf("llm [%s]: %s", e.Provider, e.Err)
}

// Unwrap returns the underlying error for errors.Is/As chain traversal.
func (e *LLMError) Unwrap() error {
	return e.Err
}

// NewLLMError constructs a new LLMError.
func NewLLMError(provider string, statusCode int, err error) *LLMError {
	return &LLMError{Provider: provider, StatusCode: statusCode, Err: err}
}

// contextLengthMarkers are phrases (lower case) that only appear when the prompt
// does not fit the model. A bare "token" or "context" also matches errors about
// max_tokens or thinking budgets, which a shorter prompt cannot fix.
var contextLengthMarkers = []string{
	"context_length",
	"context length",
	"context window",
	"context limit",
	"context size",
	"prompt is too long",
	"prompt too long",
	"prompt exceeds max length",
	"input is too long",
	"input token count",              // Gemini
	"range of input length should be", // Qwen
	"exceeded model token limit",      // Kimi
}

// isContextLengthMessage reports whether a 400's text says the prompt is too long.
func isContextLengthMessage(msg string) bool {
	return containsAnyMarker(strings.ToLower(msg), contextLengthMarkers)
}
