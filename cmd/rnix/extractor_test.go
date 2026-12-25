package main

import (
	"testing"

	"github.com/rnixai/rnix/drivers/llm"
)

// WebFetch hands the text of any web page to this driver. A CLI provider would
// run it as an agent with all of its own tools.
func TestNewLLMExtractor_NeverUsesCLIProviders(t *testing.T) {
	for _, tt := range []struct {
		driver string
		want   bool
	}{{"claude-cli", false}, {"codex-cli", false}, {"openai", true}} {
		reg := llm.NewDriverRegistry()
		if err := reg.Register("p", llm.NewClaudeCliDriver()); err != nil {
			t.Fatal(err)
		}
		cfg := &llm.ProvidersConfig{DefaultProvider: "p", Providers: []llm.ProviderConfig{{Name: "p", Driver: tt.driver}}}
		if got := newLLMExtractor(reg, cfg) != nil; got != tt.want {
			t.Errorf("%s: extractor used = %v", tt.driver, got)
		}
	}
}
