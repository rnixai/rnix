package kernel

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	rnixctx "github.com/rnixai/rnix/context"
	"github.com/rnixai/rnix/drivers/llm"
	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

// bindingVerifier is a fake Anthropic endpoint that enforces preserved-thinking
// prefix binding ON THE WIRE BYTES — independent of rnix's own fingerprint, so
// the kernel is not graded by itself. A thinking block's signature is the hash
// of (system, tools, every earlier message) as sent; cache_control is stripped
// first (the breakpoint moves every step by design). A replayed block whose
// prefix changed, without drop_block, gets the official 400.
type bindingVerifier struct {
	*httptest.Server
	mu         sync.Mutex
	toolRounds int // responses that call the tool before the final answer
	served     int
	rejected   int // 400s returned
	dropped    int // stale blocks accepted under drop_block
	bodies     []string
}

func stripCacheControl(v any) any {
	switch x := v.(type) {
	case map[string]any:
		delete(x, "cache_control")
		for k, e := range x {
			x[k] = stripCacheControl(e)
		}
	case []any:
		for i, e := range x {
			x[i] = stripCacheControl(e)
		}
	}
	return v
}

func canon(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "null"
	}
	var v any
	_ = json.Unmarshal(raw, &v)
	b, _ := json.Marshal(stripCacheControl(v))
	return string(b)
}

func prefixSig(system, tools json.RawMessage, msgs []json.RawMessage) string {
	h := sha256.New()
	_, _ = io.WriteString(h, canon(system)+"|"+canon(tools))
	for _, m := range msgs {
		_, _ = io.WriteString(h, "|"+canon(m))
	}
	return "sig-" + hex.EncodeToString(h.Sum(nil))[:24]
}

func newBindingVerifier(t *testing.T, toolRounds int) *bindingVerifier {
	v := &bindingVerifier{toolRounds: toolRounds}
	v.Server = httptest.NewServer(http.HandlerFunc(v.handle))
	t.Cleanup(v.Close)
	return v
}

func (v *bindingVerifier) handle(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	var req struct {
		System   json.RawMessage   `json:"system"`
		Tools    json.RawMessage   `json:"tools"`
		Messages []json.RawMessage `json:"messages"`
		Stream   bool              `json:"stream"`
		Thinking struct {
			BlockBinding struct {
				Behavior string `json:"prefix_mismatch_behavior"`
			} `json:"block_binding"`
		} `json:"thinking"`
	}
	_ = json.Unmarshal(b, &req)
	v.mu.Lock()
	defer v.mu.Unlock()
	v.bodies = append(v.bodies, string(b))
	for i, m := range req.Messages {
		var msg struct {
			Role    string `json:"role"`
			Content []struct {
				Type      string          `json:"type"`
				Signature string          `json:"signature"`
				Input     json.RawMessage `json:"input"`
			} `json:"content"`
		}
		_ = json.Unmarshal(m, &msg)
		if msg.Role != "assistant" {
			continue
		}
		// Like the real API: a replayed tool_use input must be a JSON object.
		for j, c := range msg.Content {
			if c.Type == "tool_use" && (len(c.Input) == 0 || c.Input[0] != '{') {
				v.rejected++
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(400)
				_, _ = fmt.Fprintf(w, `{"type":"error","error":{"type":"invalid_request_error","message":"messages.%d.content.%d.tool_use.input: Input should be an object"}}`, i, j)
				return
			}
		}
		for j, c := range msg.Content {
			if c.Type != "thinking" || c.Signature == prefixSig(req.System, req.Tools, req.Messages[:i]) {
				continue
			}
			if req.Thinking.BlockBinding.Behavior == "drop_block" {
				v.dropped++
				continue
			}
			v.rejected++
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			_, _ = fmt.Fprintf(w, `{"type":"error","error":{"type":"invalid_request_error","message":"messages.%d.content.%d: Invalid `+"`signature`"+` in `+"`thinking`"+` block. The block is bound to a different conversation. Remove the block, or set thinking.block_binding.prefix_mismatch_behavior."}}`, i, j)
			return
		}
	}
	sig := prefixSig(req.System, req.Tools, req.Messages)
	v.served++
	// Like the real API: no tool call unless the request offers tools (compact does not).
	useTool := v.served <= v.toolRounds && len(req.Tools) > 0
	callID := fmt.Sprintf("toolu_%d", v.served)
	if !req.Stream {
		w.Header().Set("Content-Type", "application/json")
		second := `{"type":"text","text":"done"}`
		stop := "end_turn"
		if useTool {
			second = `{"type":"tool_use","id":"` + callID + `","name":"/dev/tools/echo","input":{}}`
			stop = "tool_use"
		}
		_, _ = fmt.Fprintf(w, `{"id":"m","type":"message","role":"assistant","model":"claude-opus-5-5","content":[{"type":"thinking","thinking":"plan","signature":%q},%s],"stop_reason":%q,"stop_sequence":null,"usage":{"input_tokens":5,"output_tokens":3}}`, sig, second, stop)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	emit := func(ev, data string) { _, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev, data) }
	emit("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","content":[],"model":"claude-opus-5-5","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":5,"output_tokens":0}}}`)
	emit("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`)
	emit("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"plan"}}`)
	emit("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":%q}}`, sig))
	emit("content_block_stop", `{"type":"content_block_stop","index":0}`)
	stop := "end_turn"
	if useTool {
		stop = "tool_use"
		emit("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"`+callID+`","name":"/dev/tools/echo","input":{}}}`)
		emit("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{}"}}`)
	} else {
		emit("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`)
		emit("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"done"}}`)
	}
	emit("content_block_stop", `{"type":"content_block_stop","index":1}`)
	emit("message_delta", `{"type":"message_delta","delta":{"stop_reason":"`+stop+`"},"usage":{"output_tokens":3}}`)
	emit("message_stop", `{"type":"message_stop"}`)
}

