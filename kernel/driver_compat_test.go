package kernel

import (
	gocontext "context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	rnixctx "github.com/rnixai/rnix/context"
	"github.com/rnixai/rnix/drivers/llm"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

func compatKernel(t *testing.T, drv llm.LLMDriver) *KernelImpl {
	t.Helper()
	reg := vfs.NewDeviceRegistry()
	if err := reg.Register("/dev/llm/claude", llm.FileFactory(drv, "/dev/llm/claude", "")); err != nil {
		t.Fatal(err)
	}
	k := NewKernel(vfs.NewVFS(reg), rnixctx.NewManager(), nil)
	t.Cleanup(k.Shutdown)
	k.SetStepDataDir(t.TempDir())
	return k
}

// compatClaude is a claude CLI driver whose whole session is a shell script.
func compatClaude(script string) llm.LLMDriver {
	return llm.NewClaudeCliDriver(llm.WithCommandBuilder(func(ctx gocontext.Context, _ string, args ...string) *exec.Cmd {
		if slices.Contains(args, "--help") {
			return exec.CommandContext(ctx, "echo", "--permission-mode")
		}
		return exec.CommandContext(ctx, "sh", "-c", script)
	}))
}

const compatClaudeResult = "echo '{\"type\":\"result\",\"result\":\"the answer\",\"usage\":{\"input_tokens\":900000,\"output_tokens\":9}}'"

// OpenAI-compatible endpoints answer 400 when anything stands between a tool
// call and its result.
func TestEnterPlanMode_ResultDirectlyFollowsCall(t *testing.T) {
	var second struct {
		Messages []struct {
			Role    string
			Content any
		}
	}
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		n++
		delta, finish := "{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"type\":\"function\",\"function\":{\"name\":\"EnterPlanMode\",\"arguments\":\"{\\\"steps\\\":[\\\"read\\\",\\\"fix\\\"]}\"}}]}", "tool_calls"
		if n > 1 {
			_ = json.Unmarshal(b, &second)
			delta, finish = "{\"content\":\"done\"}", "stop"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":%s,\"finish_reason\":%q}]}\n\ndata: [DONE]\n\n", delta, finish)
	}))
	defer srv.Close()
	k := compatKernel(t, llm.NewOpenAIDriver("p", llm.WithOpenAIBaseURL(srv.URL), llm.WithOpenAIKey("k"), llm.WithOpenAIModel("m")))
	pid, err := k.Spawn("plan", nil, SpawnOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if exit := waitExit(t, k, pid); exit.Code != 0 {
		t.Fatalf("exit = %+v", exit)
	}
	var roles []string
	for _, m := range second.Messages {
		roles = append(roles, m.Role)
	}
	if i := slices.Index(roles, "assistant"); i < 0 || i+1 >= len(roles) || roles[i+1] != "tool" ||
		!strings.Contains(fmt.Sprint(second.Messages[i+1].Content), "[Plan]") {
		t.Errorf("roles = %v, want the plan in a tool message right after the call", roles)
	}
}

func TestPlanToolResult_SurvivesReclamation(t *testing.T) {
	plan := rnixctx.Message{Role: rnixctx.RoleTool, ToolCallID: "c", Content: "[Plan]\n1. " + strings.Repeat("x", 5000)}
	k, _, ctxMgr := newTestKernel(t, &mockLLMFile{})
	cid, err := ctxMgr.CtxAlloc(0)
	if err != nil {
		t.Fatal(err)
	}
	if err := ctxMgr.AppendAssistantWithToolCalls(cid, "", "", nil, []rnixctx.ToolCall{{ID: "c", Name: "EnterPlanMode"}}); err != nil {
		t.Fatal(err)
	}
	if err := ctxMgr.AppendToolResult(cid, "c", plan.Content); err != nil {
		t.Fatal(err)
	}
	if got := k.ExtractActivePlan(cid); got != plan.Content {
		t.Errorf("ExtractActivePlan = %.40q, want the plan", got)
	}
	if rnixctx.IsLeakedToolResult(plan) {
		t.Error("a plan must not be erased as a stale tool result")
	}
}

