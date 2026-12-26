package kernel

import (
	gocontext "context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	rnixctx "github.com/rnixai/rnix/context"
	"github.com/rnixai/rnix/drivers/llm"
	"github.com/rnixai/rnix/vfs"
)

// fakeClaude behaves like the claude CLI with respect to stored sessions: it
// keeps them as files, continues or forks them, and refuses unknown ones. Every
// call appends its session arguments and prompt to calls. While the file "hold"
// exists it hangs after the first output. The reported cost is the session total.
const fakeClaude = `cd "$0"
id=; fork=
while [ $# -gt 0 ]; do
  case "$1" in --resume) id=$2; shift;; --fork-session) fork=1;; esac
  shift
done
{ echo "resume=$id fork=$fork"; cat; echo; echo "--END--"; } >> calls
[ -f dead ] && { echo "Invalid API key" >&2; exit 1; }
if [ -n "$id" ] && [ ! -f "s-$id" ]; then
  echo '{"type":"result","subtype":"error_during_execution","is_error":true,"num_turns":0,"session_id":"'$id'"}'
  exit 1
fi
cost=$(cat "s-$id" 2>/dev/null || echo 0)
if [ -z "$id" ] || [ -n "$fork" ]; then id=new-$(grep -c '^resume=' calls); fi
echo '{"type":"system","subtype":"init","session_id":"'$id'"}'
[ -f early ] && { rm early; echo "crashed" >&2; exit 1; }
cost=$((cost+1)); echo $cost > "s-$id"
echo '{"type":"assistant","session_id":"'$id'","message":{"role":"assistant","content":[{"type":"text","text":"working"}]}}'
while [ -f hold ]; do sleep 0.05; done
echo '{"type":"result","subtype":"success","result":"answer","session_id":"'$id'","total_cost_usd":'$cost',"usage":{"input_tokens":5,"output_tokens":2}}'
`

type cliEnv struct {
	t           *testing.T
	state, data string
}

type cliCall struct{ resume, fork, prompt string }

func newCLIEnv(t *testing.T) *cliEnv {
	return &cliEnv{t: t, state: t.TempDir(), data: t.TempDir()}
}

func (e *cliEnv) kernel() *KernelImpl {
	drv := llm.NewClaudeCliDriver(llm.WithCommandBuilder(func(ctx gocontext.Context, _ string, args ...string) *exec.Cmd {
		if slices.Contains(args, "--help") {
			return exec.CommandContext(ctx, "echo", "--permission-mode")
		}
		return exec.CommandContext(ctx, "sh", append([]string{"-c", fakeClaude, e.state}, args...)...)
	}))
	reg := vfs.NewDeviceRegistry()
	if err := reg.Register("/dev/llm/claude", llm.FileFactory(drv, "/dev/llm/claude", "")); err != nil {
		e.t.Fatal(err)
	}
	k := NewKernel(vfs.NewVFS(reg), rnixctx.NewManager(), nil)
	k.SetDataDir(e.data)
	e.t.Cleanup(k.Shutdown)
	return k
}

func (e *cliEnv) touch(name string) {
	if err := os.WriteFile(filepath.Join(e.state, name), nil, 0o600); err != nil {
		e.t.Fatal(err)
	}
}
func (e *cliEnv) remove(name string) { _ = os.Remove(filepath.Join(e.state, name)) }

func (e *cliEnv) calls() (out []cliCall) {
	b, _ := os.ReadFile(filepath.Join(e.state, "calls"))
	for part := range strings.SplitSeq(string(b), "\n--END--\n") {
		head, prompt, ok := strings.Cut(part, "\n")
		if !ok {
			continue
		}
		f := strings.Fields(head)
		out = append(out, cliCall{strings.TrimPrefix(f[0], "resume="), strings.TrimPrefix(f[1], "fork="), strings.TrimSpace(prompt)})
	}
	return out
}

func (e *cliEnv) spawn(k *KernelImpl) *Process {
	e.t.Helper()
	pid, err := k.Spawn("audit the repo", nil, SpawnOpts{MaxCost: 100})
	if err != nil {
		e.t.Fatal(err)
	}
	p, _ := k.GetProcess(pid)
	return p
}

func sessionOf(p *Process) vfs.CLISession {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cliSession == nil {
		return vfs.CLISession{}
	}
	return *p.cliSession
}

func usedCost(p *Process) float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.Budget.UsedCost
}

func (e *cliEnv) resume(k *KernelImpl, uuid string, opts ResumeOpts) (*Process, string) {
	e.t.Helper()
	res, err := k.ResumeWithOpts(uuid, opts)
	if err != nil {
		e.t.Fatal(err)
	}
	p, _ := k.GetProcess(res.PID)
	return p, res.Warning
}

