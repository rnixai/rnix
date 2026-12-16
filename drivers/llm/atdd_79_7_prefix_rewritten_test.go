package llm

import (
	"context"
	"strings"
	"testing"
)

// Story 79.7 D4/D5: the prefix_rewritten hint becomes drop_block only where it
// is free — a binding-capable endpoint with adaptive thinking. Everywhere else
// the request stays byte-identical to the same request without the hint: no
// beta header, no block_binding, and never the strip-all fallback.
func TestATDD_79_7_PrefixRewrittenGating(t *testing.T) {
	cases := []struct {
		name     string
		opts     []AnthropicOption
		official bool // treat the test server as binding-capable
		wantDrop bool
	}{
		{"strict+adaptive", []AnthropicOption{WithAnthropicEffort("high"), WithAnthropicThinkingBinding("error")}, false, true},
		{"official+adaptive", []AnthropicOption{WithAnthropicEffort("high")}, true, true},
		{"compat endpoint+adaptive", []AnthropicOption{WithAnthropicEffort("high")}, false, false},
		{"official+budget", []AnthropicOption{WithAnthropicThinkingBudget(2048)}, true, false},
		{"official+unset", nil, true, false},
		{"official+omit", []AnthropicOption{WithAnthropicEffort("high"), WithAnthropicThinkingMode("omit")}, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ts, cap := bindingServer(t, 200, "", "")
			defer ts.Close()
			d := bindingDriver(ts, c.opts...)
			if c.official {
				d.bindingControls = true
			}
			for _, hint := range []string{"", ThinkingBindingPrefixRewritten} {
				if _, err := d.Call(context.Background(), LLMRequest{Messages: historyWithThinking(), ThinkingBinding: hint}); err != nil {
					t.Fatal(err)
				}
			}
			cap.mu.Lock()
			base, hinted := cap.bodies[0], cap.bodies[1]
			hintedBetas := strings.Join(cap.betas[1], ",")
			cap.mu.Unlock()
			gotDrop := strings.Contains(hinted, `"prefix_mismatch_behavior":"drop_block"`)
			if gotDrop != c.wantDrop {
				t.Fatalf("drop_block sent = %v, want %v:\n%s", gotDrop, c.wantDrop, hinted)
			}
			if c.wantDrop {
				if !strings.Contains(hintedBetas, "thinking-binding-controls") || !strings.Contains(hinted, `"signature":"sig-1"`) {
					t.Errorf("drop_block must ride the beta header and keep the blocks (server-side drop): betas=%q", hintedBetas)
				}
				return
			}
			if hinted != base || strings.Join(cap.betas[0], ",") != hintedBetas {
				t.Errorf("inapplicable hint changed the request:\nbase   %s\nhinted %s", base, hinted)
			}
		})
	}
}

// The 79.3 latch (drop_block from a real API mismatch) is unchanged: on a
// budget config it still strips every thinking block.
func TestATDD_79_7_LatchStillStripsInBudgetMode(t *testing.T) {
	ts, cap := bindingServer(t, 200, "", "")
	defer ts.Close()
	d := bindingDriver(ts, WithAnthropicThinkingBudget(2048))
	if _, err := d.Call(context.Background(), LLMRequest{Messages: historyWithThinking(), ThinkingBinding: ThinkingBindingDropBlock}); err != nil {
		t.Fatal(err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if strings.Contains(cap.bodies[0], "sig-1") {
		t.Errorf("latched budget-mode request must strip thinking blocks: %s", cap.bodies[0])
	}
}

func TestATDD_79_7_OfficialEndpoint(t *testing.T) {
	t.Setenv("ANTHROPIC_BASE_URL", "")
	for url, want := range map[string]bool{
		"":                                   true,
		"https://api.anthropic.com":          true,
		"https://api.anthropic.com/v1/":      true,
		"https://api.deepseek.com/anthropic": false,
		"http://127.0.0.1:8080":              false,
		"https://api.anthropic.com.evil.io":  false,
	} {
		if got := anthropicOfficialEndpoint(url); got != want {
			t.Errorf("anthropicOfficialEndpoint(%q) = %v, want %v", url, got, want)
		}
	}
	t.Setenv("ANTHROPIC_BASE_URL", "https://api.deepseek.com/anthropic")
	if anthropicOfficialEndpoint("") {
		t.Error("an empty base_url falls back to ANTHROPIC_BASE_URL in the SDK; a compatible endpoint there is not official")
	}
}