// The limits exist to stop further work; a finished answer is not thrown away.
func TestFinalAnswer_KeptWhenOverLimit(t *testing.T) {
	for name, opts := range map[string]SpawnOpts{
		"context budget": {ContextBudget: 1000},
		"token budget":   {MaxTokens: 1000},
	} {
		t.Run(name, func(t *testing.T) {
			k, _, _ := newTestKernel(t, &mockLLMFile{readData: makeLLMResponseWithInput("the answer", 5000, 4000)})
			pid, err := k.Spawn("q", nil, opts)
			if err != nil {
				t.Fatal(err)
			}
			proc, _ := k.GetProcess(pid)
			if exit := <-proc.Done; exit.Code != 0 || proc.Result != "the answer" {
				t.Errorf("exit = %+v result = %q, want a normal completion", exit, proc.Result)
			}
			warned := slices.ContainsFunc(drainEvents(proc.DebugChan), func(ev types.SyscallEvent) bool {
				return ev.Args["action"] == "budget_warning" && ev.Args["alert_level"] == "critical"
			})
			if !warned {
				t.Error("exceeding the limit must still be reported")
			}
		})
	}
}

func TestLastInputTokens_MeasuresOnePrompt(t *testing.T) {
	anth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"x\",\"usage\":{\"input_tokens\":800,\"cache_read_input_tokens\":190000,\"cache_creation_input_tokens\":5000,\"output_tokens\":0}}}\n\n"+
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"ok\"}}\n\n"+
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n"+
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer anth.Close()
	for name, tc := range map[string]struct {
		drv  llm.LLMDriver
		want int
	}{
		"anthropic counts cached tokens": {llm.NewAnthropicDriver("p", llm.WithAnthropicKey("k"), llm.WithAnthropicModel("m"), llm.WithAnthropicBaseURL(anth.URL)), 195800},
		"cli session total is no prompt": {compatClaude(compatClaudeResult), 0},
	} {
		t.Run(name, func(t *testing.T) {
			k := compatKernel(t, tc.drv)
			pid, err := k.Spawn("q", nil, SpawnOpts{})
			if err != nil {
				t.Fatal(err)
			}
			proc, _ := k.GetProcess(pid)
			if exit := <-proc.Done; exit.Code != 0 {
				t.Fatalf("exit = %+v", exit)
			}
			if got := proc.GetLastInputTokens(); got != tc.want {
				t.Errorf("LastInputTokens = %d, want %d", got, tc.want)
			}
		})
	}
}

// A CLI "request" is a whole agent session, so the per-request gate must not
// make the fifth one wait — unless max_concurrency asks for it.
func TestProviderGate_CLISessionsUngatedByDefault(t *testing.T) {
	for _, tc := range []struct{ limit, want int }{{0, 6}, {2, 2}} {
		dir := t.TempDir()
		release := filepath.Join(dir, "release")
		script := "touch " + dir + "/started.$$; while [ ! -e " + release + " ]; do sleep 0.02; done; " + compatClaudeResult
		k := compatKernel(t, compatClaude(script))
		k.SetProviderConcurrencyLimitFunc(func(string) int { return tc.limit })
		var procs []*Process
		for range 6 {
			pid, err := k.Spawn("job", nil, SpawnOpts{})
			if err != nil {
				t.Fatal(err)
			}
			proc, _ := k.GetProcess(pid)
			procs = append(procs, proc)
		}
		running := func() int { m, _ := filepath.Glob(dir + "/started.*"); return len(m) }
		for deadline := time.Now().Add(5 * time.Second); running() < tc.want && time.Now().Before(deadline); {
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(100 * time.Millisecond)
		if got := running(); got != tc.want {
			t.Errorf("max_concurrency=%d: %d sessions running at once, want %d", tc.limit, got, tc.want)
		}
		if err := exec.Command("touch", release).Run(); err != nil {
			t.Fatal(err)
		}
		if tc.limit == 0 {
			for _, p := range procs {
				if exit := <-p.Done; exit.Code != 0 {
					t.Errorf("exit = %+v", exit)
				}
			}
		}
	}
}

func TestSpawn_ReportsToolLimitsCLIIgnores(t *testing.T) {
	for name, tc := range map[string]struct {
		opts SpawnOpts
		want bool
	}{
		"allowed tools":   {SpawnOpts{AllowedTools: []string{"Read"}}, true},
		"denied device":   {SpawnOpts{DeniedDevices: []string{"/dev/shell"}}, true},
		"no restrictions": {SpawnOpts{}, false},
		"kernel's own":    {SpawnOpts{DeniedDevices: []string{"/dev/intent"}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			k := compatKernel(t, compatClaude(compatClaudeResult))
			pid, err := k.Spawn("q", nil, tc.opts)
			if err != nil {
				t.Fatal(err)
			}
			proc, _ := k.GetProcess(pid)
			<-proc.Done
			got := slices.Contains(eventNames(drainEvents(proc.DebugChan)), "ToolRestrictionNotEnforced")
			if got != tc.want {
				t.Errorf("warning event = %v, want %v", got, tc.want)
			}
		})
	}
}
