package memory

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// writeGrowingSteps writes n steps the way the kernel does: each repeats every
// message so far.
func writeGrowingSteps(t *testing.T, n int, result string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "steps.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	messages := []map[string]any{{"role": "user", "content": "THE-TASK"}}
	for i := range n {
		line, err := json.Marshal(map[string]any{
			"step": i + 1, "action": "tool_call", "messages": messages,
			"raw_response": fmt.Sprintf("response %d", i+1),
		})
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(f, "%s\n", line)
		messages = append(messages, map[string]any{"role": "tool", "content": fmt.Sprintf("result %d %s", i+1, result)})
	}
	return path
}

func TestExtractionPrompt_IsBounded(t *testing.T) {
	// 7-byte unit with multi-byte characters, so cuts land inside characters.
	path := writeGrowingSteps(t, 120, strings.Repeat("\xe8\xae\xb0\xe5\xbf\x86x", 1500))
	prompt, err := buildExtractionPrompt(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(prompt) > transcriptMaxBytes+200 {
		t.Errorf("prompt has %d bytes, want at most about %d", len(prompt), transcriptMaxBytes)
	}
	if !utf8.ValidString(prompt) {
		t.Error("prompt was cut inside a character")
	}
	for _, want := range []string{"THE-TASK", "result 119 ", "response 120"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
}

func TestExtractionPrompt_ShortConversationIsComplete(t *testing.T) {
	prompt, err := buildExtractionPrompt(writeGrowingSteps(t, 4, "ok"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"THE-TASK", "result 1 ok", "result 3 ok", "response 4"} {
		if n := strings.Count(prompt, want); n != 1 {
			t.Errorf("%q occurs %d times, want once: %s", want, n, prompt)
		}
	}
}

func TestCountToolCalls_StopsAtLimit(t *testing.T) {
	path := writeGrowingSteps(t, 9, "x")
	if n := countToolCalls(path, 5); n != 5 {
		t.Errorf("count = %d, want to stop at 5", n)
	}
	if n := countToolCalls(path, 100); n != 9 {
		t.Errorf("count = %d, want all 9", n)
	}
}

func TestParseMemorySection(t *testing.T) {
	cfg, err := ParseMemorySection(map[string]any{
		"writeback": map[string]any{"enabled": false, "model": "small"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := DefaultMemoryConfig()
	want.Writeback.Enabled = false
	want.Writeback.Model = "small"
	if cfg != want {
		t.Errorf("got  %+v\nwant %+v", cfg, want)
	}

	cfg, err = ParseMemorySection(map[string]any{"writeback": "off"})
	if err == nil {
		t.Error("a section of the wrong type was accepted")
	}
	if cfg != DefaultMemoryConfig() {
		t.Errorf("defaults changed by an unusable section: %+v", cfg)
	}
}
