package kernel

import (
	"testing"

	rnixctx "github.com/rnixai/rnix/context"
	"github.com/rnixai/rnix/drivers/llm"
	"github.com/rnixai/rnix/vfs"
)

func TestATDD_79_7_RewriteKind(t *testing.T) {
	msgs := []rnixctx.Message{{Role: rnixctx.RoleUser, Content: "q"}, {Role: rnixctx.RoleAssistant, Content: "a"}}
	tools := []vfs.ToolDef{{Name: "Read"}}
	prev := fingerprintRequest("sys", nil, tools, msgs)
	appended := append(append([]rnixctx.Message(nil), msgs...), rnixctx.Message{Role: rnixctx.RoleTool, Content: "r"})
	edited := append([]rnixctx.Message(nil), msgs...)
	edited[0].Content = "[tool output cleared to free context]"
	for name, c := range map[string]struct {
		cur  *prefixFingerprint
		want string
	}{
		"same":            {fingerprintRequest("sys", nil, tools, msgs), ""},
		"append only":     {fingerprintRequest("sys", nil, tools, appended), ""},
		"system changed":  {fingerprintRequest("sys2", nil, tools, appended), "system"},
		"tools changed":   {fingerprintRequest("sys", nil, []vfs.ToolDef{{Name: "Read"}, {Name: "Glob"}}, msgs), "tools"},
		"earlier edited":  {fingerprintRequest("sys", nil, tools, edited), "messages"},
		"history dropped": {fingerprintRequest("sys", nil, tools, msgs[1:]), "messages"},
		"skill body":      {fingerprintRequest("sys", []llm.Skill{{Name: "s", Body: "b"}}, tools, msgs), "system"},
	} {
		if got := prev.rewriteKind(c.cur); got != c.want {
			t.Errorf("%s: rewriteKind = %q, want %q", name, got, c.want)
		}
	}
}

func TestATDD_79_7_HasSignedThinking(t *testing.T) {
	for name, c := range map[string]struct {
		rbs  []rnixctx.ReasoningBlock
		want bool
	}{
		"none":              {nil, false},
		"signed thinking":   {[]rnixctx.ReasoningBlock{{Type: "thinking", Signature: "s"}}, true},
		"unsigned thinking": {[]rnixctx.ReasoningBlock{{Type: "thinking"}}, false},
		"redacted":          {[]rnixctx.ReasoningBlock{{Type: "redacted_thinking", Data: "d"}}, true},
		"openai item":       {[]rnixctx.ReasoningBlock{{Type: "openai_item", Data: "{}"}}, false},
		"gemini thought":    {[]rnixctx.ReasoningBlock{{Type: "thought", ThoughtSignature: []byte("x")}}, false},
	} {
		if got := hasSignedThinking([]rnixctx.Message{{Role: rnixctx.RoleAssistant, ReasoningBlocks: c.rbs}}); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}
