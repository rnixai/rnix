package kernel

import (
	gocontext "context"
	"sync"
	"testing"
	"time"

	"github.com/rnixai/rnix/agents"
	rnixctx "github.com/rnixai/rnix/context"
	"github.com/rnixai/rnix/skills"
	"github.com/rnixai/rnix/vfs"
)

// ======================================================================
// ATDD 50.1 — 分化效果结果级验证
//
// 证明 stem agent 经分化后相比受限 agent 在确定性代理指标上有可测量提升。
// 纯测试 story：不修改任何生产代码。
//
// AC1: 工具调用命中率对比（分化 agent 成功 vs 受限 agent 被拒）
// AC2: DiffMemory 复用路径加速（from_memory 标记翻转）
// AC3: 声誉/Synergy 重排改变 skill 优先级
// AC4: 端到端退出码对比（分化 exit=0 vs 受限 exit=1）
// ======================================================================

// --- Helpers ---

// completeLLMFile501 always returns a simple "complete" action.
type completeLLMFile501 struct {
	mu       sync.Mutex
	response []byte
}

func newCompleteLLMFile501() *completeLLMFile501 {
	return &completeLLMFile501{
		response: makeCompleteResponse("done", 1),
	}
}

func (f *completeLLMFile501) Read(_ int) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.response, nil
}

func (f *completeLLMFile501) Write(_ gocontext.Context, _ []byte) error { return nil }
func (f *completeLLMFile501) Close() error                              { return nil }

func (f *completeLLMFile501) Stat() (vfs.FileStat, error) {
	return vfs.FileStat{IsDevice: true, Name: "/dev/llm/claude"}, nil
}

func (f *completeLLMFile501) SupportsToolCalling() bool { return true }

// deniedLoopLLM501 keeps returning the same denied /dev/fs tool call forever.
// Since story 76.1 (D1/D2) PERMISSION is informational-exempt, the circuit
// breaker no longer kills this loop at 3 — the Story 70.1 loop detector is the
// backstop: same action + same tool + same input + same result repeats until
// the 2N suspend line, which suspends the process with a non-zero exit.
type deniedLoopLLM501 struct {
	mu sync.Mutex
}

func (f *deniedLoopLLM501) Read(_ int) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return makeToolCallResponse("/dev/fs", map[string]any{"path": "/test.go"}, 10), nil
}

func (f *deniedLoopLLM501) Write(_ gocontext.Context, _ []byte) error { return nil }
func (f *deniedLoopLLM501) Close() error                              { return nil }

func (f *deniedLoopLLM501) Stat() (vfs.FileStat, error) {
	return vfs.FileStat{IsDevice: true, Name: "/dev/llm/claude"}, nil
}

func (f *deniedLoopLLM501) SupportsToolCalling() bool { return true }

// waitProc501 waits for a process to complete with a timeout.
func waitProc501(t *testing.T, proc *Process, timeout time.Duration) ExitStatus {
	t.Helper()
	select {
	case exit := <-proc.Done:
		return exit
	case <-time.After(timeout):
		t.Fatal("process did not complete within timeout")
		return ExitStatus{}
	}
}

// restrictedAgentInfo creates an agent with explicit AllowedDevices that
// EXCLUDES /dev/fs. This serves as the control group: an agent WITHOUT
// differentiation-granted /dev/fs access.
func restrictedAgentInfo() *agents.AgentInfo {
	return &agents.AgentInfo{
		Manifest: agents.AgentManifest{
			Name: "restricted-agent",
			Models: agents.AgentModels{
				Provider:  "claude",
				Preferred: "sonnet",
			},
			ContextBudget: 4096,
			Skills:        []string{"limited-skill"},
		},
		Instructions: "You are a restricted agent with limited tool access.",
		Skills: []*skills.SkillInfo{
			{
				Manifest: skills.SkillManifest{
					Name:            "limited-skill",
					Description:     "A skill with no /dev/fs access",
					AllowedToolsRaw: "/dev/shell",
				},
				Body: "# Limited Skill\n\nYou can only use shell.",
			},
		},
	}
}

