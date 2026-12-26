package llm

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// scriptBuilder runs script as the CLI; the CLI's arguments are "$@".
func scriptBuilder(script string) CommandBuilder {
	return func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "sh", append([]string{"-c", script, "cli"}, args...)...)
	}
}

func scriptedCLIs(script string) map[string]LLMDriver {
	b := scriptBuilder(script)
	return map[string]LLMDriver{
		"claude": NewClaudeCliDriver(WithCommandBuilder(b)),
		"codex":  NewCodexCliDriver(CodexWithCommandBuilder(b)),
		"cursor": NewCursorCliDriver(CursorWithCommandBuilder(b)),
		"qwen":   NewQwenCliDriver(QwenWithCommandBuilder(b)),
	}
}

func streamEvents(t *testing.T, d LLMDriver, req LLMRequest) []StreamEvent {
	t.Helper()
	ch, err := d.Stream(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	var out []StreamEvent
	for evt := range ch {
		out = append(out, evt)
	}
	if len(out) == 0 {
		t.Fatal("no events")
	}
	return out
}

func echoLines(lines ...string) string {
	return "cat >/dev/null\ncat <<'EOF'\n" + strings.Join(lines, "\n") + "\nEOF\n"
}

const cliResultLine = `{"type":"result","subtype":"success","result":"ok","is_error":false}`

// A message arrives in one frame per content block, each with the same usage.
func TestClaudeUsageCountedOncePerMessage(t *testing.T) {
	frame := func(id, block string, in, out string) string {
		return `{"type":"assistant","message":{"id":"` + id + `","role":"assistant","content":[` + block + `],"usage":{"input_tokens":` + in + `,"output_tokens":` + out + `}}}`
	}
	text := `{"type":"text","text":"x"}`
	d := scriptedCLIs(echoLines(
		frame("m1", text, "1000", "10"), frame("m1", text, "1000", "10"), frame("m1", text, "1000", "25"),
		frame("m2", text, "500", "5"), cliResultLine))["claude"]
	var in, out, n int
	for _, evt := range streamEvents(t, d, LLMRequest{Intent: "x"}) {
		if evt.Type == "usage" {
			n++
			in += evt.InputTokens
			out += evt.OutputTokens
			if evt.TokensUsed != evt.InputTokens+evt.OutputTokens {
				t.Errorf("tokens used = %d for %d+%d", evt.TokensUsed, evt.InputTokens, evt.OutputTokens)
			}
		}
	}
	if in != 1500 || out != 30 || n != 3 {
		t.Errorf("usage = %d in, %d out in %d events; want 1500, 30, 3", in, out, n)
	}
}

func TestClaudeSystemFramesKeepTheirFields(t *testing.T) {
	d := scriptedCLIs(echoLines(
		`{"type":"system","subtype":"init","session_id":"s1","tools":["Bash"],"cwd":"/x"}`,
		`{"type":"system","subtype":"api_retry","session_id":"s1","uuid":"u","attempt":2,"error":"overloaded","detail":{"a":1}}`,
		cliResultLine))["claude"]
	evts := streamEvents(t, d, LLMRequest{Intent: "x"})
	if evts[0].Data["session_id"] != "s1" || evts[0].Data["cwd"] != nil {
		t.Errorf("init data = %v", evts[0].Data)
	}
	got, _ := json.Marshal(evts[1].Data)
	if string(got) != `{"attempt":2,"error":"overloaded","subtype":"api_retry"}` {
		t.Errorf("api_retry data = %s", got)
	}
}

func TestCLIFailureKeepsTheMessage(t *testing.T) {
	for _, c := range []struct {
		msg  string
		want error
	}{
		{"Invalid API key for org 7", ErrAuth},
		{"Selected model is at capacity. Please try a different model.", ErrServerOverloaded},
		{"We're currently experiencing high demand, which may cause temporary errors.", ErrServerOverloaded},
		{"There's an issue with the selected model (opus-9). It may not exist or you may not have access to it.", ErrModelNotFound},
		{"The model `gpt-9` does not exist or you do not have access to it.", ErrModelNotFound},
		{"The 'gpt-9' model is not supported when using Codex with a ChatGPT account.", ErrModelNotFound},
		{"API rate limited (5 per minute)", ErrRateLimitThrottle},
		{"You've hit your weekly limit", ErrQuotaExhausted},
	} {
		quoted, _ := json.Marshal(c.msg)
		result := `{"type":"result","subtype":"error","is_error":true,"result":` + string(quoted) + `}`
		failed := `{"type":"turn.failed","error":{"message":` + string(quoted) + `}}`
		script := echoLines(result, failed)
		for name, d := range scriptedCLIs(script) {
			evts := streamEvents(t, d, LLMRequest{Intent: "x"})
			err := evts[len(evts)-1].Err
			if !errors.Is(err, c.want) || !strings.Contains(err.Error(), c.msg) {
				t.Errorf("%s: error for %q = %v, want the message and %v", name, c.msg, err, c.want)
			}
		}
	}
}

func TestCLIFailureSkipsStderrNotices(t *testing.T) {
	script := `cat >/dev/null
echo "WARNING: proceeding, even though we could not create PATH aliases: x" >&2
echo "Reading additional input from stdin..." >&2
echo "Error: the real reason" >&2
exit 1`
	for name, d := range scriptedCLIs(script) {
		evts := streamEvents(t, d, LLMRequest{Intent: "x"})
		msg := evts[len(evts)-1].Err.Error()
		if first, _, _ := strings.Cut(msg, "\n"); !strings.Contains(first, "the real reason") {
			t.Errorf("%s: first line = %q", name, first)
		}
	}
}

func TestCodexResetTime(t *testing.T) {
	now := time.Date(2026, 8, 5, 13, 0, 20, 0, time.Local)
	for msg, want := range map[string]time.Time{
		"You've hit your usage limit. Upgrade to Pro (https://x) or try again at 3:05 PM.": time.Date(2026, 8, 5, 15, 6, 0, 0, time.Local),
		"You've hit your usage limit. Try again at Aug 12th, 2026 12:30 AM.":               time.Date(2026, 8, 12, 0, 31, 0, 0, time.Local),
		"You've hit your usage limit. Try again later.":                                    {},
		"You've hit your usage limit. Try again at Foo 12th, 2026 12:30 AM.":               {},
	} {
		err := cliRateLimitError(KindQuota, msg, now)
		if !err.ResetAt.Equal(want) {
			t.Errorf("%q: reset at %v, want %v", msg, err.ResetAt, want)
		}
	}
	// The wording Qwen uses for its quota.
	err := cliRateLimitError(KindQuota, "Your quota has been exhausted. The quota will reset at 08-05 22:23:00 UTC.", now)
	if want := time.Date(2026, 8, 5, 22, 23, 0, 0, time.UTC); !err.ResetAt.Equal(want) {
		t.Errorf("qwen reset at %v, want %v", err.ResetAt, want)
	}
}

func TestCLIsAcceptLongPrompts(t *testing.T) {
	long := strings.Repeat("p", 200<<10)
	dir := t.TempDir()
	t.Setenv("OUT", dir)
	t.Setenv("TMPDIR", dir)
	script := `cat >"$OUT/stdin"
[ -n "$QWEN_SYSTEM_MD" ] && cp "$QWEN_SYSTEM_MD" "$OUT/system"
printf '%s\n' ` + "'" + cliResultLine + "'" + ` '{"type":"item.completed","item":{"id":"1","type":"agent_message","text":"ok"}}' '{"type":"turn.completed"}'`
	read := func(name string) string {
		data, _ := os.ReadFile(filepath.Join(dir, name))
		return string(data)
	}
	for name, d := range scriptedCLIs(script) {
		t.Run(name, func(t *testing.T) {
			evts := streamEvents(t, d, LLMRequest{Intent: "TASK", SystemPrompt: long})
			if last := evts[len(evts)-1]; last.Type != "done" {
				t.Fatalf("last event = %s %v", last.Type, last.Err)
			}
			if !strings.HasSuffix(read("stdin"), "TASK") {
				t.Error("the task did not arrive on stdin")
			}
			switch name {
			case "codex", "cursor":
				if !strings.Contains(read("stdin"), long) {
					t.Error("the system prompt did not arrive on stdin")
				}
			case "qwen":
				if read("system") != long {
					t.Error("the system prompt did not arrive in the file")
				}
			}
			if left, _ := filepath.Glob(filepath.Join(dir, "rnix-*")); len(left) > 0 {
				t.Errorf("temporary files left: %v", left)
			}
		})
	}
}

func TestCursorShortPromptStaysAnArgument(t *testing.T) {
	args := NewCursorCliDriver().buildArgs(LLMRequest{Intent: "TASK"}, "json")
	if args[len(args)-1] != "TASK" {
		t.Errorf("args = %q", args)
	}
}

func TestClaudeMissingBinaryLeavesNoTempFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir)
	d := NewClaudeCliDriver()
	req := LLMRequest{Intent: "x", SystemPrompt: "secret"}
	if _, err := d.Stream(context.Background(), req); err == nil {
		t.Error("Stream found a CLI")
	}
	if _, err := d.Call(context.Background(), req); err == nil {
		t.Error("Call found a CLI")
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "rnix-*")); len(left) > 0 {
		t.Errorf("temporary files left: %v", left)
	}
}