func (v *bindingVerifier) stats() (served, rejected, dropped int, bodies []string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.served, v.rejected, v.dropped, append([]string(nil), v.bodies...)
}

// runBindingProcess spawns one process against the verifier through the real
// anthropic driver (adaptive thinking; strict mode marks the test endpoint as
// binding-capable). onTool runs inside each tool execution with the round
// number and the live process.
func runBindingProcess(t *testing.T, v *bindingVerifier, opts []llm.AnthropicOption, onTool func(round int, k *KernelImpl, p *Process)) *Process {
	_, p := runBindingKernel(t, v, opts, onTool)
	return p
}

func runBindingKernel(t *testing.T, v *bindingVerifier, opts []llm.AnthropicOption, onTool func(round int, k *KernelImpl, p *Process)) (*KernelImpl, *Process) {
	return runBindingKernelEffort(t, v, opts, "", onTool)
}

// runBindingKernelEffort sets the effort per spawn (agent.yaml / --effort
// shape) instead of in the provider config.
func runBindingKernelEffort(t *testing.T, v *bindingVerifier, opts []llm.AnthropicOption, spawnEffort string, onTool func(round int, k *KernelImpl, p *Process)) (*KernelImpl, *Process) {
	t.Helper()
	base := []llm.AnthropicOption{llm.WithAnthropicKey("k"), llm.WithAnthropicModel("claude-opus-5-5"), llm.WithAnthropicBaseURL(v.URL)}
	drv := llm.NewAnthropicDriver("anthropic", append(base, opts...)...)
	reg := vfs.NewDeviceRegistry()
	_ = reg.Register("/dev/llm/claude", llm.FileFactory(drv, "/dev/llm/claude", ""))
	var k *KernelImpl
	var pidv atomic.Int64
	var round atomic.Int32
	registerMockTool(reg, "/dev/tools/echo", func(string, vfs.OpenFlag, string) (vfs.VFSFile, error) {
		n := int(round.Add(1))
		if onTool != nil {
			if p, ok := k.GetProcess(types.PID(pidv.Load())); ok {
				onTool(n, k, p)
			}
		}
		return &mockToolFile{readData: []byte(strings.Repeat("tool output ", 200))}, nil
	})
	k = NewKernel(vfs.NewVFS(reg), rnixctx.NewManager(), nil)
	t.Cleanup(k.Shutdown)
	TestSetupDataDir(t, k)
	pid, err := k.Spawn("use the echo tool", nil, SpawnOpts{ProjectConfig: &config.ProjectConfig{ProjectDir: testProjectDir}, MaxTurns: 20, ReasoningEffort: spawnEffort})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	pidv.Store(int64(pid))
	p, _ := k.GetProcess(pid)
	if exit := waitExit(t, k, pid); exit.Code != 0 {
		t.Fatalf("exit = %+v", exit)
	}
	return k, p
}

var adaptiveStrict = []llm.AnthropicOption{llm.WithAnthropicEffort("high"), llm.WithAnthropicThinkingBinding("error")}