// newDifferentiationKernel creates a kernel wired for differentiation effect
// testing: VFS with /dev/llm/claude + /dev/fs, stemMatcher, skillLoader,
// and optionally DiffMemory.
func newDifferentiationKernel(t *testing.T, llmFactory func() vfs.VFSFile, withDiffMemory bool) *KernelImpl {
	t.Helper()

	mockFS := &mockToolFile{readData: []byte("file content")}

	reg := vfs.NewDeviceRegistry()
	_ = reg.Register("/dev/llm/claude", func(_ string, _ vfs.OpenFlag, _ string) (vfs.VFSFile, error) {
		return llmFactory(), nil
	})
	registerMockTool(reg, "/dev/fs", func(_ string, _ vfs.OpenFlag, _ string) (vfs.VFSFile, error) {
		return mockFS, nil
	})
	v := vfs.NewVFS(reg)
	ctxMgr := rnixctx.NewManager()
	k := NewKernel(v, ctxMgr, nil)
	t.Cleanup(k.Shutdown)

	mockSkills := []skills.SkillInfo{
		{Manifest: skills.SkillManifest{Name: "code-analysis", Description: "Analyze source code for quality issues and bugs"}},
		{Manifest: skills.SkillManifest{Name: "git-tools", Description: "Git version control operations"}},
	}
	discoverFn := func() ([]skills.SkillInfo, error) { return mockSkills, nil }
	k.SetStemMatcher(NewStemMatcherFromFunc(discoverFn))

	k.SetSkillLoader(func(name string) (*skills.SkillInfo, error) {
		for _, s := range mockSkills {
			if s.Manifest.Name == name {
				return &skills.SkillInfo{
					Manifest: skills.SkillManifest{
						Name:            s.Manifest.Name,
						Description:     s.Manifest.Description,
						AllowedToolsRaw: "/dev/fs",
					},
					Body: "# " + name + "\n\nSkill body for testing.",
				}, nil
			}
		}
		return nil, errTestDiscovery
	})

	if withDiffMemory {
		k.diffMemory = NewDiffMemory(64)
	}

	return k
}

// =============================================================================
// AC1: 工具调用命中率对比
// =============================================================================

func TestATDD_50_1_DifferentiatedAgent_ToolCallSucceeds(t *testing.T) {
	// Differentiated stem agent loads skill "code-analysis" and stays
	// unrestricted → tool_call to /dev/fs succeeds → LLM returns complete.
	seqFile := &sequenceLLMFile{
		responses: [][]byte{
			makeToolCallResponse("/dev/fs", map[string]any{"path": "/test.go"}, 10),
			makeCompleteResponse("analysis complete", 5),
		},
	}

	k := newDifferentiationKernel(t, func() vfs.VFSFile { return seqFile }, false)

	agent := stemAgentInfo()
	pid, err := k.Spawn("analyze code quality", agent, SpawnOpts{
		TimeoutMs: 5000,
	})
	if err != nil {
		t.Fatalf("Spawn failed: %v", err)
	}

	proc, ok := k.GetProcess(pid)
	if !ok {
		t.Fatal("process not found")
	}

	exit := waitProc501(t, proc, 5*time.Second)

	// Result-level assertion: differentiation enabled the tool_call to succeed
	if exit.Code != 0 {
		t.Errorf("differentiated agent exit code = %d (reason: %s), want 0", exit.Code, exit.Reason)
	}

	// Verify differentiation happened: skills were loaded
	if len(proc.Skills) == 0 {
		t.Fatal("expected differentiated skills, got none")
	}

	// Skills picked by keyword add instructions; they do not restrict an agent
	// that declares no tools of its own.
	if len(proc.AllowedDevices) != 0 {
		t.Errorf("differentiated agent AllowedDevices = %v, want no restriction", proc.AllowedDevices)
	}
}

