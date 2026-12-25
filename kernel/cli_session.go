package kernel

import (
	"errors"
	"fmt"
	"log"

	"github.com/rnixai/rnix/drivers/llm"
	"github.com/rnixai/rnix/vfs"
)

const (
	cliContinueNote = "The previous run of this task was interrupted. Continue from where it stopped and finish the task. " +
		"A command that was cut off may have had partial effects: check the current state before repeating it."
	cliSameSessionNote = "Note: this session already contains earlier work on the task above. "
)

// nextCLICall returns the intent and session for the next request to the
// primary provider. Without a usable session the task is sent in full.
func (p *Process) nextCLICall() (string, *vfs.CLISession) {
	p.mu.Lock()
	p.cliSessionSeen = ""
	driverType, input := p.DriverType, p.cliNewInput
	var session *vfs.CLISession
	if p.cliSession != nil && !p.cliSessionLost {
		s := *p.cliSession
		session = &s
	}
	p.mu.Unlock()
	if session == nil {
		return p.intentFor(driverType, false), nil
	}

	msg := cliContinueNote
	switch {
	case input != "" && session.Done:
		msg = input
	case input != "":
		msg += "\n\n[New input]\n" + input
	}
	if !llm.SupportsSessionFork(driverType) {
		// How cursor and qwen restore a session is not verified, so repeat the task.
		msg = p.Intent + "\n\n" + cliSameSessionNote + msg
	}
	return msg, session
}

// trackCLISession records the conversation a CLI reports. A session counts only
// once the CLI has produced something in it: before that there is nothing to
// continue, and the CLI may not have stored the request yet.
func (k *KernelImpl) trackCLISession(proc *Process, driverType string, evt map[string]any) {
	if !llm.IsCLIDriver(driverType) {
		return
	}
	if evt["type"] == "system" {
		if evt["subtype"] != "init" {
			return
		}
		id, _ := evt["session_id"].(string)
		if id == "" {
			id, _ = evt["thread_id"].(string)
		}
		proc.mu.Lock()
		proc.cliSessionSeen = id
		proc.mu.Unlock()
		return
	}

	proc.mu.Lock()
	id := proc.cliSessionSeen
	if id == "" {
		proc.mu.Unlock()
		return
	}
	proc.cliSessionSeen = ""
	s := vfs.CLISession{}
	if proc.cliSession != nil && !proc.cliSessionLost {
		s = *proc.cliSession // a continued or forked session keeps its totals
	}
	proc.cliSessionLost = false
	s.ID, s.Provider, s.DriverType, s.Fork, s.Done = id, proc.Provider, driverType, false, false
	proc.cliSession = &s
	proc.cliNewInput = ""
	proc.mu.Unlock()

	// Saved right away, so the session survives a daemon crash.
	if info, err := k.GetProcInfo(proc.PID); err == nil && info != nil {
		if err := SaveProcInfo(k.ResolveStepBaseDir(proc), *info); err != nil {
			log.Printf("[kernel] pid=%d: saving cli session: %v", proc.PID, err)
		}
	}
}

// finishCLICallLocked accounts for a completed answer. Caller holds p.mu.
func (p *Process) finishCLICallLocked(resp *llmResponse) {
	if p.cliSession == nil || p.cliSessionLost {
		return
	}
	s := *p.cliSession
	s.Done = true
	s.InputTokens += resp.InputTokens
	s.CachedInputTokens += resp.CachedInputTokens
	s.OutputTokens += resp.OutputTokens
	s.ReasoningTokens += resp.ReasoningTokens
	s.CostUSD += resp.CostUSD
	p.cliSession = &s
}

func (p *Process) clearCLISession() {
	p.mu.Lock()
	p.cliSession, p.cliSessionSeen, p.cliNewInput = nil, "", ""
	p.mu.Unlock()
}

// prepareCLISession drops a restored session that does not fit this instance.
// The driver type must be known. rewound means the resume starts before the
// last recorded step, which a CLI session cannot do.
func (p *Process) prepareCLISession(fork, rewound bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cliSession == nil {
		return
	}
	s := *p.cliSession
	s.Fork = s.Fork || fork
	if rewound || s.Provider != p.Provider || s.DriverType != p.DriverType ||
		(s.Fork && !llm.SupportsSessionFork(s.DriverType)) {
		p.cliSession, p.cliNewInput = nil, ""
		return
	}
	p.cliSession = &s
}

// restartLostCLISession handles ErrSessionUnavailable: the CLI did nothing, so
// the current step is repeated with the full task. Reports whether to retry.
// The session is not forgotten yet: if the repeat fails as well, the CLI itself
// may be at fault, and a later resume can still use it.
func (k *KernelImpl) restartLostCLISession(proc *Process, err error) bool {
	if !errors.Is(err, llm.ErrSessionUnavailable) {
		return false
	}
	proc.mu.Lock()
	retry := !proc.cliSessionLost
	proc.cliSessionLost, proc.resumed = true, true
	proc.mu.Unlock()
	if retry {
		k.emitCLIRestart(proc, fmt.Sprintf("could not reopen its earlier session (%v)", err))
	}
	return retry
}
