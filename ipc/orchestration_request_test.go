package ipc

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rnixai/rnix/agents"
	intentdriver "github.com/rnixai/rnix/drivers/intent"
	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/skills"
)

func writeSkill(t *testing.T, root, name string) {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := "---\nname: " + name + "\ndescription: d\nallowed-tools: Bash\n---\nBODY-" + name + "\n"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestWithSkills(t *testing.T) {
	root := t.TempDir()
	writeSkill(t, root, "extra")
	own := &skills.SkillInfo{Manifest: skills.SkillManifest{Name: "own", AllowedToolsRaw: "Read"}}
	agent := &agents.AgentInfo{Manifest: agents.AgentManifest{Name: "a", Skills: []string{"own"}}, Skills: []*skills.SkillInfo{own}}

	got, err := withSkills(agent, []string{"own", "extra"}, []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.SystemPrompt(), "BODY-extra") || len(got.Skills) != 2 {
		t.Errorf("skills = %v", got.Manifest.Skills)
	}
	if tools := got.AllowedTools(); !slices.Equal(tools, []string{"Read"}) {
		t.Errorf("allowed tools = %v, want those of the agent", tools)
	}
	if len(agent.Skills) != 1 || len(agent.Manifest.Skills) != 1 {
		t.Error("the loaded agent was modified")
	}

	// An unrestricted agent stays unrestricted.
	if got, err = withSkills(nil, []string{"extra"}, []string{root}); err != nil || len(got.AllowedTools()) != 0 {
		t.Errorf("allowed tools = %v, err %v", got.AllowedTools(), err)
	}
	if _, err := withSkills(nil, []string{"missing"}, []string{root}); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Errorf("err = %v, want it to name the missing skill", err)
	}
}

type recordingIntentManager struct {
	intentManager
	ctx context.Context
}

func (m *recordingIntentManager) ApplyIncrementalIntent(ctx context.Context, id, _, _, _ string) (string, []byte, error) {
	m.ctx = ctx
	return id, []byte("{}"), nil
}

// The LLM call of an update has to use the providers and keys of the project.
func TestApplyIncrementalIntent_UsesProject(t *testing.T) {
	project := t.TempDir()
	if err := os.Mkdir(filepath.Join(project, ".rnix"), 0o755); err != nil {
		t.Fatal(err)
	}
	mgr := &recordingIntentManager{}
	s := &Server{intentMgr: mgr, globalConfig: &config.GlobalConfig{}}
	payload, _ := json.Marshal(ApplyIncrementalIntentRequest{IntentID: "i", Intent: "x", ProjectDir: project})
	client, server := net.Pipe()
	defer client.Close()
	go func() { defer server.Close(); s.handleApplyIncrementalIntent(server, payload) }()
	var resp Response
	if err := json.NewDecoder(client).Decode(&resp); err != nil || !resp.OK {
		t.Fatalf("resp = %+v, err %v", resp, err)
	}
	cfg, _ := intentdriver.ProjectConfigFromContext(mgr.ctx).(*config.ProjectConfig)
	if cfg == nil || cfg.ProjectDir != project {
		t.Errorf("project config = %+v", cfg)
	}
}