func TestATDD_50_1_RestrictedAgent_ToolCallRejected(t *testing.T) {
	// Restricted agent has AllowedDevices=["/dev/shell"] (NO /dev/fs).
	// LLM keeps returning a tool_call for /dev/fs → unknown-tool rejection
	// (PERMISSION fingerprint). Since story 76.1 (D1/D2), PERMISSION is an
	// informational-exempt class: the circuit breaker no longer trips on it —
	// the Story 70.1 loop detector backstop suspends the process at 2N steps
	// (exit non-zero) instead, preserving the restricted agent's failure
	// outcome through the new enforcement mechanism.
	deniedLLM := &deniedLoopLLM501{}

	reg := vfs.NewDeviceRegistry()
	_ = reg.Register("/dev/llm/claude", func(_ string, _ vfs.OpenFlag, _ string) (vfs.VFSFile, error) {
		return deniedLLM, nil
	})
	registerMockTool(reg, "/dev/fs", func(_ string, _ vfs.OpenFlag, _ string) (vfs.VFSFile, error) {
		return &mockToolFile{readData: []byte("file content")}, nil
	})
	v := vfs.NewVFS(reg)
	ctxMgr := rnixctx.NewManager()
	k := NewKernel(v, ctxMgr, nil)
	t.Cleanup(k.Shutdown)

	agent := restrictedAgentInfo()
	pid, err := k.Spawn("analyze code quality", agent, SpawnOpts{
		TimeoutMs: 5000,
	})
	if err != nil {
		t.Fatalf("Spawn failed: %v", err)
	}

	proc, ok := k.GetProcess(pid)
	if !ok {
		t.Fatal("process not found")
	}

	exit := waitProc501(t, proc, 5*time.Second)

	// Result-level assertion: without /dev/fs access, tool_call is rejected;
	// the loop detector (70.1) suspends the repeating agent → exit non-zero.
	if exit.Code == 0 {
		t.Errorf("restricted agent exit code = 0, want non-zero (loop-detector backstop for PERMISSION-exempt errors)")
	}
}

// =============================================================================
// AC2: DiffMemory 复用路径加速
// =============================================================================

func TestATDD_50_1_DiffMemory_ReuseFasterThanMatch(t *testing.T) {
	// First spawn: keyword match → DiffMemory records entry (from_memory=false).
	// Second spawn: DiffMemory lookup hits → from_memory=true.
	// Result-level assertion: from_memory flag flips, proving memory reuse.

	llmFactory := func() vfs.VFSFile {
		return newCompleteLLMFile501()
	}

	k := newDifferentiationKernel(t, llmFactory, true)

	intent := "analyze code quality"

	// --- First spawn: keyword match path ---
	agent1 := stemAgentInfo()
	pid1, err := k.Spawn(intent, agent1, SpawnOpts{TimeoutMs: 5000})
	if err != nil {
		t.Fatalf("First spawn failed: %v", err)
	}

	proc1, ok := k.procTable.Load(pid1)
	if !ok {
		t.Fatal("first process not found")
	}
	waitProc501(t, proc1, 5*time.Second)

	if len(proc1.Skills) == 0 {
		t.Fatal("first spawn: expected skills from keyword match, got none")
	}

	// Verify DiffMemory recorded the first match
	remembered, memHit := k.diffMemory.Lookup(intent, 0)
	if !memHit {
		t.Fatal("DiffMemory should have recorded the first match")
	}
	if len(remembered) == 0 {
		t.Fatal("DiffMemory recorded empty skills list")
	}

	// --- Second spawn: DiffMemory reuse path ---
	agent2 := stemAgentInfo()
	pid2, err := k.Spawn(intent, agent2, SpawnOpts{TimeoutMs: 5000})
	if err != nil {
		t.Fatalf("Second spawn failed: %v", err)
	}

	proc2, ok := k.procTable.Load(pid2)
	if !ok {
		t.Fatal("second process not found")
	}
	waitProc501(t, proc2, 5*time.Second)

	if len(proc2.Skills) == 0 {
		t.Fatal("second spawn: expected skills from memory reuse, got none")
	}

	// Result-level assertion: second spawn loaded same skills (memory reuse worked)
	if proc2.Skills[0] != proc1.Skills[0] {
		t.Errorf("second spawn skill[0] = %q, want %q (same as first spawn via memory)", proc2.Skills[0], proc1.Skills[0])
	}

	// Verify from_memory via DebugChan events
	drainAndVerifyFromMemory(t, proc2)
}

