package context

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestCompact_PTLRetryKeepsTheTask(t *testing.T) {
	m := NewManager()
	cid, _ := m.CtxAlloc(0)
	_ = m.AppendMessage(cid, RoleUser, "THE TASK")
	for i := range 20 {
		_ = m.AppendMessage(cid, RoleAssistant, fmt.Sprintf("answer %02d", i))
		_ = m.AppendMessage(cid, RoleUser, fmt.Sprintf("question %02d", i))
	}
	var sizes []int
	_, err := m.Compact(cid, CompactOpts{LLMCall: func(_ string, messages []Message) (string, error) {
		if messages[0].Content != "THE TASK" {
			t.Errorf("attempt %d starts with %q", len(sizes)+1, messages[0].Content)
		}
		sizes = append(sizes, len(messages))
		if len(sizes) < 3 {
			return "", errors.New("prompt is too long: llm: context length exceeded")
		}
		if last := messages[len(messages)-2].Content; !strings.HasSuffix(last, "19") {
			t.Errorf("the newest message is missing, got %q", last)
		}
		return "<summary>s</summary>", nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	// 20 rounds of 2 messages, a fifth of what is left dropped each time.
	if want := "[42 34 28]"; fmt.Sprint(sizes) != want {
		t.Errorf("request sizes = %v, want %s", sizes, want)
	}
}
