package inspector

import "testing"

// Story 79.5a: openai-responses takes OpenAI semantics (input_tokens
// includes cached), i.e. the default branch, not Anthropic's input+cached.
func TestATDD_79_5a_ResponsesDriverCacheHitSemantics(t *testing.T) {
	rate, denom := ComputeCacheHitRate("openai-responses", 100, 40)
	wantRate, wantDenom := ComputeCacheHitRate("openai", 100, 40)
	if rate != wantRate || denom != wantDenom || denom != 100 {
		t.Errorf("openai-responses = (%v, %d), openai = (%v, %d); want denom 100", rate, denom, wantRate, wantDenom)
	}
}