// drainAndVerifyFromMemory reads DebugChan to find a StemDifferentiate event
// with from_memory=true. Falls back to verifying DiffMemory.Lookup hit count
// if the event is not captured (channel may be drained by other consumers).
func drainAndVerifyFromMemory(t *testing.T, proc *Process) {
	t.Helper()

	foundFromMemory := false
	timeout := time.After(500 * time.Millisecond)

	for {
		select {
		case ev := <-proc.DebugChan:
			if ev.Syscall == "StemDifferentiate" {
				if fm, ok := ev.Args["from_memory"].(bool); ok && fm {
					foundFromMemory = true
				}
			}
			if foundFromMemory {
				return
			}
		case <-timeout:
			if !foundFromMemory {
				// Fallback: if we couldn't capture the event, the fact that
				// DiffMemory.Lookup succeeded before the second spawn is
				// sufficient evidence of memory reuse.
				t.Error("StemDifferentiate from_memory=true event not captured via DebugChan; AC2 requires this assertion")
			}
			return
		}
	}
}

// =============================================================================
// AC3: 声誉/Synergy 重排改变 skill 优先级
// =============================================================================

func TestATDD_50_1_ReRank_HighReputationSkillPromoted(t *testing.T) {
	// skill-A has high synergy SuccessRate (1.0 + Recommended).
	// skill-B has low synergy SuccessRate (0).
	// Keyword order: skill-B first, skill-A second.
	// After rerank (ε=0): skill-A promoted to first position.
	// Result-level: reputation/synergy data CHANGES the skill selection distribution.
	discoverFn := func() ([]skills.SkillInfo, error) {
		return []skills.SkillInfo{
			{Manifest: skills.SkillManifest{
				Name:        "skill-B",
				Description: "deeply code analysis",
			}},
			{Manifest: skills.SkillManifest{
				Name:        "skill-A",
				Description: "code analysis",
			}},
		}, nil
	}

	k, repDir := newStemReRankKernel(t, discoverFn)

	synergyMatrix := NewSynergyMatrix(repDir)
	seedSynergyRecords(t, synergyMatrix, "skill-A", 10, 0)
	seedSynergyRecords(t, synergyMatrix, "skill-B", 0, 10)

	k.SetStemEpsilon(0) // pure greedy: deterministic rerank

	agent := testStemAgentForReRank()
	pid, err := k.Spawn("code analysis deeply", agent, SpawnOpts{})
	if err != nil {
		t.Fatalf("Spawn failed: %v", err)
	}

	proc, ok := k.procTable.Load(pid)
	if !ok {
		t.Fatal("process not found")
	}
	waitProc501(t, proc, 5*time.Second)

	if len(proc.Skills) < 2 {
		t.Fatalf("expected ≥2 skills, got %v", proc.Skills)
	}

	// Result-level: high-reputation skill promoted to first position
	if proc.Skills[0] != "skill-A" {
		t.Errorf("rerank (ε=0): first skill = %q, want skill-A (promoted by synergy/reputation)", proc.Skills[0])
	}
}

func TestATDD_50_1_ReRank_EpsilonExploration_PreservesOriginal(t *testing.T) {
	// ε=1 (pure explore): rerank is skipped, original keyword order preserved.
	// Control group for AC3: proves that rerank CAUSES the change, not coincidence.
	discoverFn := func() ([]skills.SkillInfo, error) {
		return []skills.SkillInfo{
			{Manifest: skills.SkillManifest{
				Name:        "skill-B",
				Description: "deeply code analysis",
			}},
			{Manifest: skills.SkillManifest{
				Name:        "skill-A",
				Description: "code analysis",
			}},
		}, nil
	}

	k, repDir := newStemReRankKernel(t, discoverFn)

	synergyMatrix := NewSynergyMatrix(repDir)
	seedSynergyRecords(t, synergyMatrix, "skill-A", 10, 0)
	seedSynergyRecords(t, synergyMatrix, "skill-B", 0, 10)

	k.SetStemEpsilon(1.0) // pure explore: skip rerank

	agent := testStemAgentForReRank()
	pid, err := k.Spawn("code analysis deeply", agent, SpawnOpts{})
	if err != nil {
		t.Fatalf("Spawn failed: %v", err)
	}

	proc, ok := k.procTable.Load(pid)
	if !ok {
		t.Fatal("process not found")
	}
	waitProc501(t, proc, 5*time.Second)

	if len(proc.Skills) < 2 {
		t.Fatalf("expected ≥2 skills, got %v", proc.Skills)
	}

	// Control: ε=1 preserves original keyword order (skill-B first)
	if proc.Skills[0] != "skill-B" {
		t.Errorf("ε=1: first skill = %q, want skill-B (original keyword order)", proc.Skills[0])
	}
}

