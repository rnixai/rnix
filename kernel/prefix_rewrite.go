package kernel

import (
	"encoding/json"
	"hash/fnv"
	"log"
	"time"

	rnixctx "github.com/rnixai/rnix/context"
	"github.com/rnixai/rnix/drivers/llm"
	"github.com/rnixai/rnix/vfs"
)

// Story 79.7 — detect the kernel's own rewrites of a request prefix.
//
// Claude 5.x binds each signed thinking block to the exact prefix it was
// produced under (system, tools, every earlier message). rnix rewrites that
// prefix by design — compact, Story 69.4 in-place pruning, backpressure tier
// changes, specialize, MCP mounts, resume rebuilding the system prompt — and
// 79.3 only recovered once the API rejected the request (or, on 5.5 models,
// never: they may silently consume the stale thinking). Instead of hooking
// every rewrite site, compare each request with the previous one: anything
// that is not "previous request + appended messages" is a rewrite.

// prefixFingerprint hashes what Anthropic binds thinking to. Messages are
// hashed individually so an append-only history is recognisable as a prefix.
type prefixFingerprint struct {
	system   uint64
	tools    uint64
	messages []uint64
}

func hashJSON(v any) uint64 {
	h := fnv.New64a()
	b, _ := json.Marshal(v)
	_, _ = h.Write(b)
	return h.Sum64()
}

// skills are part of the system component: the VFS layer merges skill bodies
// into SystemPrompt for drivers without a skills bundle (vfsfile.go
// maybeMergeSkillsIntoPrompt), so a changed body rewrites the wire prefix.
func fingerprintRequest(system string, skills []llm.Skill, tools []vfs.ToolDef, msgs []rnixctx.Message) *prefixFingerprint {
	fp := &prefixFingerprint{system: hashJSON([]any{system, skills}), tools: hashJSON(tools), messages: make([]uint64, len(msgs))}
	for i, m := range msgs {
		fp.messages[i] = hashJSON(m)
	}
	return fp
}

// rewriteKind names how cur departs from prev ("" when cur only appends).
func (prev *prefixFingerprint) rewriteKind(cur *prefixFingerprint) string {
	switch {
	case prev.system != cur.system:
		return "system"
	case prev.tools != cur.tools:
		return "tools"
	case len(cur.messages) < len(prev.messages):
		return "messages"
	}
	for i, h := range prev.messages {
		if cur.messages[i] != h {
			return "messages"
		}
	}
	return ""
}

// hasSignedThinking reports whether history holds a thinking block whose
// validity is bound to its prefix (Anthropic signed / redacted thinking).
func hasSignedThinking(msgs []rnixctx.Message) bool {
	for _, m := range msgs {
		for _, rb := range m.ReasoningBlocks {
			if (rb.Type == "thinking" && rb.Signature != "") || rb.Type == "redacted_thinking" {
				return true
			}
		}
	}
	return false
}

// observePrefix records this request's fingerprint and sets
// proc.PrefixRewritten when the kernel rewrote the prefix of a history that
// holds signed thinking. The fingerprint is recorded from the very first
// request (the first thinking block binds to it); only the decision is gated
// on signed thinking. The first request of a process instance whose history
// ALREADY holds signed thinking is a resume or fork: the system prompt was
// rebuilt and no baseline survives, so it counts as rewritten (D8).
func (k *KernelImpl) observePrefix(proc *Process, step int, system string, skills []llm.Skill, tools []vfs.ToolDef, msgs []rnixctx.Message) {
	cur := fingerprintRequest(system, skills, tools, msgs)
	prev := proc.lastPrefix
	proc.lastPrefix = cur
	if proc.GetPrefixRewritten() || !hasSignedThinking(msgs) {
		return
	}
	kind := "resume"
	if prev != nil {
		kind = prev.rewriteKind(cur)
	}
	if kind == "" {
		return
	}
	proc.mu.Lock()
	proc.PrefixRewritten = true
	proc.mu.Unlock()
	k.emitEvent(proc, "ThinkingBinding", map[string]any{
		"step":   step,
		"action": "prefix_rewritten",
		"kind":   kind,
	}, nil, nil, time.Duration(0))
	log.Printf("[kernel] pid=%d step=%d request prefix rewritten (%s) over signed thinking → prefix_rewritten hint", proc.PID, step, kind)
}

// compactThinkingBinding is the hint for a compact request. Compact sends its
// own system prompt, so every signed thinking block it carries is stale: ask
// for drop_block where it is free, without flagging the process (D6).
func compactThinkingBinding(proc *Process, msgs []rnixctx.Message) string {
	if b := thinkingBindingFor(proc); b != "" {
		return b
	}
	if hasSignedThinking(msgs) {
		return llm.ThinkingBindingPrefixRewritten
	}
	return ""
}
