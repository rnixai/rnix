//go:build linux

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

type scriptedRequest struct {
	Model    string `json:"model"`
	Messages []struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	} `json:"messages"`
	Tools []struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	} `json:"tools"`
}

func (r scriptedRequest) toolNames() []string {
	var names []string
	for _, t := range r.Tools {
		names = append(names, t.Function.Name)
	}
	return names
}

func (r scriptedRequest) toolResults() []string {
	var out []string
	for _, m := range r.Messages {
		if m.Role == "tool" {
			out = append(out, fmt.Sprint(m.Content))
		}
	}
	return out
}

func (r scriptedRequest) contains(s string) bool {
	return slices.ContainsFunc(r.Messages, func(m struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	}) bool {
		return m.Role != "system" && strings.Contains(fmt.Sprint(m.Content), s)
	})
}

// useScript makes answer reply to every LLM request: with a call of tool, or
// with text when tool is empty. It returns the requests received so far.
func (e *daemonEnv) useScript(answer func(scriptedRequest) (tool, text string)) func() []scriptedRequest {
	e.t.Helper()
	var mu sync.Mutex
	var seen []scriptedRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			return
		}
		var body bytes.Buffer
		_, _ = body.ReadFrom(r.Body)
		var req scriptedRequest
		_ = json.Unmarshal(body.Bytes(), &req)
		mu.Lock()
		seen = append(seen, req)
		n := len(seen)
		mu.Unlock()

		tool, text := answer(req)
		message, finish := map[string]any{"role": "assistant", "content": text}, "stop"
		if tool != "" {
			message, finish = map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
				"index": 0, "id": fmt.Sprintf("call_%d", n), "type": "function",
				"function": map[string]any{"name": tool, "arguments": text},
			}}}, "tool_calls"
		}
		usage := map[string]any{"prompt_tokens": 10, "completion_tokens": 2, "total_tokens": 12}
		reply := func(key string, reason any) string {
			data, _ := json.Marshal(map[string]any{"id": "1", "model": "m", "object": "chat.completion", "usage": usage,
				"choices": []any{map[string]any{"index": 0, key: message, "finish_reason": reason}}})
			return string(data)
		}
		if bytes.Contains(body.Bytes(), []byte(`"stream":true`)) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", reply("delta", finish))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, reply("message", finish))
	}))
	e.t.Cleanup(srv.Close)
	providers := fmt.Sprintf("default_provider: fake\nproviders:\n  - name: fake\n    driver: openai\n    base_url: %s/v1\n    default_model: m\n", srv.URL)
	if err := os.WriteFile(filepath.Join(filepath.Dir(e.project), "cfg/rnix/providers.yaml"), []byte(providers), 0o600); err != nil {
		e.t.Fatal(err)
	}
	return func() []scriptedRequest {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(seen)
	}
}

// Outside a project, agents work in the directory of the command, not in the one
// the daemon was started from, and the directory does not become a project.
func TestSpawn_WorksInCallersDirectory(t *testing.T) {
	composeFile := "version: \"1.0\"\nintent: test\nagents:\n  only:\n    intent: where-am-i\n"
	for name, args := range map[string][]string{
		"spawn":    {"-i", "where-am-i"},
		"pipeline": {"-i", `spawn "where-am-i" | spawn "where-am-i"`},
		"compose":  {"compose", "up", "-f", "c.yaml"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newDaemonEnv(t)
			requests := e.useScript(func(r scriptedRequest) (string, string) {
				if len(r.toolResults()) == 0 {
					return "Bash", `{"command":"pwd"}`
				}
				return "", "all done"
			})
			e.mustRun("daemon", "start") // in e.project
			dir := filepath.Join(filepath.Dir(e.project), "elsewhere")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "c.yaml"), []byte(composeFile), 0o600); err != nil {
				t.Fatal(err)
			}
			e.project = dir
			e.mustRun(args...)

			var results []string
			for _, r := range requests() {
				results = append(results, r.toolResults()...)
			}
			if len(results) == 0 {
				t.Fatal("no tool ran")
			}
			for _, got := range results {
				if strings.TrimSpace(got) != dir {
					t.Errorf("Bash ran in %q, want %q", got, dir)
				}
			}
			if _, err := os.Stat(filepath.Join(dir, ".rnix")); err == nil {
				t.Error("the directory was turned into a project")
			}
		})
	}
}

// An agent that may only read cannot get more through a subtask.
func TestIntentExecute_SubtaskKeepsCallersLimits(t *testing.T) {
	e := newDaemonEnv(t)
	agent := filepath.Join(e.project, ".rnix/agents/reader")
	if err := os.MkdirAll(agent, 0o755); err != nil {
		t.Fatal(err)
	}
	for file, content := range map[string]string{
		"agent.yaml":      "name: reader\ndescription: d\ntools: [Read, IntentDecompose, IntentConfirm, IntentExecute]\n",
		"instructions.md": "Read only.",
	} {
		if err := os.WriteFile(filepath.Join(agent, file), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	steps := []string{"IntentDecompose", `{"intent":"parent-task"}`, "IntentConfirm", `{"intent_id":"intent-1"}`, "IntentExecute", `{"intent_id":"intent-1"}`}
	requests := e.useScript(func(r scriptedRequest) (string, string) {
		switch {
		case len(r.Tools) == 0: // the decomposer
			return "", `[{"id":"a","intent":"child-task","depends_on":[]}]`
		case slices.Contains(r.toolNames(), "IntentExecute"):
			if n := 2 * len(r.toolResults()); n < len(steps) {
				return steps[n], steps[n+1]
			}
		case len(r.toolResults()) == 0: // the subtask
			return "Write", `{"path":"by-write","content":"x"}`
		case len(r.toolResults()) == 1:
			return "Bash", `{"command":"touch by-bash"}`
		case len(r.toolResults()) == 2:
			return "Read", `{"path":"readable"}`
		}
		return "", "all done"
	})
	if err := os.WriteFile(filepath.Join(e.project, "readable"), []byte("some content"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := e.mustRun("-i", "parent-task", "--agent", "reader")

	var results []string
	for _, r := range requests() {
		if r.contains("child-task") && !slices.Contains(r.toolNames(), "IntentExecute") {
			results = r.toolResults()
		}
	}
	if len(results) != 3 {
		t.Fatalf("the subtask got %d tool results, want 3: %q\n%s", len(results), results, out)
	}
	if !strings.Contains(results[2], "some content") {
		t.Errorf("the subtask lost Read: %q", results[2])
	}
	for _, name := range []string{"by-write", "by-bash"} {
		if _, err := os.Stat(filepath.Join(e.project, name)); err == nil {
			t.Errorf("the subtask of a read-only agent created %s", name)
		}
	}
}
