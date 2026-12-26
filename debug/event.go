package debug

import (
	"time"

	"github.com/rnixai/rnix/internal/types"
)

// EmitEvent sends a SyscallEvent to a DebugChan without blocking. A full buffer
// makes room by dropping its oldest events, so that somebody who attaches later
// sees the most recent ones; the number dropped is returned. A channel must have
// only one sender at a time. A nil channel is a no-op.
func EmitEvent(ch chan types.SyscallEvent, event types.SyscallEvent) (dropped int) {
	if ch == nil {
		return 0
	}
	for {
		select {
		case ch <- event:
			return dropped
		default:
		}
		if cap(ch) == 0 {
			return dropped + 1
		}
		select {
		case <-ch:
			dropped++
		default: // the receiver made room
		}
	}
}

// NewEvent constructs a SyscallEvent populated with entry-side fields.
// Timestamp is computed as the elapsed time since the process was created.
// Result, Err, and Duration are left at their zero values for the caller
// to fill via CompleteEvent after the syscall returns.
func NewEvent(pid types.PID, createdAt time.Time, syscall string, args map[string]any) types.SyscallEvent {
	return types.SyscallEvent{
		Timestamp: time.Since(createdAt),
		PID:       pid,
		Syscall:   syscall,
		Args:      args,
	}
}

// CompleteEvent fills the exit-side fields of a SyscallEvent: Result, Err,
// and Duration. Call this after the syscall returns, passing the wall-clock
// duration measured by the caller (typically time.Since(start)).
func CompleteEvent(event *types.SyscallEvent, result any, err error, duration time.Duration) {
	event.Result = result
	event.Err = err
	event.Duration = duration
}
