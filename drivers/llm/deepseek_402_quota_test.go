package llm

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

// DeepSeek documents HTTP 402 as "Insufficient Balance"
// (https://api-docs.deepseek.com/quick_start/error_codes). It is terminal —
// retrying cannot top up the account — so both HTTP drivers that reach
// DeepSeek (openai → /, anthropic → /anthropic) must classify it as quota,
// the same class as a 429 insufficient_quota, so Story 73.3's quota
// suspension applies instead of a generic driver error.

const deepSeek402Body = `{"error":{"message":"Insufficient Balance","type":"unknown_error","param":null,"code":"invalid_request_error"}}`

func assertQuota402(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error for HTTP 402")
	}
	if !errors.Is(err, ErrQuotaExhausted) {
		t.Fatalf("err = %v, want ErrQuotaExhausted", err)
	}
	kind, ok := RateLimitKindOf(err)
	if !ok || kind != KindQuota {
		t.Fatalf("RateLimitKindOf = (%v, %v), want (quota, true)", kind, ok)
	}
	var llmErr *LLMError
	if !errors.As(err, &llmErr) || llmErr.StatusCode != 402 {
		t.Fatalf("want *LLMError with StatusCode 402, got %#v", err)
	}
}

func TestDeepSeek402_OpenAIDriverClassifiesAsQuota(t *testing.T) {
	d, _, cleanup := newTestOpenAIDriver(func(w http.ResponseWriter, r *http.Request) {
		writeJSONStatus(w, http.StatusPaymentRequired, deepSeek402Body)
	})
	defer cleanup()
	_, err := d.Call(context.Background(), LLMRequest{Intent: "hi"})
	assertQuota402(t, err)
}

func TestDeepSeek402_AnthropicDriverClassifiesAsQuota(t *testing.T) {
	d := NewAnthropicDriver("anthropic-test", WithAnthropicKey("k"))
	err := d.classifyError(makeAnthropicAPIError(http.StatusPaymentRequired))
	assertQuota402(t, err)
}
