package llm

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

func allEvents(t *testing.T, d LLMDriver) []StreamEvent {
	t.Helper()
	ch, err := d.Stream(context.Background(), LLMRequest{Intent: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	var evs []StreamEvent
	for ev := range ch {
		evs = append(evs, ev)
	}
	return evs
}

// A stray line, such as a warning of a hook, must not discard a session that
// went on to succeed.
func TestCLIStream_StrayLineDoesNotFailTheSession(t *testing.T) {
	const stray = `echo 'warning: something odd'; `
	drivers := cliStreamDrivers(stray+`echo '{"type":"result","subtype":"success","result":"the answer"}'`, 5*time.Second)
	codex := NewCodexCliDriver()
	codex.cmdBuilder = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "sh", "-c", stray+
			`echo '{"type":"item.completed","item":{"id":"i","type":"agent_message","text":"the answer"}}'; echo '{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}'`)
	}
	drivers["codex"] = codex
	for name, d := range drivers {
		t.Run(name, func(t *testing.T) {
			evs := allEvents(t, d)
			if i := slices.IndexFunc(evs, func(e StreamEvent) bool { return e.Type == "error" }); i >= 0 {
				t.Fatalf("error event: %v", evs[i].Err)
			}
			if len(evs) == 0 || evs[len(evs)-1].Type != "done" {
				t.Errorf("events = %+v, want done at the end", evs)
			}
		})
	}
}

// Without a result, the unreadable output is the best hint at what went wrong.
func TestCLIStream_StrayLineShownWhenNoResultCame(t *testing.T) {
	d := cliStreamDrivers(`echo 'Please log in first'`, 5*time.Second)["claude"]
	f := &LLMFile{driver: d, devicePath: "/dev/llm/claude", mode: "stream"}
	req, _ := json.Marshal(LLMRequest{Intent: "hi"})
	err := f.Write(context.Background(), req)
	if !errors.Is(err, ErrStreamIncomplete) || !strings.Contains(err.Error(), "Please log in first") {
		t.Errorf("err = %v, want ErrStreamIncomplete with the output line", err)
	}
}

// Some OpenAI-compatible endpoints give every chunk a new id.
func TestOpenAIStream_ToolCallWithChangingChunkIDs(t *testing.T) {
	srv := partialServer(t, []string{
		`data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Read","arguments":"{\"pa"}}]}}]}`,
		`data: {"id":"c2","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"th\":\"/x\"}"}}]}}]}`,
		`data: {"id":"c3","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		"data: [DONE]",
	}, false)
	ev := lastEvent(t, httpStreamDrivers(srv.URL, 5*time.Second)["openai"])
	if ev.Type != "done" || len(ev.ToolCalls) != 1 || ev.ToolCalls[0].Input["path"] != "/x" {
		t.Errorf("last event = %s %+v err=%v, want the complete tool call", ev.Type, ev.ToolCalls, ev.Err)
	}
}

// The kernel turns is_error into the exit code of a Claude subagent.
func TestClaude_ToolResultKeepsIsError(t *testing.T) {
	var b claudeContentBlock
	if err := json.Unmarshal([]byte(`{"type":"tool_result","tool_use_id":"t","content":"boom","is_error":true}`), &b); err != nil {
		t.Fatal(err)
	}
	if got := contentBlocksToAny([]claudeContentBlock{b})[0]["is_error"]; got != true {
		t.Errorf("is_error = %v, want true", got)
	}
}