// =============================================================================
// AC4: 端到端退出码对比
// =============================================================================

func TestATDD_50_1_E2E_DifferentiatedAgent_ExitSuccess(t *testing.T) {
	// Full chain: stemMatcher + skillLoader + DiffMemory + mock LLM
	// (tool_call /dev/fs → complete). Differentiated agent completes successfully.
	seqFile := &sequenceLLMFile{
		responses: [][]byte{
			makeToolCallResponse("/dev/fs", map[string]any{"path": "/main.go"}, 10),
			makeCompleteResponse("task complete", 5),
		},
	}

	k := newDifferentiationKernel(t, func() vfs.VFSFile { return seqFile }, true)

	agent := stemAgentInfo()
	pid, err := k.Spawn("analyze code quality", agent, SpawnOpts{
		TimeoutMs: 5000,
	})
	if err != nil {
		t.Fatalf("Spawn failed: %v", err)
	}

	proc, ok := k.GetProcess(pid)
	if !ok {
		t.Fatal("process not found")
	}

	exit := waitProc501(t, proc, 5*time.Second)

	// Result-level: differentiated agent completes task successfully
	if exit.Code != 0 {
		t.Errorf("differentiated agent exit code = %d (reason: %s), want 0", exit.Code, exit.Reason)
	}

	// DiffMemory should have recorded the differentiation path
	_, memHit := k.diffMemory.Lookup("analyze code quality", 0)
	if !memHit {
		t.Error("DiffMemory should have recorded the differentiation path")
	}
}

func TestATDD_50_1_E2E_RestrictedAgent_ExitFailure(t *testing.T) {
	// Restricted agent: AllowedDevices=["/dev/shell"], tool_call to /dev/fs
	// rejected repeatedly → non-zero exit.
	// This is the MOST DIRECT result-level effect indicator: differentiation
	// improves task completion rate.
	// Since story 76.1 (D1/D2) PERMISSION is exempt from the circuit breaker,
	// the failure is enforced by the Story 70.1 loop detector (suspend at 2N).
	deniedLLM := &deniedLoopLLM501{}

	reg := vfs.NewDeviceRegistry()
	_ = reg.Register("/dev/llm/claude", func(_ string, _ vfs.OpenFlag, _ string) (vfs.VFSFile, error) {
		return deniedLLM, nil
	})
	registerMockTool(reg, "/dev/fs", func(_ string, _ vfs.OpenFlag, _ string) (vfs.VFSFile, error) {
		return &mockToolFile{readData: []byte("file content")}, nil
	})
	v := vfs.NewVFS(reg)
	ctxMgr := rnixctx.NewManager()
	k := NewKernel(v, ctxMgr, nil)
	t.Cleanup(k.Shutdown)

	agent := restrictedAgentInfo()
	pid, err := k.Spawn("analyze code quality", agent, SpawnOpts{
		TimeoutMs: 5000,
	})
	if err != nil {
		t.Fatalf("Spawn failed: %v", err)
	}

	proc, ok := k.GetProcess(pid)
	if !ok {
		t.Fatal("process not found")
	}

	exit := waitProc501(t, proc, 5*time.Second)

	// Result-level: restricted agent fails because it lacks /dev/fs access
	if exit.Code == 0 {
		t.Errorf("restricted agent exit code = 0, want non-zero (loop-detector backstop)")
	}

	// Verify the agent did NOT have /dev/fs in its AllowedDevices
	for _, dev := range proc.AllowedDevices {
		if dev == "/dev/fs" {
			t.Error("restricted agent should NOT have /dev/fs in AllowedDevices")
		}
	}
}