// A CLI that goes on writing after its result must neither block on a full pipe
// nor hold up the process.
func TestCLIStoppedAfterResult(t *testing.T) {
	defer func(d time.Duration) { cliExitGrace = d }(cliExitGrace)
	cliExitGrace = 300 * time.Millisecond
	for _, tail := range []string{
		"sleep 60",
		"i=0; while [ $i -lt 5000 ]; do echo '{\"type\":\"system\",\"subtype\":\"late\"}'; i=$((i+1)); done",
	} {
		drivers := scriptedCLIs(echoLines(cliResultLine) + tail)
		delete(drivers, "codex") // ends with the process, not with a result line
		for name, d := range drivers {
			start := time.Now()
			evts := streamEvents(t, d, LLMRequest{Intent: "x"})
			if last := evts[len(evts)-1]; last.Type != "done" || last.Content != "ok" {
				t.Errorf("%s: last event = %+v", name, last)
			}
			if took := time.Since(start); took > 10*time.Second {
				t.Errorf("%s: took %v", name, took)
			}
		}
	}
}

func TestQwenMaxTurns(t *testing.T) {
	d := scriptedCLIs(`cat >/dev/null; echo "Reached max session turns for this session. Increase the number of turns by specifying maxSessionTurns in settings.json." >&2; exit 53`)["qwen"]
	evts := streamEvents(t, d, LLMRequest{Intent: "x", MaxTurns: 3})
	if err := evts[len(evts)-1].Err; !errors.Is(err, ErrMaxTurns) {
		t.Errorf("stream error = %v", err)
	}
	if _, err := d.Call(context.Background(), LLMRequest{Intent: "x", MaxTurns: 3}); !errors.Is(err, ErrMaxTurns) {
		t.Errorf("call error = %v", err)
	}
}

