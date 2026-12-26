package intent

import (
	"context"

	"github.com/rnixai/rnix/internal/types"
)

// KernelSpawner defines the kernel operations needed by the reconciler.
type KernelSpawner interface {
	SpawnIntent(ctx context.Context, node *IntentNode) (types.PID, error)
	Wait(pid types.PID) (ExitStatus, error)
	Kill(pid types.PID) error
}

// ProcessTracker is implemented by spawners whose processes outlive an
// interrupted execution, so that a later Execute can continue with them.
type ProcessTracker interface {
	// ProcessUUID returns the UUID of a process that SpawnIntent started, or "".
	ProcessUUID(pid types.PID) string
	// FindProcess returns the current PID of a process that has not ended.
	FindProcess(uuid string) (types.PID, bool)
	// AwaitProcess waits until the process has ended. found is false when there is
	// no such process and no record of how it ended, or when ctx is done.
	AwaitProcess(ctx context.Context, uuid string) (status ExitStatus, found bool)
	// KeepOnCancel reports whether the processes started under ctx stay when ctx
	// is cancelled, because their parent is being suspended and not killed.
	KeepOnCancel(ctx context.Context) bool
}

// ExitStatus records the exit status of an intent node execution.
type ExitStatus struct {
	Code   int
	Reason string
	Result string // F4: process's actual output, distinct from Reason (exit reason)
	Err    error
	// Permanent marks a failure that a new attempt would only repeat, such as a
	// reached step or token limit.
	Permanent bool
}
