package llm

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/openai/openai-go/v3/responses"
)

const (
	b5Reasoning = `{"type":"reasoning","id":"rs_x","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"ENC_SECRET_X"}`
	b5CallA     = `{"type":"function_call","id":"fc_a","call_id":"call_a","name":"Read","arguments":"{\"path\":\"a.go\"}","status":"completed"}`
	b5CallBad   = `{"type":"function_call","id":"fc_b","call_id":"call_b","name":"Read","arguments":"{\"path\":","status":"completed"}`
	b5Msg       = `{"type":"message","id":"msg_x","role":"assistant","status":"completed","phase":"commentary","content":[{"type":"output_text","text":"checking","annotations":[]}]}`
)

func b5Final(items ...string) string {
	return `{"id":"r","object":"response","status":"completed","model":"gpt-5.5","output":[` + strings.Join(items, ",") + `],` +
		`"usage":{"input_tokens":1,"input_tokens_details":{"cached_tokens":0},"output_tokens":1,"output_tokens_details":{"reasoning_tokens":1},"total_tokens":2}}`
}

func archived(items ...string) []ReasoningBlock {
	var out []ReasoningBlock
	for _, it := range items {
		out = append(out, ReasoningBlock{Type: ResponsesItemBlockType, Data: it})
	}
	return out
}

func inputOf(t *testing.T, body string) []string {
	t.Helper()
	var req struct {
		Input []json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("decode: %v\n%s", err, body)
	}
	var out []string
	for _, it := range req.Input {
		out = append(out, string(it))
	}
	return out
}

// AC1: tools declared as function tools with strict:false; defaults for
// parallel_tool_calls / tool_choice are not sent.
func TestATDD_79_5b_ToolsRequest(t *testing.T) {
	ts, c := respServer(t, 200, b5Final(b5Msg), "")
	_, err := respDriver(ts).CallWithTools(context.Background(), LLMRequest{Intent: "hi"}, []ToolDef{
		{Name: "Read", Description: "read a file", Parameters: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}},
		{Name: "Bare"},
	})
	if err != nil {
		t.Fatal(err)
	}
	body := c.last()
	for _, want := range []string{`"name":"Read"`, `"description":"read a file"`, `"strict":false`, `"type":"function"`, `"name":"Bare"`} {
		if !strings.Contains(body, want) {
			t.Errorf("tools missing %s:\n%s", want, body)
		}
	}
	for _, banned := range []string{"parallel_tool_calls", "tool_choice", `"strict":true`} {
		if strings.Contains(body, banned) {
			t.Errorf("must not send %s:\n%s", banned, body)
		}
	}
}

// AC2 + AC3: call_id (not item id), ParseError, order; Call and Stream hand
// out identical ToolCalls and identical verbatim, ordered archives.
func TestATDD_79_5b_ToolCallsAndArchiveConsistent(t *testing.T) {
	final := b5Final(b5Reasoning, b5Msg, b5CallA, b5CallBad)
	stream := sse(
		`{"type":"response.function_call_arguments.delta","item_id":"fc_a","output_index":2,"delta":"{\"pa","sequence_number":1}`,
		`{"type":"response.completed","sequence_number":2,"response":`+final+`}`)
	ts, _ := respServer(t, 200, final, stream)
	d := respDriver(ts)
	r, err := d.CallWithTools(context.Background(), LLMRequest{Intent: "hi"}, []ToolDef{{Name: "Read"}})
	if err != nil {
		t.Fatal(err)
	}
	ch, err := d.StreamWithTools(context.Background(), LLMRequest{Intent: "hi"}, []ToolDef{{Name: "Read"}})
	if err != nil {
		t.Fatal(err)
	}
	var done StreamEvent
	for ev := range ch {
		if ev.Type == "done" {
			done = ev
		}
		if ev.Type == "error" {
			t.Fatal(ev.Err)
		}
	}
	for name, got := range map[string]struct {
		calls  []ToolCall
		blocks []ReasoningBlock
	}{"call": {r.ToolCalls, r.ReasoningBlocks}, "stream": {done.ToolCalls, done.ReasoningBlocks}} {
		if len(got.calls) != 2 || got.calls[0].ID != "call_a" || got.calls[0].Input["path"] != "a.go" ||
			got.calls[1].ID != "call_b" || got.calls[1].ParseError == "" || got.calls[1].Input != nil {
			t.Errorf("%s tool calls = %+v", name, got.calls)
		}
		want := []string{b5Reasoning, b5Msg, b5CallA, b5CallBad}
		if len(got.blocks) != len(want) {
			t.Fatalf("%s archived %d items, want %d", name, len(got.blocks), len(want))
		}
		for i, w := range want {
			if got.blocks[i].Type != ResponsesItemBlockType || got.blocks[i].Data != w {
				t.Errorf("%s block %d = %+v, want verbatim %s", name, i, got.blocks[i], w)
			}
		}
		if got.blocks[0].Thinking != "plan" {
			t.Errorf("%s reasoning summary on block = %q", name, got.blocks[0].Thinking)
		}
	}
}

