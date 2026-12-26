package llm

import (
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// cliReportedError turns a failure message printed by a CLI into a classified
// error. The message stays in the text: classification matches on wording and
// can be wrong, so the reader must still see what the CLI said.
func cliReportedError(provider, msg string) *LLMError {
	msg = stderrTail(msg, stderrTailMax)
	code, sentinel := classifyCliError(msg)
	if sentinel == nil {
		return NewLLMError(provider, 0, errors.New(msg))
	}
	if kind, limited := RateLimitKindOf(sentinel); limited {
		return NewLLMError(provider, code, cliRateLimitError(kind, msg, time.Now()))
	}
	return NewLLMError(provider, code, fmt.Errorf("%s: %w", msg, sentinel))
}

// cliRateLimitError keeps the reset time named in msg, if there is one, so the
// kernel can wake a suspended process by itself.
func cliRateLimitError(kind RateLimitKind, msg string, now time.Time) *RateLimitError {
	if retryAfter, resetAt, _, ok := resolveRateLimitWait(nil, msg, now); ok {
		return NewRateLimitErrorWithWait(kind, msg, retryAfter, resetAt, "cli_message")
	}
	if resetAt, ok := parseCodexReset(msg, now); ok {
		return NewRateLimitErrorWithWait(kind, msg, 0, resetAt, "cli_message")
	}
	return NewRateLimitError(kind, msg)
}

// codexResetRe matches the two shapes codex prints (codex-rs protocol/src/
// error.rs, format_retry_timestamp): "try again at 3:05 PM" for a reset on the
// same day and "try again at Aug 5th, 2026 3:05 PM" otherwise.
var codexResetRe = regexp.MustCompile(`(?i)try again at (?:([a-z]{3}) (\d{1,2})(?:st|nd|rd|th), (\d{4}) )?(\d{1,2}:\d{2} [ap]m)\b`)

// parseCodexReset reads the reset time from a codex usage-limit message. Codex
// runs on this machine and prints local time. The seconds are cut off, so one
// minute is added; waking up early would only hit the limit again.
func parseCodexReset(msg string, now time.Time) (time.Time, bool) {
	m := codexResetRe.FindStringSubmatch(msg)
	if m == nil {
		return time.Time{}, false
	}
	now = now.In(time.Local)
	date := now.Format("Jan 2 2006")
	if m[1] != "" {
		day, _ := strconv.Atoi(m[2])
		date = fmt.Sprintf("%s %d %s", m[1], day, m[3])
	}
	at, err := time.ParseInLocation("Jan 2 2006 3:04 PM", date+" "+strings.ToUpper(m[4]), time.Local)
	if err != nil {
		return time.Time{}, false
	}
	return at.Add(time.Minute), true
}

// cliStderrNoise are lines the CLIs print on every run. They say nothing about
// a failure but come first, which is where the exit reason is taken from.
var cliStderrNoise = []string{
	"Reading additional input from stdin...",
	"Reading prompt from stdin...",
	"WARNING: proceeding, even though we could not ",
}

// cliErrorText returns stderr without the lines in cliStderrNoise.
func cliErrorText(stderr string) string {
	var kept []string
	for line := range strings.Lines(stderr) {
		if !startsWithAny(strings.TrimSpace(line), cliStderrNoise) {
			kept = append(kept, line)
		}
	}
	return strings.TrimSpace(strings.Join(kept, ""))
}

func startsWithAny(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// cliExitGrace is how long a CLI may go on running after it has delivered its
// result. Real sessions took up to 19 s. A variable so tests can shorten it.
var cliExitGrace = 30 * time.Second

// waitAfterResult waits for a CLI that has already delivered its result. It
// keeps reading stdout, so the CLI cannot block on a full pipe, and stops the
// CLI once cliExitGrace is over.
func waitAfterResult(cmd *exec.Cmd, stdout io.Reader, cancel func()) {
	timer := time.AfterFunc(cliExitGrace, cancel)
	defer timer.Stop()
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		_, _ = io.Copy(io.Discard, stdout)
	}()
	// Wait closes the pipe once the CLI has exited, which ends the copy even if
	// a program started by the agent still holds the other end.
	_ = cmd.Wait()
	<-drained
}
