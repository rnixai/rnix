package kernel

import (
	"errors"
	"slices"
	"testing"

	"github.com/rnixai/rnix/agents"
	rnixctx "github.com/rnixai/rnix/context"
	"github.com/rnixai/rnix/debug"
	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/skills"
	"github.com/rnixai/rnix/vfs"
)

func TestSpawn_FailureLeavesNothingBehind(t *testing.T) {
	reg := vfs.NewDeviceRegistry()
	_ = reg.Register("/dev/llm/claude", func(string, vfs.OpenFlag, string) (vfs.VFSFile, error) {
		return nil, errors.New("no such binary")
	})
	k := NewKernel(vfs.NewVFS(reg), rnixctx.NewManager(), nil)
	t.Cleanup(k.Shutdown)
	pc := &config.ProjectConfig{ProjectDir: t.TempDir()}

	parentPID, err := k.Spawn("parent", nil, SpawnOpts{SkipReasonLoop: true, ProjectConfig: pc})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Spawn("child", nil, SpawnOpts{ParentPID: parentPID, ProjectConfig: pc}); err == nil {
		t.Fatal("want an error from a device that cannot be opened")
	}
	failed := parentPID + 1
	parent, _ := k.GetProcess(parentPID)
	if children := parent.GetChildren(); len(children) != 0 {
		t.Errorf("parent still lists children %v", children)
	}
	if dir := k.vfs.GetWorkDir(failed); dir != "" {
		t.Errorf("working directory %q is still registered", dir)
	}
	if span := k.spanRecorder.GetSpan(failed); span != nil && (span.EndTime.IsZero() || span.Status != debug.SpanERROR) {
		t.Errorf("span is still open: %+v", span)
	}
}

func TestSpawn_StemDoesNotChangeTheCallersAgent(t *testing.T) {
	llmFile := &mockLLMFile{readData: makeCompleteResponse("done", 1)}
	k, _, _ := newTestKernel(t, llmFile)
	list := []skills.SkillInfo{stemSkill("code-review", "code review"), stemSkill("other", "something else"), stemSkill("third", "unrelated")}
	k.SetStemMatcher(NewStemMatcherFromFunc(func() ([]skills.SkillInfo, error) { return list, nil }))
	k.SetSkillLoader(func(name string) (*skills.SkillInfo, error) {
		return &skills.SkillInfo{Manifest: skills.SkillManifest{Name: name}, Body: "b"}, nil
	})
	agent := stemAgentInfo()
	for range 2 {
		pid, err := k.Spawn("code review", agent, SpawnOpts{})
		if err != nil {
			t.Fatal(err)
		}
		proc, _ := k.GetProcess(pid)
		waitDone(t, proc)
		if !slices.Equal(proc.StemSelected, []string{"code-review"}) {
			t.Fatalf("StemSelected = %v", proc.StemSelected)
		}
	}
	if len(agent.Skills) != 0 {
		t.Errorf("the agent passed in now has %d skills", len(agent.Skills))
	}
}

func TestDiffMemory_ProjectsAndStaleness(t *testing.T) {
	path := t.TempDir() + "/mem.jsonl"
	dm, err := NewDiffMemoryWithPersistence(8, path)
	if err != nil {
		t.Fatal(err)
	}
	dm.RecordIn("p1", "code review", []string{"a"}, 3)
	if _, ok := dm.LookupIn("p2", "code review", 3); ok {
		t.Error("another project's choice was reused")
	}

	reloaded, err := NewDiffMemoryWithPersistence(8, path)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := reloaded.LookupIn("p1", "code review", 3); !ok || !slices.Equal(got, []string{"a"}) {
		t.Errorf("after a reload: %v %v, want [a]", got, ok)
	}
	if _, ok := reloaded.LookupIn("p1", "code review", 4); ok {
		t.Error("a new skill was installed, but the old choice was reused")
	}
}

func TestSpawn_RememberedSkillsThatAreGoneAreMatchedAgain(t *testing.T) {
	llmFile := &mockLLMFile{readData: makeCompleteResponse("done", 1)}
	k, _, _ := newTestKernel(t, llmFile)
	list := []skills.SkillInfo{stemSkill("code-review", "code review"), stemSkill("other", "something else"), stemSkill("third", "unrelated")}
	k.SetStemMatcher(NewStemMatcherFromFunc(func() ([]skills.SkillInfo, error) { return list, nil }))
	k.SetSkillLoader(func(name string) (*skills.SkillInfo, error) {
		if name == "removed" {
			return nil, errors.New("not found")
		}
		return &skills.SkillInfo{Manifest: skills.SkillManifest{Name: name}, Body: "b"}, nil
	})
	dm := NewDiffMemory(8)
	dm.Record("code review", []string{"removed"}, len(list))
	k.SetDiffMemory(dm)

	pid, err := k.Spawn("code review", stemAgentInfo(), SpawnOpts{})
	if err != nil {
		t.Fatal(err)
	}
	proc, _ := k.GetProcess(pid)
	waitDone(t, proc)
	if !slices.Equal(proc.StemSelected, []string{"code-review"}) {
		t.Errorf("StemSelected = %v, want [code-review]", proc.StemSelected)
	}
}

