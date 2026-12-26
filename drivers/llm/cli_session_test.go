package llm

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/rnixai/rnix/vfs"
)

func sessionReq(fork bool) LLMRequest {
	return LLMRequest{Intent: "NEXT", SystemPrompt: "SYS", ProjectDir: "/p",
		Session: &vfs.CLISession{ID: "sid", Fork: fork, InputTokens: 10, OutputTokens: 4, CachedInputTokens: 3, CostUSD: 0.5}}
}

func TestCLISession_Arguments(t *testing.T) {
	req := sessionReq(true)
	claude, _, err := NewClaudeCliDriver(WithCommandBuilder(func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "true")
	})).buildArgs(req, "stream-json")
	if err != nil {
		t.Fatal(err)
	}
	codex := NewCodexCliDriver()
	codex.extraArgs = []string{"--skip-git-repo-check"}
	for name, c := range map[string]struct {
		got  []string
		want string
	}{
		"claude":       {claude, "--resume sid --fork-session"},
		"codex fork":   {codex.buildArgs(req, true), "--skip-git-repo-check fork sid -"},
		"codex resume": {codex.buildArgs(sessionReq(false), true), "--skip-git-repo-check resume sid -"},
		"cursor":       {NewCursorCliDriver().buildArgs(req, "stream-json"), "--resume sid NEXT"},
		"qwen":         {NewQwenCliDriver().buildArgs(req, "stream-json"), "--resume sid"},
	} {
		if !strings.Contains(strings.Join(c.got, " ")+" ", c.want+" ") {
			t.Errorf("%s: %q lacks %q", name, c.got, c.want)
		}
	}
	if got := NewClaudeCliDriver().buildPrompt(req); got != "NEXT" {
		t.Errorf("claude prompt = %q", got)
	}
	if got := codex.buildPrompt(req); got != "NEXT" {
		t.Errorf("codex prompt = %q", got)
	}
}

func sessionDrivers(script string) map[string]LLMDriver {
	drivers := cliStreamDrivers(script, 10*time.Second)
	codex := NewCodexCliDriver()
	codex.cmdBuilder = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "sh", "-c", script)
	}
	drivers["codex"] = codex
	return drivers
}

func runSession(t *testing.T, d LLMDriver, session *vfs.CLISession) (LLMResponse, error) {
	t.Helper()
	f := &LLMFile{driver: d}
	b, _ := json.Marshal(LLMRequest{Intent: "x", Session: session})
	if err := f.Write(context.Background(), b); err != nil {
		return LLMResponse{}, err
	}
	var r LLMResponse
	return r, json.Unmarshal(f.response, &r)
}

// codex counts a continued thread from its creation.
func TestCLISession_CodexUsageIsPerRun(t *testing.T) {
	script := `echo '{"type":"thread.started","thread_id":"sid"}'
echo '{"type":"item.completed","item":{"type":"agent_message","text":"a"}}'
echo '{"type":"turn.completed","usage":{"input_tokens":15,"cached_input_tokens":5,"output_tokens":6}}'`
	d := sessionDrivers(script)["codex"]
	r, err := runSession(t, d, sessionReq(false).Session)
	if err != nil || r.InputTokens != 5 || r.OutputTokens != 2 || r.CachedInputTokens != 2 || r.TokensUsed != 7 {
		t.Errorf("response = %+v (%v), want 5/2/2", r, err)
	}
	if r, err = runSession(t, d, nil); err != nil || r.TokensUsed != 21 {
		t.Errorf("new thread: %+v (%v), want 21 tokens", r, err)
	}
}

func TestCLISession_Unavailable(t *testing.T) {
	inits := map[string]string{
		"claude": `{"type":"system","subtype":"init","session_id":"sid"}`, "codex": `{"type":"thread.started","thread_id":"sid"}`,
		"cursor": `{"type":"system","subtype":"init","session_id":"sid"}`, "qwen": `{"type":"system","subtype":"init","session_id":"sid"}`,
	}
	for name, init := range inits {
		run := func(script string, s *vfs.CLISession) error {
			_, err := runSession(t, sessionDrivers(script)[name], s)
			return err
		}
		s := sessionReq(false).Session
		if err := run("echo 'no such conversation' >&2; exit 1", s); !errors.Is(err, ErrSessionUnavailable) || !strings.Contains(err.Error(), "no such conversation") {
			t.Errorf("%s: unknown session: %v", name, err)
		}
		if err := run("echo 'no such conversation' >&2; exit 1", nil); errors.Is(err, ErrSessionUnavailable) {
			t.Errorf("%s: no session was requested: %v", name, err)
		}
		if err := run("echo '"+init+"'; echo boom >&2; exit 1", s); err == nil || errors.Is(err, ErrSessionUnavailable) {
			t.Errorf("%s: failed after opening: %v", name, err)
		}
	}
	for _, known := range []error{ErrAuth, ErrTimeout, ErrRateLimit, ErrContextLength} {
		if errors.Is(sessionError(&vfs.CLISession{}, false, NewLLMError("x", 0, known)), ErrSessionUnavailable) {
			t.Errorf("%v was taken for a missing session", known)
		}
	}
	if !SupportsSessionFork(DriverClaudeCLI) || !SupportsSessionFork(DriverCodexCLI) || SupportsSessionFork(DriverCursorCLI) {
		t.Error("wrong fork support")
	}
}