// AC4: archived turn replayed verbatim and in order; the message item carries
// the text, so Content is not re-sent.
func TestATDD_79_5b_ReplayVerbatimInOrder(t *testing.T) {
	_, items := inputNoModel(LLMRequest{Messages: []Message{
		{Role: "user", Content: "u"},
		{Role: "assistant", Content: "checking", ToolCalls: []ToolCall{{ID: "call_a", Name: "Read", Input: map[string]any{"path": "a.go"}}},
			ReasoningBlocks: archived(b5Reasoning, b5Msg, b5CallA)},
		{Role: "tool", ToolCallID: "call_a", Content: "body"},
	}})
	b, _ := json.Marshal(responses.ResponseNewParams{Input: responses.ResponseNewParamsInputUnion{OfInputItemList: items}})
	got := inputOf(t, string(b))
	if len(got) != 5 || got[1] != b5Reasoning || got[2] != b5Msg || got[3] != b5CallA {
		t.Fatalf("replay = %v", got)
	}
	if !strings.Contains(got[4], `"type":"function_call_output"`) {
		t.Errorf("tool output = %s", got[4])
	}
	if strings.Count(string(b), "checking") != 1 {
		t.Errorf("assistant text sent twice: %s", b)
	}
}

// AC4: rnix's ToolCalls are authoritative over the archive.
func TestATDD_79_5b_ReplayToolCallsAuthoritative(t *testing.T) {
	_, items := inputNoModel(LLMRequest{Messages: []Message{
		{Role: "assistant", ReasoningBlocks: archived(b5Reasoning, b5CallA), ToolCalls: []ToolCall{
			{ID: "call_a", Name: "Read", Input: map[string]any{"path": "fixed.go"}}, // changed arguments
			{ID: "call_c", Name: "Glob", Input: map[string]any{"p": "*"}},           // not in the archive
		}},
	}})
	b, _ := json.Marshal(responses.ResponseNewParams{Input: responses.ResponseNewParamsInputUnion{OfInputItemList: items}})
	got := inputOf(t, string(b))
	if len(got) != 3 {
		t.Fatalf("items = %v", got)
	}
	if got[0] != b5Reasoning {
		t.Errorf("reasoning must stay verbatim: %s", got[0])
	}
	if !strings.Contains(got[1], `"call_id":"call_a"`) || !strings.Contains(got[1], `fixed.go`) || strings.Contains(got[1], "a.go\\\"") && !strings.Contains(got[1], "fixed.go") {
		t.Errorf("changed arguments must overwrite the archive: %s", got[1])
	}
	if !strings.Contains(got[1], `"id":"fc_a"`) {
		t.Errorf("other archived fields must survive the rewrite: %s", got[1])
	}
	if !strings.Contains(got[2], `"call_id":"call_c"`) {
		t.Errorf("a ToolCall missing from the archive must be appended: %s", got[2])
	}
}