// A parent without device limits still lists its MCP mounts in the limits it hands
// to children. They grant access and must not count as the only allowed devices.
func TestSpawn_ParentMCPMountsDoNotLimitDevices(t *testing.T) {
	const mount = "/mnt/mcp/7-files"
	k := newToolLevelKernel(t)
	agent := &agents.AgentInfo{
		Manifest: agents.AgentManifest{Name: "reader", Models: agents.AgentModels{Provider: "claude", Preferred: "m"}},
		Skills:   []*skills.SkillInfo{{Manifest: skills.SkillManifest{Name: "s", AllowedToolsRaw: "Read"}}},
	}
	for name, opts := range map[string]SpawnOpts{
		"agent limits": {AllowedDevices: []string{mount}, SkipReasonLoop: true},
		"tool limit":   {AllowedDevices: []string{mount}, Tools: []string{"Read"}, SkipReasonLoop: true},
	} {
		t.Run(name, func(t *testing.T) {
			a := agent
			if opts.Tools != nil {
				a = nil
			}
			pid, err := k.Spawn("x", a, opts)
			if err != nil {
				t.Fatalf("Spawn: %v", err)
			}
			proc, _ := k.GetProcess(pid)
			want := []string{"/dev/fs", mount}
			if opts.Tools != nil {
				want = want[:1] // an explicit tool list does not include the MCP tools
			}
			if !slices.Equal(proc.AllowedDevices, want) {
				t.Errorf("AllowedDevices = %v, want %v", proc.AllowedDevices, want)
			}
		})
	}
}

func TestImmune_ResumedProcessIsMonitored(t *testing.T) {
	dir := t.TempDir()
	d := NewImmuneDaemon(NewImmuneStore(dir), DefaultImmuneConfig())
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Stop)
	open := types.SyscallEvent{Syscall: "Open"}
	d.OnProcessStart(1, "tpl", "p")
	d.OnSyscallEvent(1, open)
	d.OnSyscallEvent(1, open)

	// The live instance is replaced: its counts carry over.
	d.OnProcessResume(1, 2, "tpl", "p")
	d.OnSyscallEvent(2, open)
	if d.collectors[1] != nil {
		t.Error("the old instance is still being collected")
	}
	if n := d.collectors[2].GetSyscallCount("Open"); n != 3 {
		t.Errorf("Open count = %d, want 3", n)
	}
	d.OnProcessExit(2, 10, true)
	samples, err := d.storeFor("p").GetSamples("tpl")
	if err != nil || len(samples) != 1 {
		t.Fatalf("samples = %v, %v; want 1", samples, err)
	}

	// After a daemon restart the earlier calls are unknown.
	d.OnProcessResume(0, 3, "tpl", "p")
	d.OnSyscallEvent(3, open)
	if n := d.collectors[3].GetSyscallCount("Open"); n != 1 {
		t.Errorf("Open count = %d, want 1", n)
	}
	d.OnProcessExit(3, 10, true)
	if samples, _ = d.storeFor("p").GetSamples("tpl"); len(samples) != 1 {
		t.Errorf("a partly observed run entered the baseline: %d samples", len(samples))
	}
}

func TestResume_RegistersWithImmuneDaemon(t *testing.T) {
	k, baseDir := setupResumeKernel(t)
	release := holdLLM(t, k)
	t.Cleanup(release)
	d := NewImmuneDaemon(NewImmuneStore(t.TempDir()), DefaultImmuneConfig())
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Stop)
	k.SetImmuneDaemon(d)
	const uuid = "immune-resume-0000-000000000001"
	writeTestStepsAndMeta(t, baseDir, uuid, 3, "killed")
	info := vfs.ProcInfo{PID: 50, UUID: uuid, State: types.StateDead, Intent: "i", Provider: "claude", Launch: &vfs.LaunchConfig{AgentTemplate: "tpl"}}
	if err := SaveProcInfo(baseDir, info); err != nil {
		t.Fatal(err)
	}
	k.procHistory.Add(info)
	result, err := k.ResumeWithOpts(uuid, ResumeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if got := d.AgentTemplateForPID(result.PID); got != "tpl" {
		t.Errorf("monitored as %q, want tpl", got)
	}
}