// A CLI provider keeps the conversation itself, so an interrupted task goes on
// in that conversation, however it was interrupted.
func TestCLISession_ContinuesAfterInterruption(t *testing.T) {
	for _, mode := range []string{"in-place", "rnix resume", "restart", "crash"} {
		t.Run(mode, func(t *testing.T) {
			e := newCLIEnv(t)
			e.touch("hold")
			k := e.kernel()
			p := e.spawn(k)
			awaitCond(t, "the session to be recorded", func() bool { return sessionOf(p).ID == "new-1" })

			resumed, warning := p, ""
			if mode == "crash" { // only what was on disk while it ran
				info := filepath.Join(k.ResolveStepBaseDir(p), "steps", p.UUID, "proc-info.json")
				var saved []byte
				awaitCond(t, "the session to be saved", func() bool {
					saved, _ = os.ReadFile(info)
					return strings.Contains(string(saved), "new-1")
				})
				k.Shutdown()
				if err := os.WriteFile(info, saved, 0o600); err != nil {
					t.Fatal(err)
				}
				e.remove("hold")
				k = e.kernel()
				_ = k.LoadHistory()
				resumed, warning = e.resume(k, p.UUID, ResumeOpts{})
			} else {
				if _, err := k.SuspendSubtree(p.PID); err != nil {
					t.Fatal(err)
				}
				e.remove("hold")
				switch mode {
				case "in-place":
					if _, _, err := k.ResumeSubtree(p.PID); err != nil {
						t.Fatal(err)
					}
				case "restart":
					k.Shutdown()
					k = e.kernel()
					_ = k.LoadHistory()
					if _, err := k.LoadSuspendedFromDisk(); err != nil {
						t.Fatal(err)
					}
					fallthrough
				default:
					resumed, warning = e.resume(k, p.UUID, ResumeOpts{})
				}
			}
			if exit := waitEnded(t, resumed); exit.Code != 0 {
				t.Fatalf("exit = %+v", exit)
			}
			calls := e.calls()
			if len(calls) != 2 || calls[1].resume != "new-1" || calls[1].fork != "" {
				t.Fatalf("calls = %+v, want the second to continue new-1", calls)
			}
			if got := calls[1].prompt; strings.Contains(got, "audit the repo") || !strings.Contains(got, "Continue from where it stopped") {
				t.Errorf("prompt = %q, want only a request to continue", got)
			}
			if warning != "" {
				t.Errorf("warning = %q", warning)
			}
		})
	}
}

func TestCLISession_NewInputAndCost(t *testing.T) {
	e := newCLIEnv(t)
	k := e.kernel()
	p := e.spawn(k)
	waitEnded(t, p)
	k.Reap(p.PID)
	for i, input := range []string{"SECOND", "THIRD"} {
		p, _ = e.resume(k, p.UUID, ResumeOpts{NewInput: input})
		waitEnded(t, p)
		if c := e.calls()[i+1]; c.resume != "new-1" || c.prompt != input {
			t.Errorf("call %d = %+v, want only %q sent to new-1", i+2, c, input)
		}
		// The CLI reports 1, 2, 3 for the whole session.
		if got, want := usedCost(p), float64(i+2); got != want {
			t.Errorf("used cost = %v, want %v", got, want)
		}
		k.Reap(p.PID)
	}
}

// The step limit counts the turns of one CLI run, so earlier runs do not use
// it up.
func TestCLISession_StepLimitStartsAnew(t *testing.T) {
	e := newCLIEnv(t)
	k := e.kernel()
	pid, err := k.Spawn("audit the repo", nil, SpawnOpts{MaxTurns: 1})
	if err != nil {
		t.Fatal(err)
	}
	p, _ := k.GetProcess(pid)
	for i := range 3 {
		if i > 0 {
			p, _ = e.resume(k, p.UUID, ResumeOpts{NewInput: "MORE"})
		}
		if exit := waitEnded(t, p); exit.Code != 0 {
			t.Fatalf("run %d: exit = %+v", i+1, exit)
		}
		k.Reap(p.PID)
	}
	if n := len(e.calls()); n != 3 {
		t.Errorf("%d CLI runs, want 3", n)
	}
}

func TestCLISession_Fork(t *testing.T) {
	e := newCLIEnv(t)
	k := e.kernel()
	p := e.spawn(k)
	waitEnded(t, p)
	k.Reap(p.PID)
	f, _ := e.resume(k, p.UUID, ResumeOpts{Fork: true, NewInput: "OTHER"})
	waitEnded(t, f)
	k.Reap(f.PID)
	if c := e.calls()[1]; c.resume != "new-1" || c.fork != "1" || c.prompt != "OTHER" {
		t.Errorf("fork call = %+v", c)
	}
	f, _ = e.resume(k, f.UUID, ResumeOpts{NewInput: "MORE"})
	waitEnded(t, f)
	if c := e.calls()[2]; c.resume != "new-2" || c.fork != "" {
		t.Errorf("the fork continues %+v, want its own session new-2", c)
	}
	p, _ = e.resume(k, p.UUID, ResumeOpts{NewInput: "ORIGINAL"})
	waitEnded(t, p)
	if c := e.calls()[3]; c.resume != "new-1" || c.fork != "" {
		t.Errorf("the original continues %+v, want new-1", c)
	}
}