// AC4: history without an archive (other provider, older session) keeps the
// 79.5a rebuild path.
func TestATDD_79_5b_ReplayFallbackRebuild(t *testing.T) {
	_, items := inputNoModel(LLMRequest{Messages: []Message{
		{Role: "assistant", Content: "hi", ToolCalls: []ToolCall{{ID: "c1", Name: "Read"}},
			ReasoningBlocks: []ReasoningBlock{{Type: "thinking", Thinking: "anthropic thought", Signature: "sig"}}},
	}})
	b, _ := json.Marshal(responses.ResponseNewParams{Input: responses.ResponseNewParamsInputUnion{OfInputItemList: items}})
	s := string(b)
	if !strings.Contains(s, `{"content":"hi","role":"assistant"}`) || !strings.Contains(s, `"call_id":"c1"`) || strings.Contains(s, "anthropic thought") {
		t.Errorf("rebuild path = %s", s)
	}
}

// AC8: a refusal is the answer text, in Call and Stream alike.
func TestATDD_79_5b_Refusal(t *testing.T) {
	refusal := `{"type":"message","id":"m","role":"assistant","status":"completed","content":[{"type":"refusal","refusal":"I can't help with that."}]}`
	final := b5Final(refusal)
	stream := sse(
		`{"type":"response.refusal.delta","item_id":"m","output_index":0,"content_index":0,"delta":"I can't help with that.","sequence_number":1}`,
		`{"type":"response.completed","sequence_number":2,"response":`+final+`}`)
	ts, _ := respServer(t, 200, final, stream)
	r, err := respDriver(ts).Call(context.Background(), LLMRequest{Intent: "x"})
	if err != nil {
		t.Fatal(err)
	}
	ch, _ := respDriver(ts).Stream(context.Background(), LLMRequest{Intent: "x"})
	content, _, _, serr := drainStream(t, ch)
	if serr != nil || r.Content != "I can't help with that." || content != r.Content {
		t.Errorf("call=%q stream=%q err=%v", r.Content, content, serr)
	}
}

// AC6: on fallback, no other protocol's request carries any fragment of an
// archived Responses item.
func TestATDD_79_5b_FallbackNoLeak(t *testing.T) {
	hist := []Message{
		{Role: "user", Content: "u"},
		{Role: "assistant", Content: "checking", ToolCalls: []ToolCall{{ID: "call_a", Name: "Read", Input: map[string]any{"path": "a.go"}}},
			ReasoningBlocks: archived(b5Reasoning, b5Msg, b5CallA)},
		{Role: "tool", ToolCallID: "call_a", Content: "body"},
	}
	req := LLMRequest{Messages: hist}
	check := func(name string, v any) {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, leak := range []string{"ENC_SECRET_X", "rs_x", "fc_a", "msg_x", "openai_item", "commentary"} {
			if strings.Contains(string(b), leak) {
				t.Errorf("%s request leaks %q: %s", name, leak, b)
			}
		}
	}
	ap, _ := NewAnthropicDriver("a").buildParamsFor(req, nil, true)
	check("anthropic", ap)
	check("gemini", NewGeminiDriver("g").buildContents(req))
	op, reasoning := NewOpenAIDriver("o").buildParams(req, nil)
	check("openai", op)
	if len(reasoning) != 0 {
		t.Errorf("openai chat must not inject reasoning from openai_item blocks: %v", reasoning)
	}
}

// inputNoModel converts history without a requested model (no cross-model check).
func inputNoModel(req LLMRequest) (string, responses.ResponseInputParam) {
	return responsesInput(req, "")
}