func TestCodexRunsOutsideGitRepositories(t *testing.T) {
	for _, extra := range [][]string{nil, {"--skip-git-repo-check"}} {
		args := NewCodexCliDriver(CodexWithExtraArgs(extra)).buildArgs(LLMRequest{Intent: "x"}, true)
		if n := len(slices.DeleteFunc(slices.Clone(args), func(a string) bool { return a != "--skip-git-repo-check" })); n != 1 {
			t.Errorf("extra %q: args = %q", extra, args)
		}
	}
}

func TestCodexItemsBecomeToolCalls(t *testing.T) {
	d := scriptedCLIs(echoLines(
		`{"type":"item.completed","item":{"id":"i1","type":"file_change","changes":[{"path":"a.go","kind":"update"},{"path":"b.go","kind":"add"}],"status":"completed"}}`,
		`{"type":"item.started","item":{"id":"i2","type":"mcp_tool_call","server":"db","tool":"query","arguments":{"sql":"select 1"},"status":"in_progress"}}`,
		`{"type":"item.completed","item":{"id":"i2","type":"mcp_tool_call","server":"db","tool":"query","arguments":{"sql":"select 1"},"result":{"content":[{"type":"text","text":"1 row"}],"structured_content":null},"error":null,"status":"completed"}}`,
		`{"type":"item.completed","item":{"id":"i3","type":"mcp_tool_call","server":"db","tool":"drop","arguments":null,"result":null,"error":{"message":"denied"},"status":"failed"}}`,
		`{"type":"item.started","item":{"id":"i4","type":"web_search","query":"","action":{"type":"other"}}}`,
		`{"type":"item.completed","item":{"id":"i4","type":"web_search","query":"go 1.26","action":{"type":"search","query":"go 1.26"}}}`,
		`{"type":"item.started","item":{"id":"i5","type":"todo_list","items":[{"text":"a","completed":false}]}}`,
		`{"type":"item.updated","item":{"id":"i5","type":"todo_list","items":[{"text":"a","completed":true}]}}`,
		`{"type":"item.completed","item":{"id":"i5","type":"todo_list","items":[{"text":"a","completed":true}]}}`,
		`{"type":"item.completed","item":{"id":"i6","type":"agent_message","text":"ok"}}`,
		`{"type":"turn.completed"}`))["codex"]
	var got []string
	pending := map[string]bool{}
	for _, evt := range streamEvents(t, d, LLMRequest{Intent: "x"}) {
		if evt.Type != "tool_call" {
			continue
		}
		id := evt.Data["call_id"].(string)
		if evt.Content == "started" {
			pending[id] = true
			continue
		}
		if !pending[id] {
			t.Errorf("%s completed without a start", id)
		}
		delete(pending, id)
		got = append(got, strings.TrimSpace(evt.Data["tool"].(string)+" "+evt.Data["args"].(string)+" "+evt.Data["result"].(string)))
	}
	want := []string{
		`file_change {"changes":[{"path":"a.go","kind":"update"},{"path":"b.go","kind":"add"}],"file_path":"a.go"} completed`,
		`mcp__db__query {"sql":"select 1"} 1 row`,
		`mcp__db__drop {} error: denied`,
		`web_search {"action":{"type":"search","query":"go 1.26"},"query":"go 1.26"}`,
		`todo_list {"items":[{"text":"a","completed":false}]}`,
		`todo_list {"items":[{"text":"a","completed":true}]}`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("tool calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if len(pending) > 0 {
		t.Errorf("never completed: %v", pending)
	}
}

func TestCursorToolCallsCarryTheirID(t *testing.T) {
	d := scriptedCLIs(echoLines(
		`{"type":"tool_call","subtype":"started","call_id":"a","tool_call":{"shellToolCall":{"args":{"command":"ls"}}}}`,
		`{"type":"tool_call","subtype":"completed","call_id":"b"}`,
		cliResultLine))["cursor"]
	evts := streamEvents(t, d, LLMRequest{Intent: "x"})
	if evts[0].Data["call_id"] != "a" || evts[0].Data["command"] != "ls" || evts[1].Data["call_id"] != "b" {
		t.Errorf("events = %+v", evts[:2])
	}
}

func TestLLMFileReportsStreamEnd(t *testing.T) {
	for want, script := range map[string]string{
		"done":  echoLines(cliResultLine),
		"error": "cat >/dev/null; exit 1",
	} {
		f := openLLMFile(t, scriptedCLIs(script)["qwen"], ModeStream)
		var ends []string
		f.SetStreamHandler(func(evt map[string]any) {
			if typ, _ := evt["type"].(string); typ == "done" || typ == "error" {
				ends = append(ends, typ)
			}
		})
		err := f.Write(t.Context(), []byte(`{"intent":"x"}`))
		if (err == nil) != (want == "done") || !slices.Equal(ends, []string{want}) {
			t.Errorf("ends = %q, err = %v; want %q", ends, err, want)
		}
	}
}