// No false positives: N ordinary tool rounds never look like a rewrite, so
// no request carries drop_block and the verifier never has to reject. This is
// what separates detection from the global drop_block the docs advise against.
func TestATDD_79_7_NoRewriteNoDropBlock(t *testing.T) {
	v := newBindingVerifier(t, 4)
	p := runBindingProcess(t, v, adaptiveStrict, nil)
	served, rejected, dropped, bodies := v.stats()
	if served != 5 || rejected != 0 || dropped != 0 {
		t.Fatalf("served=%d rejected=%d dropped=%d, want 5/0/0", served, rejected, dropped)
	}
	for i, b := range bodies {
		if strings.Contains(b, `"drop_block"`) {
			t.Errorf("request %d carries drop_block without any rewrite", i)
		}
	}
	if p.GetPrefixRewritten() || p.GetThinkingBindingDrop() {
		t.Error("no rewrite happened, yet the process was flagged")
	}
}

// A real 69.4 in-place prune and a real system-prompt change (loaded_skills,
// what specialize does) rewrite the prefix mid-run: the next request must
// already carry drop_block — zero 400 round trips, the 79.3 latch untouched.
func TestATDD_79_7_RewriteSendsDropBlockWithoutA400(t *testing.T) {
	type rewriteCase struct {
		rounds int
		onTool func(round int, k *KernelImpl, p *Process)
	}
	cases := map[string]rewriteCase{
		// The cold zone needs > 10 messages (active ≥4 + warm ≥6); each round
		// adds two, so prune late enough for early tool results to be cold.
		"prune": {9, func(round int, k *KernelImpl, p *Process) {
			if round == 8 {
				res, err := k.ctxMgr.PruneToolResults(p.CtxID, rnixctx.PruneOpts{})
				if err != nil || res.Pruned == 0 {
					t.Errorf("prune did not rewrite anything: %+v %v", res, err)
				}
			}
		}},
		"system": {5, func(round int, k *KernelImpl, p *Process) {
			if round == 2 {
				p.mu.Lock()
				p.Skills = append(p.Skills, "extra-skill")
				p.mu.Unlock()
			}
		}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			v := newBindingVerifier(t, c.rounds)
			p := runBindingProcess(t, v, adaptiveStrict, c.onTool)
			served, rejected, dropped, _ := v.stats()
			if rejected != 0 {
				t.Errorf("verifier rejected %d requests: the rewrite was not handled proactively", rejected)
			}
			if dropped == 0 || served != c.rounds+1 {
				t.Errorf("served=%d dropped=%d: the rewrite should have left stale blocks for drop_block", served, dropped)
			}
			if !p.GetPrefixRewritten() || p.GetThinkingBindingDrop() {
				t.Errorf("flags: prefixRewritten=%v latch=%v, want true/false", p.GetPrefixRewritten(), p.GetThinkingBindingDrop())
			}
		})
	}
}

// Without the proactive path the same rewrite costs a 400 (79.3 then
// recovers). Guards that the scenario above genuinely exercises a mismatch.
func TestATDD_79_7_VerifierRejectsUnhandledRewrite(t *testing.T) {
	v := newBindingVerifier(t, 3)
	// Budget mode: the hint is (correctly) not applicable, so the rewrite
	// reaches the API unhandled and 79.3 recovers reactively.
	runBindingProcess(t, v, []llm.AnthropicOption{llm.WithAnthropicThinkingBudget(2048), llm.WithAnthropicThinkingBinding("error")}, func(round int, k *KernelImpl, p *Process) {
		if round == 2 {
			p.mu.Lock()
			p.Skills = append(p.Skills, "extra-skill")
			p.mu.Unlock()
		}
	})
	if _, rejected, _, _ := v.stats(); rejected == 0 {
		t.Error("budget-mode rewrite should reach the API unhandled (no strip-all on a hint)")
	}
}

// D8: a resume loses the in-memory baseline, so a history that already holds
// signed thinking makes its first request count as a rewrite and carry
// drop_block. Whether blocks really are stale depends on the saved prompt.
func TestATDD_79_7_ResumeFirstRequestDropsBlock(t *testing.T) {
	for _, metaLost := range []bool{false, true} {
		t.Run(fmt.Sprintf("metaLost=%v", metaLost), func(t *testing.T) {
			v := newBindingVerifier(t, 2)
			k, p := runBindingKernel(t, v, adaptiveStrict, nil)
			servedBefore, _, _, _ := v.stats()
			if metaLost {
				if err := os.Remove(filepath.Join(k.ResolveStepBaseDir(p), "steps", p.UUID, "process-meta.json")); err != nil {
					t.Fatal(err)
				}
			}
			res, err := k.ResumeWithOpts(p.UUID, ResumeOpts{})
			if err != nil {
				t.Fatalf("Resume: %v", err)
			}
			rp, _ := k.GetProcess(res.PID)
			waitExit(t, k, res.PID)
			served, rejected, dropped, bodies := v.stats()
			if served <= servedBefore {
				t.Fatalf("resumed process sent no request")
			}
			if rejected != 0 {
				t.Errorf("verifier rejected %d requests after resume", rejected)
			}
			if first := bodies[servedBefore]; !strings.Contains(first, `"prefix_mismatch_behavior":"drop_block"`) {
				t.Errorf("first resumed request must carry drop_block: %.300s", first)
			}
			if rp == nil || !rp.GetPrefixRewritten() || rp.GetThinkingBindingDrop() {
				t.Errorf("resumed process flags wrong (want prefixRewritten only)")
			}
			// Judged on wire bytes: with its prompt on disk a resume reproduces
			// the prefix exactly and the thinking stays valid; a rebuilt prompt
			// makes it stale, which is what the rule is for.
			if metaLost && dropped == 0 {
				t.Error("a rebuilt prompt should have left stale blocks for drop_block")
			}
			if !metaLost && dropped != 0 {
				t.Errorf("%d thinking blocks went stale: resume changed the prefix", dropped)
			}
		})
	}
}

