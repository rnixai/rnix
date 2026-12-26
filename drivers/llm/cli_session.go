package llm

import (
	"errors"
	"fmt"

	"github.com/rnixai/rnix/vfs"
)

// SupportsSessionFork reports whether the CLI can branch off a stored
// conversation without changing the original.
func SupportsSessionFork(driverType string) bool {
	return driverType == DriverClaudeCLI || driverType == DriverCodexCLI
}

// SupportsMaxTurns reports whether the CLI can limit how many turns its agent
// loop takes (LLMRequest.MaxTurns).
func SupportsMaxTurns(driverType string) bool {
	return driverType == DriverClaudeCLI || driverType == DriverQwenCLI
}

// opensSession reports whether evt shows that the CLI got past loading the
// conversation. Hook notices and error lines can come before that.
func opensSession(evt StreamEvent) bool {
	switch evt.Type {
	case "error", "malformed", "item":
		return false
	case "system":
		sub, _ := evt.Data["subtype"].(string)
		return sub == "init"
	}
	return true
}

// sessionError marks err as ErrSessionUnavailable when a run that should have
// continued a conversation ended before opening it. The wording differs between
// CLIs and versions, so this relies on what the CLI did, not on what it said.
// Failures with a known cause say nothing about the session and stay as they are.
func sessionError(session *vfs.CLISession, opened bool, err error) error {
	if session == nil || opened || err == nil || IsRateLimited(err) {
		return err
	}
	for _, known := range []error{ErrAuth, ErrLoginRequired, ErrContextLength, ErrModelNotFound, ErrTimeout, ErrTransient, ErrMaxTurns} {
		if errors.Is(err, known) {
			return err
		}
	}
	return fmt.Errorf("%w: %v", ErrSessionUnavailable, err)
}

// sessionCost turns the session total reported by claude into this run's cost.
func sessionCost(session *vfs.CLISession, total float64) float64 {
	if session == nil || total < session.CostUSD {
		return total
	}
	return total - session.CostUSD
}
