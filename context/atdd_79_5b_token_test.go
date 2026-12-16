package context

import (
	"strings"
	"testing"
)

// Story 79.5b: an openai_item block counts Type + Thinking only; its Data
// (raw item JSON) repeats counted text and carries an opaque credential.
// Every other block type still counts Data.
func TestATDD_79_5b_OpenAIItemDataNotCounted(t *testing.T) {
	big := strings.Repeat("x", 7000)
	base := EstimateMessageTokens(Message{Role: RoleAssistant, ReasoningBlocks: []ReasoningBlock{{Type: "openai_item", Thinking: "plan"}}})
	withData := EstimateMessageTokens(Message{Role: RoleAssistant, ReasoningBlocks: []ReasoningBlock{{Type: "openai_item", Thinking: "plan", Data: big}}})
	if withData != base {
		t.Errorf("openai_item Data must not be counted: %d vs %d", withData, base)
	}
	red := EstimateMessageTokens(Message{Role: RoleAssistant, ReasoningBlocks: []ReasoningBlock{{Type: "redacted_thinking", Data: big}}})
	if red < 1000 {
		t.Errorf("redacted_thinking Data must still count, got %d", red)
	}
}
