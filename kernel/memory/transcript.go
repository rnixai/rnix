package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/rnixai/rnix/internal/jsonl"
)

// Limits on the conversation sent for knowledge extraction, in bytes. The whole
// transcript is at most about 16k tokens, whatever the length of the run.
const (
	transcriptMaxBytes  = 64 * 1024
	transcriptHeadBytes = 8 * 1024 // kept from the start: the task itself
	transcriptItemBytes = 4 * 1024 // per message or tool result
)

// transcriptMessage is the part of a recorded message extraction needs.
type transcriptMessage struct {
	Role      string `json:"role"`
	Content   string `json:"content"`
	ToolCalls []struct {
		Name  string         `json:"name"`
		Input map[string]any `json:"input"`
	} `json:"tool_calls"`
}

// readTranscript renders the conversation of a finished process from its
// steps.jsonl. Every step repeats all messages so far, so the last one that has
// any is the whole conversation; its own response comes after them. Steps
// without messages (written by CLI providers) contribute their summaries.
func readTranscript(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	type stepLine struct {
		Step        int             `json:"step"`
		Action      string          `json:"action"`
		Summary     string          `json:"summary"`
		Messages    json.RawMessage `json:"messages"`
		RawResponse string          `json:"raw_response"`
		ToolResult  string          `json:"tool_result"`
	}
	var last stepLine // the last step with messages
	var after []string
	err = jsonl.Scan(f, path, func(line []byte) error {
		var s stepLine
		if json.Unmarshal(line, &s) != nil {
			return nil // a torn line loses one step, not the transcript
		}
		if len(s.Messages) > 2 && s.Messages[0] == '[' {
			last = s
			after = after[:0]
			return nil
		}
		after = append(after, clip(fmt.Sprintf("[step %d] %s: %s %s", s.Step, s.Action, s.Summary, s.ToolResult), transcriptItemBytes))
		return nil
	})
	if err != nil {
		return "", err
	}

	var parts []string
	if last.Messages != nil {
		var messages []transcriptMessage
		if err := json.Unmarshal(last.Messages, &messages); err != nil {
			return "", fmt.Errorf("messages of step %d: %w", last.Step, err)
		}
		for _, m := range messages {
			if m.Content != "" {
				parts = append(parts, fmt.Sprintf("[%s] %s", m.Role, clip(m.Content, transcriptItemBytes)))
			}
			for _, tc := range m.ToolCalls {
				input, _ := json.Marshal(tc.Input)
				parts = append(parts, fmt.Sprintf("[%s calls %s] %s", m.Role, tc.Name, clip(string(input), transcriptItemBytes)))
			}
		}
		if last.RawResponse != "" {
			parts = append(parts, "[assistant] "+clip(last.RawResponse, transcriptItemBytes))
		}
	}
	return clipMiddle(strings.Join(append(parts, after...), "\n\n"), transcriptHeadBytes, transcriptMaxBytes), nil
}

// clip shortens s to about limit bytes at a character boundary.
func clip(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return s[:runeStart(s, limit)] + " [...]"
}

// clipMiddle shortens s to about limit bytes, keeping head bytes from the start
// and the rest from the end.
func clipMiddle(s string, head, limit int) string {
	if len(s) <= limit {
		return s
	}
	return s[:runeStart(s, head)] + "\n\n[... middle of the conversation omitted ...]\n\n" +
		s[runeStart(s, len(s)-(limit-head)):]
}

// runeStart moves i back to the start of the character it points into.
func runeStart(s string, i int) int {
	for i > 0 && i < len(s) && !utf8.RuneStart(s[i]) {
		i--
	}
	return i
}

// errEnough stops a scan that has seen what it needs.
var errEnough = errors.New("enough")
