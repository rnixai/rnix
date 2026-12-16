package llm

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
)

// Regression (found on the real API, 2026-12-16): a replayed tool_use input
// was a []byte in ToolUseBlockParam.Input (`any`), which encoding/json emits
// as a base64 string — the API answered every second request of a tool loop
// with 400 "tool_use.input: Input should be an object".
func TestAnthropicReplayedToolUseInputIsObject(t *testing.T) {
	for name, c := range map[string]struct {
		in   map[string]any
		want string
	}{
		"arguments":    {map[string]any{"command": "head -n 5 go.mod"}, `"input":{"command":"head -n 5 go.mod"}`},
		"no arguments": {nil, `"input":{}`},
		"empty map":    {map[string]any{}, `"input":{}`},
	} {
		t.Run(name, func(t *testing.T) {
			msg := buildAnthropicAssistantMsg(Message{Role: "assistant", ToolCalls: []ToolCall{{ID: "toolu_1", Name: "Bash", Input: c.in}}})
			b, err := json.Marshal(anthropic.MessageNewParams{Model: "m", MaxTokens: 1, Messages: []anthropic.MessageParam{msg}})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(b), c.want) {
				t.Errorf("tool_use input not a JSON object (want %s):\n%s", c.want, b)
			}
		})
	}
}
