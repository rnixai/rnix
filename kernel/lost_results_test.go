package kernel

import (
	gocontext "context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	rnixctx "github.com/rnixai/rnix/context"
	"github.com/rnixai/rnix/drivers/llm"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

// funcLLMFile is an LLM device with a custom write and a reader that hands out
// at most the requested number of bytes, as the real one does.
type funcLLMFile struct {
	mockLLMFile
	write func(ctx gocontext.Context, data []byte) error
	off   int
}

func (f *funcLLMFile) Write(ctx gocontext.Context, data []byte) error {
	f.off = 0
	if f.write == nil {
		return nil
	}
	return f.write(ctx, data)
}

func (f *funcLLMFile) Read(length int) ([]byte, error) {
	rest := f.readData[f.off:]
	rest = rest[:min(length, len(rest))]
	f.off += len(rest)
	return rest, nil
}

func kernelWithDevices(t *testing.T, devices map[string]vfs.VFSFileFactory) *KernelImpl {
	t.Helper()
	reg := vfs.NewDeviceRegistry()
	for path, factory := range devices {
		if err := reg.Register(path, factory); err != nil {
			t.Fatal(err)
		}
	}
	k := NewKernel(vfs.NewVFS(reg), rnixctx.NewManager(), nil)
	t.Cleanup(k.Shutdown)
	return k
}

func fixedFile(f vfs.VFSFile) vfs.VFSFileFactory {
	return func(string, vfs.OpenFlag, string) (vfs.VFSFile, error) { return f, nil }
}

func TestLLMResponse_LargerThanOneRead(t *testing.T) {
	answer := strings.Repeat("0123456789abcdef", 100_000) // 1.6 MB
	f := &funcLLMFile{mockLLMFile: mockLLMFile{readData: makeLLMResponse(answer, 5)}}
	k := kernelWithDevices(t, map[string]vfs.VFSFileFactory{"/dev/llm/claude": fixedFile(f)})
	pid, err := k.Spawn("long answer", nil, SpawnOpts{})
	if err != nil {
		t.Fatal(err)
	}
	proc, _ := k.GetProcess(pid)
	if exit := waitExit(t, k, pid); exit.Code != 0 || proc.Result != answer {
		t.Errorf("exit = %+v, result has %d bytes, want %d", exit, len(proc.Result), len(answer))
	}
}

// A refused or cut off turn without any answer used to count as success.
func TestFinalTurn_WithoutAnswer(t *testing.T) {
	for _, tc := range []struct {
		name string
		resp llmResponse
		code int
	}{
		{"blocked prompt", llmResponse{StopReason: "SAFETY"}, 1},
		{"cut off while thinking", llmResponse{StopReason: "length", Content: "let me think", Reasoning: "let me think"}, 1},
		{"refusal with a text", llmResponse{StopReason: "refusal", Content: "I cannot help with that."}, 0},
		{"unknown reason", llmResponse{StopReason: "new_vendor_value"}, 0},
		{"normal stop, reasoning only", llmResponse{StopReason: "stop", Content: "42", Reasoning: "42"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.resp.TokensUsed = 7
			data, _ := json.Marshal(tc.resp)
			k, _, _ := newTestKernel(t, &mockLLMFile{readData: data})
			pid, err := k.Spawn("ask", nil, SpawnOpts{})
			if err != nil {
				t.Fatal(err)
			}
			if exit := waitExit(t, k, pid); exit.Code != tc.code || (tc.code != 0 && !strings.Contains(exit.Reason, tc.resp.StopReason)) {
				t.Errorf("exit = %+v, want code %d", exit, tc.code)
			}
		})
	}
}

// Pausing or killing a process during its fallback call works as it does during
// the primary call.
func TestFallback_PausedOrKilled(t *testing.T) {
	for _, tc := range []struct {
		name   string
		signal types.Signal
	}{{"pause", types.SIGPAUSE}, {"kill", types.SIGTERM}} {
		t.Run(tc.name, func(t *testing.T) {
			inFallback := make(chan struct{}, 1)
			primary := &mockLLMFile{writeErr: llm.NewLLMError("ollama", 401, llm.ErrAuth)}
			fallback := &funcLLMFile{write: func(ctx gocontext.Context, _ []byte) error {
				inFallback <- struct{}{}
				<-ctx.Done()
				return ctx.Err()
			}}
			k := kernelWithDevices(t, map[string]vfs.VFSFileFactory{
				"/dev/llm/ollama": fixedFile(primary), "/dev/llm/claude": fixedFile(fallback),
			})
			pid, err := k.Spawn("work", fallbackAgentInfo("ollama", "llama3", "haiku", "claude"), SpawnOpts{})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-inFallback:
			case <-time.After(5 * time.Second):
				t.Fatal("fallback was not called")
			}
			proc, _ := k.GetProcess(pid)
			if _, err := k.SignalTree(pid, tc.signal); err != nil {
				t.Fatal(err)
			}
			if tc.signal == types.SIGPAUSE {
				if st := proc.GetState(); st != types.StateSuspended {
					t.Errorf("state = %v, want suspended", st)
				}
				return
			}
			if exit := waitExit(t, k, pid); exit.Reason != "interrupted" {
				t.Errorf("exit = %+v, want interrupted", exit)
			}
		})
	}
}

