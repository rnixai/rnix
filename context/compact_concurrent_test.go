package context

import (
	"slices"
	"testing"
)

const testSummary = "<summary>SUMMARY</summary>"

// A process may keep running while its history is summarized.
func TestCompact_KeepsMessagesAddedMeanwhile(t *testing.T) {
	call := func(id string) []ToolCall { return []ToolCall{{ID: id, Name: "Read"}} }
	for name, tc := range map[string]struct {
		before, during func(m *Manager, add func(error))
		want           []string // role:content after the summary
	}{
		"between turns": {
			before: func(m *Manager, add func(error)) {},
			during: func(m *Manager, add func(error)) {
				add(m.AppendMessage(1, RoleUser, "new input"))
				add(m.AppendAssistantWithToolCalls(1, "calling", "", nil, call("b")))
				add(m.AppendToolResult(1, "b", "result b"))
			},
			want: []string{"user:new input", "assistant:calling", "tool:result b"},
		},
		"while a tool runs": {
			before: func(m *Manager, add func(error)) {
				add(m.AppendAssistantWithToolCalls(1, "calling", "", nil, append(call("a"), call("b")...)))
				add(m.AppendToolResult(1, "a", "result a"))
			},
			during: func(m *Manager, add func(error)) { add(m.AppendToolResult(1, "b", "result b")) },
			want:   []string{"assistant:calling", "tool:result a", "tool:result b"},
		},
		"nothing added": {
			before: func(m *Manager, add func(error)) {
				add(m.AppendAssistantWithToolCalls(1, "calling", "", nil, call("a")))
				add(m.AppendToolResult(1, "a", "result a"))
			},
			during: func(m *Manager, add func(error)) {},
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := NewManager()
			cid, err := m.CtxAlloc(0)
			if err != nil || cid != 1 {
				t.Fatalf("cid = %d, %v", cid, err)
			}
			add := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			for range 3 {
				add(m.AppendMessage(cid, RoleUser, "old"))
				add(m.AppendMessage(cid, RoleAssistant, "old"))
			}
			tc.before(m, add)
			if _, err := m.Compact(cid, CompactOpts{LLMCall: func(string, []Message) (string, error) {
				tc.during(m, add)
				return testSummary, nil
			}}); err != nil {
				t.Fatal(err)
			}
			ctx, _ := m.GetContext(cid)
			var got []string
			for _, msg := range ctx.Messages[2:] {
				got = append(got, string(msg.Role)+":"+msg.Content)
			}
			if ctx.Messages[1].Content != "SUMMARY" || !slices.Equal(got, tc.want) {
				t.Errorf("after the summary: %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCompact_GivesUpWhenHistoryWasShortened(t *testing.T) {
	m := NewManager()
	cid, _ := m.CtxAlloc(0)
	for range 6 {
		_ = m.AppendMessage(cid, RoleUser, "q")
		_ = m.AppendMessage(cid, RoleAssistant, "a")
	}
	compact := func() error {
		_, err := m.Compact(cid, CompactOpts{LLMCall: func(string, []Message) (string, error) { return testSummary, nil }})
		return err
	}
	_, err := m.Compact(cid, CompactOpts{LLMCall: func(string, []Message) (string, error) {
		return testSummary, compact()
	}})
	if err == nil {
		t.Error("the second result replaced the first")
	}
}