// D6: a compact request carries its own system prompt and no tools, so every
// signed block it echoes is stale. It must ask for drop_block itself — no 400
// round trip — without flagging or latching the process.
func TestATDD_79_7_CompactRequestDropsBlock(t *testing.T) {
	v := newBindingVerifier(t, 4)
	var compactErr error
	var latchedAfterCompact, flaggedAfterCompact bool
	runBindingProcess(t, v, adaptiveStrict, func(round int, k *KernelImpl, p *Process) {
		if round != 3 {
			return
		}
		p.CompactTimeout = 5 * 1e9
		_, compactErr = k.ctxMgr.Compact(p.CtxID, rnixctx.CompactOpts{LLMCall: k.BuildCompactLLMCall(p)})
		latchedAfterCompact, flaggedAfterCompact = p.GetThinkingBindingDrop(), p.GetPrefixRewritten()
	})
	if compactErr != nil {
		t.Fatalf("compact: %v", compactErr)
	}
	if latchedAfterCompact || flaggedAfterCompact {
		t.Errorf("compact must not flag (%v) or latch (%v) the process", flaggedAfterCompact, latchedAfterCompact)
	}
	_, rejected, _, bodies := v.stats()
	if rejected != 0 {
		t.Errorf("verifier rejected %d requests", rejected)
	}
	var compactBody string
	for _, b := range bodies {
		if !strings.Contains(b, `"tools":`) {
			compactBody = b
		}
	}
	if compactBody == "" || !strings.Contains(compactBody, `"prefix_mismatch_behavior":"drop_block"`) {
		t.Errorf("compact request must carry drop_block: %.300s", compactBody)
	}
}

// Scope pin (advisor review): with effort set only per spawn (agent.yaml /
// --effort), reasonStep requests resolve to adaptive and get drop_block, but
// a compact request carries no ReasoningEffort, so the driver sees no thinking
// mode and leaves it untouched — compact then relies on 79.3's reactive latch.
// Documented, not changed: sending effort on compact would change its cost
// and risk the 71.4 latch.
func TestATDD_79_7_SpawnEffortScope(t *testing.T) {
	v := newBindingVerifier(t, 4)
	var compactBody string
	k, p := runBindingKernelEffort(t, v, []llm.AnthropicOption{llm.WithAnthropicThinkingBinding("error")}, "high", func(round int, k *KernelImpl, p *Process) {
		if round == 2 {
			p.mu.Lock()
			p.Skills = append(p.Skills, "extra-skill")
			p.mu.Unlock()
		}
		if round == 3 {
			p.CompactTimeout = 5 * 1e9
			_, _ = k.ctxMgr.Compact(p.CtxID, rnixctx.CompactOpts{LLMCall: k.BuildCompactLLMCall(p)})
		}
	})
	_ = k
	_, _, _, bodies := v.stats()
	var reasonDrop bool
	for _, b := range bodies {
		if !strings.Contains(b, `"tools":`) {
			if compactBody == "" {
				compactBody = b
			}
			continue
		}
		if strings.Contains(b, `"prefix_mismatch_behavior":"drop_block"`) {
			reasonDrop = true
		}
	}
	if !reasonDrop {
		t.Error("spawn-level effort resolves to adaptive: reasonStep requests after the rewrite must carry drop_block")
	}
	if compactBody == "" || strings.Contains(compactBody, "drop_block") || strings.Contains(compactBody, `"thinking"`+":{\"type\":\"adaptive\"") {
		t.Errorf("compact request without provider-level effort has no thinking mode; the hint must not apply: %.300s", compactBody)
	}
	if !p.GetThinkingBindingDrop() {
		t.Error("compact's unhandled mismatch is expected to fall back to the 79.3 latch")
	}
}
