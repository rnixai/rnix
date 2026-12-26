package kernel

import (
	"fmt"
	"log"

	"github.com/rnixai/rnix/drivers/llm"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/internal/xsync"
)

// warnUnenforcedTools reports that a process's tool restrictions do not reach
// its CLI provider. They govern the kernel's own devices; a CLI agent works
// with its built-in tools, limited only by its own permission settings. The
// event is per process, the daemon log line once per provider and tool list.
func (k *KernelImpl) warnUnenforcedTools(proc *Process) {
	if !proc.usesCLIDriver() {
		return
	}
	var denied []string
	for _, d := range proc.DeniedDevices {
		// Set by the kernel itself to stop recursive decomposition; it does not
		// express a restriction the user asked for.
		if d != "/dev/intent" {
			denied = append(denied, d)
		}
	}
	if len(proc.AllowedTools) == 0 && len(denied) == 0 {
		return
	}
	k.emitEvent(proc, "ToolRestrictionNotEnforced", map[string]any{
		"provider":       proc.Provider,
		"driver_type":    proc.driverType(),
		"allowed_tools":  proc.AllowedTools,
		"denied_devices": denied,
	}, nil, nil, 0)
	k.warnUnenforced(proc, fmt.Sprintf("warning: provider %q runs its own tools; the tool restrictions (allowed %v, denied devices %v) do not apply to it",
		proc.Provider, proc.AllowedTools, denied))
}

// cliMaxTurns returns the turn limit to pass to a provider of the given driver
// type. Only a CLI that runs its own agent loop takes one; the kernel counts
// the steps of all other providers itself.
func (p *Process) cliMaxTurns(driverType string) int {
	if !llm.SupportsMaxTurns(driverType) {
		return 0
	}
	return p.MaxSteps
}

// warnUnenforcedMaxSteps reports that a process's step limit has no effect: the
// CLI runs its own agent loop and has no option to limit it.
func (k *KernelImpl) warnUnenforcedMaxSteps(proc *Process) {
	if proc.MaxSteps <= 0 || !proc.usesCLIDriver() || llm.SupportsMaxTurns(proc.driverType()) {
		return
	}
	k.emitEvent(proc, "MaxStepsNotEnforced", map[string]any{
		"provider":    proc.Provider,
		"driver_type": proc.driverType(),
		"max_steps":   proc.MaxSteps,
	}, nil, nil, 0)
	k.warnUnenforced(proc, fmt.Sprintf("warning: provider %q cannot limit its turns; the limit of %d steps does not apply to it",
		proc.Provider, proc.MaxSteps))
}

// warnUnenforced logs msg to the process, and once to the daemon log.
func (k *KernelImpl) warnUnenforced(proc *Process, msg string) {
	k.emitLog(proc, 0, types.LogWarning, msg, "")
	k.unenforcedToolsOnce.Do(func() { k.unenforcedToolsLogged = xsync.NewSyncMap[string, struct{}]() })
	if _, seen := k.unenforcedToolsLogged.LoadOrStore(msg, struct{}{}); !seen {
		log.Printf("[kernel] pid=%d %s", proc.PID, msg)
	}
}
