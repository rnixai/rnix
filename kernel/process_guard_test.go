package kernel

import (
	gocontext "context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rnixai/rnix/agents"
	rnixctx "github.com/rnixai/rnix/context"
	"github.com/rnixai/rnix/skills"
	"github.com/rnixai/rnix/vfs"
)

func agentWithTools(tools ...string) *agents.AgentInfo {
	a := testAgentInfo()
	a.Skills = nil
	a.Manifest.Tools = tools
	return a
}

// An allow-list that resolves to nothing must refuse to start, not run unrestricted.
func TestSpawn_UnresolvableToolListIsRejected(t *testing.T) {
	k := newNormalizeKernel(t)
	if _, err := k.Spawn("x", agentWithTools("Bash(git:*)", "Raed"), SpawnOpts{SkipReasonLoop: true}); err == nil {
		t.Error("agent whose tools are all unknown must not spawn")
	}
	a := agentWithTools()
	a.Skills = []*skills.SkillInfo{{Manifest: skills.SkillManifest{Name: "s", AllowedToolsRaw: "Nope"}}}
	if _, err := k.Spawn("x", a, SpawnOpts{SkipReasonLoop: true}); err == nil {
		t.Error("skill whose tools are all unknown must not spawn")
	}
	if _, err := k.Spawn("x", agentWithTools("Bash"), SpawnOpts{AllowedTools: []string{"Read"}, SkipReasonLoop: true}); err == nil {
		t.Error("tools disjoint from the parent's must not spawn")
	}

	pid, err := k.Spawn("x", agentWithTools("Read", "Raed"), SpawnOpts{SkipReasonLoop: true})
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := k.GetProcess(pid); !slices.Equal(p.AllowedTools, []string{"Read"}) {
		t.Errorf("AllowedTools = %v, want [Read]", p.AllowedTools)
	}
}

// A parent holding only kernel meta tools must not hand its child everything.
func TestActionSpawn_MetaOnlyParentKeepsChildRestricted(t *testing.T) {
	park := newSpawnGate()
	k, ctxMgr := newDeviceInheritanceKernel(t, park)
	pid, err := k.Spawn("p", agentWithTools("Agent", "Complete"), SpawnOpts{SkipReasonLoop: true})
	if err != nil {
		t.Fatal(err)
	}
	parent, _ := k.GetProcess(pid)
	child, release := driveActionSpawnAndCaptureChild(t, k, parent, ctxMgr, park)
	defer release()
	if !slices.Equal(child.AllowedTools, parent.AllowedTools) || len(child.AllowedTools) == 0 {
		t.Errorf("child AllowedTools = %v, want the parent's %v", child.AllowedTools, parent.AllowedTools)
	}
}

type panicLLMFile struct{ mockLLMFile }

func (*panicLLMFile) Write(gocontext.Context, []byte) error { panic("driver bug") }

// A panic on a process goroutine fails that process only, and frees its provider slot.
func TestReasonStep_PanicFailsOnlyThatProcess(t *testing.T) {
	reg := vfs.NewDeviceRegistry()
	_ = reg.Register("/dev/llm/claude", func(string, vfs.OpenFlag, string) (vfs.VFSFile, error) { return &panicLLMFile{}, nil })
	k := NewKernel(vfs.NewVFS(reg), rnixctx.NewManager(), nil)
	t.Cleanup(k.Shutdown)
	for range defaultMaxConcurrency + 1 { // one more than the gate holds
		pid, err := k.Spawn("boom", nil, SpawnOpts{})
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan ExitStatus, 1)
		go func() { st, _ := k.Wait(pid); done <- st }()
		select {
		case st := <-done:
			if st.Code == 0 || !strings.Contains(st.Reason, "driver bug") {
				t.Fatalf("exit = %+v, want failure naming the panic", st)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("process did not finish after a panic")
		}
	}
}

func TestCompactLLMCall_RejectsUnusableResponse(t *testing.T) {
	for _, tc := range []struct {
		name string
		resp llmResponse
		ok   bool
	}{
		{"complete", llmResponse{Content: "s", StopReason: "end_turn"}, true},
		{"unknown reason", llmResponse{Content: "s", StopReason: "brand_new"}, true},
		{"truncated", llmResponse{Content: "s", StopReason: "max_tokens"}, false},
		{"refusal", llmResponse{Content: "s", StopReason: "refusal"}, false},
		{"empty", llmResponse{Content: " \n"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, _ := json.Marshal(tc.resp)
			f := &mockLLMFile{readData: data}
			k, _, _ := newTestKernel(t, f)
			proc := NewProcess(0, "c", nil)
			proc.PrimaryDevice = "/dev/llm/claude"
			_, err := k.BuildCompactLLMCall(proc)("sys", nil)
			if (err == nil) != tc.ok {
				t.Errorf("err = %v, want ok=%v", err, tc.ok)
			}
			if !strings.Contains(string(f.writeData), `"min_output_tokens":16000`) {
				t.Errorf("request lacks the output floor: %s", f.writeData)
			}
		})
	}
}
