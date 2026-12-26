package ipc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rnixai/rnix/agents"
	"github.com/rnixai/rnix/drivers/llm"
	"github.com/rnixai/rnix/drivers/mcp"
	"github.com/rnixai/rnix/internal/config"
)

// Drivers report a timeout as llm.ErrTimeout, not as context.DeadlineExceeded.
func TestChatCompletions_LLMTimeout_504(t *testing.T) {
	timeout := &llm.LLMError{Err: llm.ErrTimeout}
	reg := llm.NewDriverRegistry()
	_ = reg.Register("slow", &configurableDriver{
		info:   llm.DriverInfo{Name: "slow", Provider: "slow", DefaultModel: "model", DriverType: "test"},
		callFn: func(context.Context, llm.LLMRequest) (*llm.LLMResponse, error) { return nil, timeout },
	})
	servers := map[string]*OpenAIServer{
		"false": NewOpenAIServer(reg, "127.0.0.1:8080"),
		"true": newStreamingTestServer(t, func(context.Context, llm.LLMRequest) (<-chan llm.StreamEvent, error) {
			return nil, timeout
		}),
	}
	models := map[string]string{"false": "slow", "true": "ollama"}
	for stream, srv := range servers {
		body := `{"model":"` + models[stream] + `","stream":` + stream + `,"messages":[{"role":"user","content":"hello"}]}`
		w := httptest.NewRecorder()
		srv.handleChatCompletions(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
		if w.Code != http.StatusGatewayTimeout {
			t.Errorf("stream=%s: status %d, want 504: %s", stream, w.Code, w.Body)
		}
	}
}

func TestMCPReload_AppliesToNewAgents(t *testing.T) {
	setGlobalMCPConfig(t, "servers:\n  fresh:\n    command: new\n")
	_, kern, _, _ := setupResumeIPCTest(t)
	old := &mcp.MCPGlobalConfig{Servers: map[string]mcp.MCPServerConfig{"fresh": {Command: "old"}}}

	globalDir, projectDir := t.TempDir(), t.TempDir()
	agentsDir := filepath.Join(globalDir, "agents")
	for dir, files := range map[string]map[string]string{
		filepath.Join(agentsDir, "a"):      {"agent.yaml": "name: a\nmcp: [fresh]\n", "instructions.md": "x"},
		filepath.Join(projectDir, ".rnix"): {},
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, content := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	srv := NewServer(kern, nil, "", "", "")
	srv.SetGlobalConfig(&config.GlobalConfig{Dir: globalDir, AgentsDir: agentsDir, MCP: old})
	global := agents.NewAgentLoader([]string{agentsDir}, nil, old)
	global.SetReloadedMCP(kern.ReloadedMCPConfig)

	check := func(when, want string) {
		t.Helper()
		_, project, err := srv.resolveProjectContext(projectDir, "")
		if err != nil {
			t.Fatal(err)
		}
		for name, load := range map[string]AgentLoaderFunc{"project": project, "global": global.Load} {
			info, err := load("a")
			switch {
			case want == "":
				if err == nil {
					t.Errorf("%s, %s loader: a removed server is still used", when, name)
				}
			case err != nil:
				t.Errorf("%s, %s loader: %v", when, name, err)
			case info.MCPConfigs[0].Command != want:
				t.Errorf("%s, %s loader: command %q, want %q", when, name, info.MCPConfigs[0].Command, want)
			}
		}
	}
	reload := func() error { _, _, err := kern.ReloadMCPRegistry(); return err }

	check("before the reload", "old")
	if err := reload(); err != nil {
		t.Fatal(err)
	}
	check("after the reload", "new")

	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "rnix", "mcp.yaml")
	if err := os.WriteFile(path, []byte("servers: ["), 0o644); err != nil {
		t.Fatal(err)
	}
	if reload() == nil {
		t.Error("a broken mcp.yaml was accepted")
	}
	check("after a failed reload", "new")

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := reload(); err != nil {
		t.Fatal(err)
	}
	check("after mcp.yaml was removed", "")
}