func TestExtractActivePlan_FindsTheRestoredCopy(t *testing.T) {
	k, ctxMgr, _, cid := setupFallbackKernel(t, 0)
	const plan = "[Plan]\n1. build\n2. test"
	for _, m := range []struct {
		role    rnixctx.Role
		content string
	}{
		{rnixctx.RoleUser, "summary of the earlier conversation"},
		{rnixctx.RoleUser, "[Post-compact restore: plan]\n" + plan},
		{rnixctx.RoleAssistant, "going on"},
	} {
		if err := ctxMgr.AppendMessage(cid, m.role, m.content); err != nil {
			t.Fatal(err)
		}
	}
	if got := k.extractActivePlan(cid); got != plan {
		t.Errorf("plan = %q, want %q", got, plan)
	}
}

// A resume that starts while GC is working on its list must not lose its files.
func TestGc_SkipsProcessResumedDuringTheRun(t *testing.T) {
	k := newThrottleTestKernel(t)
	k.SetGcConfig(GcConfig{RetentionDays: 1, IntervalSeconds: 3600})
	base := TestProjectBaseDir(k.GetDataDir())
	const uuid = "resumed0-aaaa-bbbb-cccc-dddddddddddd"
	const again = "stopped0-aaaa-bbbb-cccc-dddddddddddd"
	old := time.Now().UTC().Add(-100 * 24 * time.Hour).Format(time.RFC3339Nano)
	writeProcInfoWithDeadAt(t, base, uuid, "dead", old)
	writeProcInfoWithDeadAt(t, base, again, "dead", old)

	k.resumeMu.Lock() // a resume is under way
	done := make(chan error, 1)
	go func() {
		_, err := k.RunGc(false, true)
		done <- err
	}()
	time.Sleep(200 * time.Millisecond) // the scan has finished
	proc := NewProcess(0, "resumed", nil)
	proc.UUID = uuid
	k.AddProcess(proc)
	if _, err := os.Stat(filepath.Join(base, "steps", again)); err == nil {
		// Resumed and stopped again: a new entry with a recent end.
		writeProcInfoWithDeadAt(t, base, again, "dead", time.Now().UTC().Format(time.RFC3339Nano))
	}
	k.resumeMu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{uuid, again} {
		if _, err := os.Stat(filepath.Join(base, "steps", id, "proc-info.json")); err != nil {
			t.Errorf("GC deleted %s: %v", id, err)
		}
	}
}

func TestResume_ForkKeepsItsOrigin(t *testing.T) {
	kern, _, base := setupResumeNewInputTest(t)
	const uuid = "origin00-0000-0000-0000-000000000001"
	writeHistoryFixture(t, base, uuid, 2, "")
	path := filepath.Join(base, "steps", uuid, "proc-info.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var info map[string]any
	_ = json.Unmarshal(data, &info)
	info["origin_uuid"] = "origin00-0000-0000-0000-00000000ffff"
	data, _ = json.Marshal(info)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := kern.ResumeWithOpts(uuid, ResumeOpts{}); err != nil {
		t.Fatal(err)
	}
	proc, ok := kern.GetProcessByUUID(uuid)
	if !ok || proc.OriginUUID != info["origin_uuid"] {
		t.Errorf("origin lost after resume: %v", ok)
	}
}

func TestImmuneProfiles_OneDamagedFile(t *testing.T) {
	dir := t.TempDir()
	s := NewImmuneStore(dir)
	for _, name := range []string{"good", "bad"} {
		if err := s.SaveProfile(&NormalProfile{AgentTemplate: name}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "profiles", "bad-profile.json"), []byte(`{"agent_tem`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := s.LoadAllProfiles()
	if err != nil || len(got) != 1 || got["good"] == nil {
		t.Errorf("profiles = %v, %v, want only the good one", got, err)
	}
}

// When a child cannot be started again, the supervisor ends and takes the
// other children with it instead of leaving them unattended.
func TestSupervisor_FailedRestartStopsTheOthers(t *testing.T) {
	var broken atomic.Bool
	k := kernelWithDevices(t, map[string]vfs.VFSFileFactory{
		"/dev/llm/claude": func(string, vfs.OpenFlag, string) (vfs.VFSFile, error) {
			if broken.Load() {
				return nil, errors.New("device gone")
			}
			return &funcLLMFile{write: func(ctx gocontext.Context, data []byte) error {
				if strings.Contains(string(data), "crash-now") {
					time.Sleep(100 * time.Millisecond) // both children are up
					broken.Store(true)
					return llm.NewLLMError("claude", 401, llm.ErrAuth)
				}
				<-ctx.Done()
				return ctx.Err()
			}}, nil
		},
	})
	pid, err := k.SpawnSupervisor(SupervisorSpec{MaxRestarts: 5, Children: []ChildSpec{
		{Name: "steady", Intent: "steady"}, {Name: "crasher", Intent: "crash-now"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if exit := waitExit(t, k, pid); !strings.Contains(exit.Reason, "restart failed") {
		t.Fatalf("supervisor exit = %+v, want a failed restart", exit)
	}
	k.procTable.Range(func(_ types.PID, p *Process) bool {
		if p.Intent == "steady" && p.GetState() == types.StateRunning {
			t.Error("the other child still runs without a supervisor")
		}
		return true
	})
}

// Agents that start at the same time must all end up in the similarity matrix.
func TestSimilarityMatrix_ConcurrentAgentsAreAllKept(t *testing.T) {
	const agents = 8
	for round := range 300 {
		d := NewImmuneDaemon(NewImmuneStore(t.TempDir()), DefaultImmuneConfig())
		var wg sync.WaitGroup
		for i := range agents {
			wg.Go(func() { d.RecordAgentSkills(string(rune('A'+i)), []string{"coding"}) })
		}
		wg.Wait()
		if n := len(d.GetSimilarAgents("A", 0)); n != agents-1 {
			t.Fatalf("round %d: A has %d similar agents, want %d", round, n, agents-1)
		}
	}
}