// Without the stored conversation the whole task has to be sent again.
func TestCLISession_LostSessionStartsOver(t *testing.T) {
	e := newCLIEnv(t)
	k := e.kernel()
	p := e.spawn(k)
	waitEnded(t, p)
	k.Reap(p.PID)
	e.remove("s-new-1")
	p, _ = e.resume(k, p.UUID, ResumeOpts{NewInput: "SECOND"})
	if exit := waitEnded(t, p); exit.Code != 0 {
		t.Fatalf("exit = %+v", exit)
	}
	calls := e.calls()
	if len(calls) != 3 || calls[2].resume != "" {
		t.Fatalf("calls = %+v, want a third without a session", calls)
	}
	for _, want := range []string{"audit the repo", "answer", "SECOND"} {
		if !strings.Contains(calls[2].prompt, want) {
			t.Errorf("prompt %q lacks %q", calls[2].prompt, want)
		}
	}
	if s := sessionOf(p); s.ID != "new-3" || s.CostUSD != 1 {
		t.Errorf("session = %+v, want new-3 with only its own cost", s)
	}
	b, _ := os.ReadFile(filepath.Join(k.ResolveStepBaseDir(p), "steps", p.UUID, "events.jsonl"))
	if !strings.Contains(string(b), "ResumeWarning") {
		t.Error("starting over was not reported")
	}
}

// When starting over fails as well, the CLI is at fault and not the session.
func TestCLISession_KeptOnUnrelatedFailure(t *testing.T) {
	e := newCLIEnv(t)
	k := e.kernel()
	p := e.spawn(k)
	waitEnded(t, p)
	k.Reap(p.PID)
	e.touch("dead")
	p, _ = e.resume(k, p.UUID, ResumeOpts{NewInput: "SECOND"})
	if exit := waitEnded(t, p); exit.Code == 0 {
		t.Fatal("want a failure")
	}
	k.Reap(p.PID)
	e.remove("dead")
	p, _ = e.resume(k, p.UUID, ResumeOpts{})
	waitEnded(t, p)
	calls := e.calls()
	if last := calls[len(calls)-1]; last.resume != "new-1" || !strings.Contains(last.prompt, "SECOND") {
		t.Errorf("last call = %+v, want new-1 to receive the undelivered input", last)
	}
}

// A run that ends before any output has nothing to continue.
func TestCLISession_NotUsedBeforeFirstOutput(t *testing.T) {
	e := newCLIEnv(t)
	e.touch("early")
	k := e.kernel()
	p := e.spawn(k)
	waitEnded(t, p)
	if s := sessionOf(p); s.ID == "new-1" {
		t.Errorf("session = %+v", s)
	}
	k.Reap(p.PID)
	before := len(e.calls())
	p, _ = e.resume(k, p.UUID, ResumeOpts{})
	waitEnded(t, p)
	if c := e.calls()[before]; c.resume != "" || !strings.Contains(c.prompt, "audit the repo") {
		t.Errorf("call = %+v, want the full task", c)
	}
}

func TestPrepareCLISession(t *testing.T) {
	base := vfs.CLISession{ID: "x", Provider: "p", DriverType: llm.DriverClaudeCLI}
	cursor := base
	cursor.DriverType = llm.DriverCursorCLI
	for name, c := range map[string]struct {
		s              vfs.CLISession
		provider, typ  string
		fork, rewound  bool
		kept, wantFork bool
	}{
		"same":           {s: base, provider: "p", typ: llm.DriverClaudeCLI, kept: true},
		"fork":           {s: base, provider: "p", typ: llm.DriverClaudeCLI, fork: true, kept: true, wantFork: true},
		"rewound":        {s: base, provider: "p", typ: llm.DriverClaudeCLI, rewound: true},
		"other provider": {s: base, provider: "q", typ: llm.DriverClaudeCLI},
		"other driver":   {s: base, provider: "p", typ: llm.DriverCodexCLI},
		"cursor":         {s: cursor, provider: "p", typ: llm.DriverCursorCLI, kept: true},
		"cursor fork":    {s: cursor, provider: "p", typ: llm.DriverCursorCLI, fork: true},
	} {
		s := c.s
		p := &Process{Provider: c.provider, DriverType: c.typ, cliSession: &s}
		p.prepareCLISession(c.fork, c.rewound)
		if got := sessionOf(p); (got.ID != "") != c.kept || got.Fork != c.wantFork {
			t.Errorf("%s: session = %+v", name, got)
		}
		if s.Fork {
			t.Errorf("%s: the shared value was modified", name)
		}
	}
}

// The request crosses the VFS as JSON; a renamed tag would drop the session.
func TestCLISession_RequestTagsMatch(t *testing.T) {
	b, _ := json.Marshal(llmRequest{Session: &vfs.CLISession{ID: "x", Fork: true}})
	var r llm.LLMRequest
	if err := json.Unmarshal(b, &r); err != nil || r.Session == nil || r.Session.ID != "x" || !r.Session.Fork {
		t.Errorf("session = %+v (%v)", r.Session, err)
	}
}
