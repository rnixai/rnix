package llm

import (
	"context"
	"encoding/json"
	"github.com/anthropics/anthropic-sdk-go/shared/constant"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// Story 79.1 — Anthropic thinking mode passthrough + display + default max_tokens.
// Assertions are made on the captured HTTP request body (AC7): the raw-JSON
// injection path for non-union thinking types is invisible on the params struct.

// captureAnthropicBody spins up a server that records the first request body
// and answers 400 (not retried by the SDK), then drives one call or stream.
func captureAnthropicBody(t *testing.T, streaming bool, opts ...AnthropicOption) map[string]any {
	t.Helper()
	var mu sync.Mutex
	var body []byte
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		if body == nil {
			body = b
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"captured"}}`))
	}))
	defer ts.Close()

	all := append([]AnthropicOption{WithAnthropicKey("k"), WithAnthropicBaseURL(ts.URL), WithAnthropicModel("claude-test")}, opts...)
	d := NewAnthropicDriver("anthropic-test", all...)
	req := LLMRequest{Intent: "hi"}
	if streaming {
		ch, err := d.Stream(context.Background(), req)
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		for range ch { //nolint:revive // drain
		}
	} else {
		_, _ = d.Call(context.Background(), req)
	}

	mu.Lock()
	defer mu.Unlock()
	if body == nil {
		t.Fatal("no request captured")
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("unmarshal body: %v (%s)", err, body)
	}
	return m
}

func thinkingOf(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	th, ok := body["thinking"].(map[string]any)
	if !ok {
		t.Fatalf("thinking missing or not an object: %#v", body["thinking"])
	}
	return th
}

func maxTokensOf(body map[string]any) int {
	f, _ := body["max_tokens"].(float64)
	return int(f)
}

func effortOf(body map[string]any) string {
	oc, _ := body["output_config"].(map[string]any)
	s, _ := oc["effort"].(string)
	return s
}

// AC2/AC4/AC5 ①: effort alone → adaptive + summarized + 32000 (stream).
func TestATDD_79_1_EffortDefaultsToAdaptive_Stream(t *testing.T) {
	body := captureAnthropicBody(t, true, WithAnthropicEffort("high"))
	th := thinkingOf(t, body)
	if th["type"] != "adaptive" {
		t.Errorf("thinking.type = %v, want adaptive", th["type"])
	}
	if th["display"] != "summarized" {
		t.Errorf("thinking.display = %v, want summarized", th["display"])
	}
	if effortOf(body) != "high" {
		t.Errorf("output_config.effort = %q, want high", effortOf(body))
	}
	if got := maxTokensOf(body); got != 32000 {
		t.Errorf("max_tokens = %d, want 32000 (stream default with thinking)", got)
	}
}

// AC5 ②: same on the call path → 16000 (below the SDK non-streaming guard).
func TestATDD_79_1_EffortDefaultsToAdaptive_Call(t *testing.T) {
	body := captureAnthropicBody(t, false, WithAnthropicEffort("high"))
	if thinkingOf(t, body)["type"] != "adaptive" {
		t.Errorf("thinking.type != adaptive on call path")
	}
	if got := maxTokensOf(body); got != 16000 {
		t.Errorf("max_tokens = %d, want 16000 (call default with thinking)", got)
	}
}

// AC3 ③: Opus 4.5 shape — enabled + budget + effort coexist.
func TestATDD_79_1_EnabledBudgetAndEffortCoexist(t *testing.T) {
	body := captureAnthropicBody(t, true,
		WithAnthropicThinkingMode("enabled"),
		WithAnthropicThinkingBudget(8192),
		WithAnthropicEffort("high"),
	)
	th := thinkingOf(t, body)
	if th["type"] != "enabled" {
		t.Errorf("thinking.type = %v, want enabled", th["type"])
	}
	if bt, _ := th["budget_tokens"].(float64); int(bt) != 8192 {
		t.Errorf("budget_tokens = %v, want 8192", th["budget_tokens"])
	}
	if th["display"] != "summarized" {
		t.Errorf("thinking.display = %v, want summarized", th["display"])
	}
	if effortOf(body) != "high" {
		t.Errorf("output_config.effort = %q, want high (no longer exclusive with budget)", effortOf(body))
	}
}

// AC2 ④: a type outside the SDK union is injected verbatim, without display.
func TestATDD_79_1_UnknownModePassthrough(t *testing.T) {
	for _, streaming := range []bool{true, false} {
		body := captureAnthropicBody(t, streaming,
			WithAnthropicThinkingMode("between_tools"),
			WithAnthropicEffort("medium"),
		)
		th := thinkingOf(t, body)
		if th["type"] != "between_tools" {
			t.Errorf("streaming=%v thinking.type = %v, want between_tools", streaming, th["type"])
		}
		if _, has := th["display"]; has {
			t.Errorf("streaming=%v display must not be sent for non-adaptive/enabled types", streaming)
		}
		if effortOf(body) != "medium" {
			t.Errorf("streaming=%v effort = %q, want medium", streaming, effortOf(body))
		}
	}
}

// AC2 ⑤: disabled → no display.
func TestATDD_79_1_DisabledHasNoDisplay(t *testing.T) {
	body := captureAnthropicBody(t, true, WithAnthropicThinkingMode("disabled"))
	th := thinkingOf(t, body)
	if th["type"] != "disabled" {
		t.Errorf("thinking.type = %v, want disabled", th["type"])
	}
	if _, has := th["display"]; has {
		t.Errorf("display must not be sent with disabled")
	}
	if got := maxTokensOf(body); got != anthropicCompatMaxOutput {
		t.Errorf("max_tokens = %d, want %d (streaming default on a compatible host)", got, anthropicCompatMaxOutput)
	}
}

// AC4 ⑥: display passthrough.
func TestATDD_79_1_DisplayPassthrough(t *testing.T) {
	body := captureAnthropicBody(t, true, WithAnthropicEffort("high"), WithAnthropicThinkingDisplay("omitted"))
	if d := thinkingOf(t, body)["display"]; d != "omitted" {
		t.Errorf("display = %v, want omitted", d)
	}
}

// AC5 ⑦: an explicit max_tokens wins over the thinking default.
func TestATDD_79_1_ExplicitMaxTokensWins(t *testing.T) {
	body := captureAnthropicBody(t, true, WithAnthropicEffort("high"), WithAnthropicMaxTokens(4096))
	if got := maxTokensOf(body); got != 4096 {
		t.Errorf("max_tokens = %d, want explicit 4096", got)
	}
}

// AC6 ⑧: nothing configured → no thinking, streaming default max_tokens.
func TestATDD_79_1_NothingConfigured_NoThinking(t *testing.T) {
	body := captureAnthropicBody(t, true)
	if _, has := body["thinking"]; has {
		t.Errorf("thinking must be omitted when nothing is configured: %#v", body["thinking"])
	}
	if _, has := body["output_config"]; has {
		t.Errorf("output_config must be omitted when effort is unset")
	}
	if got := maxTokensOf(body); got != anthropicCompatMaxOutput {
		t.Errorf("max_tokens = %d, want %d", got, anthropicCompatMaxOutput)
	}
}

// AC6: legacy budget-only config → enabled (+ display, + thinking default max_tokens).
func TestATDD_79_1_LegacyBudgetOnly(t *testing.T) {
	body := captureAnthropicBody(t, true, WithAnthropicThinkingBudget(8192))
	th := thinkingOf(t, body)
	if th["type"] != "enabled" {
		t.Errorf("thinking.type = %v, want enabled", th["type"])
	}
	if got := maxTokensOf(body); got != 32000 {
		t.Errorf("max_tokens = %d, want 32000", got)
	}
}

// AC1: factory wires the new fields; non-anthropic drivers ignore them.
func TestATDD_79_1_FactoryWiresThinkingFields(t *testing.T) {
	cfg := ProviderConfig{
		Name: "a", Driver: DriverAnthropic, DefaultModel: "m",
		ThinkingMode: "between_tools", ThinkingDisplay: "updates",
	}
	drv, err := CreateDriverWithEnv(cfg, func(string) string { return "" })
	if err != nil {
		t.Fatalf("CreateDriverWithEnv: %v", err)
	}
	ad := drv.(*AnthropicDriver)
	if ad.thinkingMode != "between_tools" || ad.thinkingDisplay != "updates" {
		t.Errorf("thinkingMode/Display = %q/%q, want between_tools/updates", ad.thinkingMode, ad.thinkingDisplay)
	}
}

// AC5 regression guard: when the default max_tokens does not exceed the budget,
// the bump adds the 4096 base (pre-79.1 semantics), not the thinking default —
// otherwise a call-path budget of 16000 becomes 32000 and trips the SDK's
// non-streaming guard (~21333) before any request is sent.
func TestATDD_79_1_BudgetBumpUsesBaseHeadroom_Call(t *testing.T) {
	body := captureAnthropicBody(t, false,
		WithAnthropicThinkingMode("enabled"),
		WithAnthropicThinkingBudget(16000),
	)
	if got := maxTokensOf(body); got != 16000+4096 {
		t.Errorf("max_tokens = %d, want %d (budget + 4096 base headroom)", got, 16000+4096)
	}
}

// AC5: the call-path default respects the SDK's per-model non-streaming cap.
func TestATDD_79_1_CallDefaultRespectsModelNonStreamingCap(t *testing.T) {
	// Story 79.4 AC5: read the model from the SDK's own table instead of
	// hard-coding one — anthropic-sdk-go v1.84 dropped claude-opus-4-1-*.
	model, capTokens := "", 0
	for m, c := range constant.ModelNonStreamingTokens {
		if c < anthropicThinkingMaxTokensCall && (model == "" || m < model) {
			model, capTokens = m, c
		}
	}
	if model == "" {
		t.Skip("SDK ModelNonStreamingTokens has no model capped below the 16000 call default")
	}
	body := captureAnthropicBody(t, false, WithAnthropicEffort("high"), WithAnthropicModel(model))
	if got := maxTokensOf(body); got != capTokens {
		t.Errorf("model %s: max_tokens = %d, want %d (SDK non-streaming cap)", model, got, capTokens)
	}
}

// AC1 via the real YAML path: providers.yaml → ParseProvidersConfig → factory.
func TestATDD_79_1_YAMLPathReachesDriver(t *testing.T) {
	data := []byte(`version: "1"
default_provider: a
providers:
  - name: a
    driver: anthropic
    default_model: m
    thinking_mode: between_tools
    thinking_display: omitted
`)
	cfg, err := ParseProvidersConfig(data)
	if err != nil {
		t.Fatalf("ParseProvidersConfig: %v", err)
	}
	drv, err := CreateDriverWithEnv(cfg.Providers[0], func(string) string { return "" })
	if err != nil {
		t.Fatalf("CreateDriverWithEnv: %v", err)
	}
	ad := drv.(*AnthropicDriver)
	if ad.thinkingMode != "between_tools" || ad.thinkingDisplay != "omitted" {
		t.Errorf("thinkingMode/Display = %q/%q, want between_tools/omitted", ad.thinkingMode, ad.thinkingDisplay)
	}
}

// Reserved value "omit": effort only, no thinking field — restores the
// pre-79.1 request shape (byte-identical apart from nothing).
func TestATDD_79_1_OmitRestoresEffortOnlyShape(t *testing.T) {
	body := captureAnthropicBody(t, true, WithAnthropicThinkingMode("omit"), WithAnthropicEffort("high"))
	if _, has := body["thinking"]; has {
		t.Errorf("thinking must be omitted with thinking_mode=omit: %#v", body["thinking"])
	}
	if effortOf(body) != "high" {
		t.Errorf("output_config.effort = %q, want high", effortOf(body))
	}
	if got := maxTokensOf(body); got != anthropicCompatMaxOutput {
		t.Errorf("max_tokens = %d, want %d (streaming default, no thinking sent)", got, anthropicCompatMaxOutput)
	}
}