// An archived call the kernel no longer holds would leave the reasoning item
// with nothing after it (the API validates reasoning/function_call pairing):
// the whole turn is rebuilt instead, without archived ids or encrypted state.
func TestATDD_79_5b_DroppedCallRebuildsTurn(t *testing.T) {
	_, items := inputNoModel(LLMRequest{Messages: []Message{
		{Role: "assistant", Content: "c", ReasoningBlocks: archived(b5Reasoning, b5CallA, b5CallBad),
			ToolCalls: []ToolCall{{ID: "call_a", Name: "Read", Input: map[string]any{"path": "a.go"}}}},
	}})
	b, _ := json.Marshal(responses.ResponseNewParams{Input: responses.ResponseNewParamsInputUnion{OfInputItemList: items}})
	s := string(b)
	if strings.Contains(s, "ENC_SECRET_X") || strings.Contains(s, "fc_a") || strings.Contains(s, "call_b") || !strings.Contains(s, `"call_id":"call_a"`) {
		t.Errorf("dropped call must rebuild the turn: %s", s)
	}
}

// Persisted reasoning is reusable only within a model family, and stale ids
// must not be echoed across models: a different requested model rebuilds.
func TestATDD_79_5b_CrossModelRebuildsTurn(t *testing.T) {
	blocks := archived(b5Reasoning, b5CallA)
	for i := range blocks {
		blocks[i].Signature = "gpt-5.5"
	}
	hist := []Message{{Role: "assistant", ReasoningBlocks: blocks,
		ToolCalls: []ToolCall{{ID: "call_a", Name: "Read", Input: map[string]any{"path": "a.go"}}}}}
	marshal := func(model string) string {
		_, items := responsesInput(LLMRequest{Messages: hist}, model)
		b, _ := json.Marshal(responses.ResponseNewParams{Input: responses.ResponseNewParamsInputUnion{OfInputItemList: items}})
		return string(b)
	}
	if same := marshal("gpt-5.5"); !strings.Contains(same, "ENC_SECRET_X") {
		t.Errorf("same model must replay the archive: %s", same)
	}
	if other := marshal("gpt-6"); strings.Contains(other, "ENC_SECRET_X") || strings.Contains(other, "fc_a") || !strings.Contains(other, `"call_id":"call_a"`) {
		t.Errorf("other model must rebuild without archived state: %s", other)
	}
}

// A reasoning item without encrypted_content cannot be resolved under
// store:false; echoing the following call with its fc_ id would leave it
// unpaired, so the whole turn is rebuilt.
func TestATDD_79_5b_UnencryptedReasoningRebuildsTurn(t *testing.T) {
	plain := `{"type":"reasoning","id":"rs_plain","summary":[]}`
	_, items := inputNoModel(LLMRequest{Messages: []Message{
		{Role: "assistant", ReasoningBlocks: archived(plain, b5CallA),
			ToolCalls: []ToolCall{{ID: "call_a", Name: "Read", Input: map[string]any{"path": "a.go"}}}},
	}})
	b, _ := json.Marshal(responses.ResponseNewParams{Input: responses.ResponseNewParamsInputUnion{OfInputItemList: items}})
	s := string(b)
	if strings.Contains(s, "rs_plain") || strings.Contains(s, "fc_a") || !strings.Contains(s, `"call_id":"call_a"`) {
		t.Errorf("unencrypted reasoning must rebuild the turn without archived ids: %s", s)
	}
}

// A malformed archived call comes back from the kernel with empty Input
// (context.ToolCall has no ParseError): it is re-sent with "{}".
func TestATDD_79_5b_MalformedArgsResentEmpty(t *testing.T) {
	_, items := inputNoModel(LLMRequest{Messages: []Message{
		{Role: "assistant", ReasoningBlocks: archived(b5Reasoning, b5CallBad), ToolCalls: []ToolCall{{ID: "call_b", Name: "Read"}}},
	}})
	b, _ := json.Marshal(responses.ResponseNewParams{Input: responses.ResponseNewParamsInputUnion{OfInputItemList: items}})
	if !strings.Contains(string(b), `"arguments":"{}"`) || !strings.Contains(string(b), `"id":"fc_b"`) {
		t.Errorf("malformed arguments must be re-sent as {}: %s", b)
	}
}
