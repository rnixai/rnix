package kernel

import (
	"fmt"
	"log"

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
	msg := fmt.Sprintf("warning: provider %q runs its own tools; the tool restrictions (allowed %v, denied devices %v) do not apply to it",
		proc.Provider, proc.AllowedTools, denied)
	k.emitLog(proc, 0, types.LogWarning, msg, "")
	k.unenforcedToolsOnce.Do(func() { k.unenforcedToolsLogged = xsync.NewSyncMap[string, struct{}]() })
	if _, seen := k.unenforcedToolsLogged.LoadOrStore(msg, struct{}{}); !seen {
		log.Printf("[kernel] pid=%d %s", proc.PID, msg)
	}
}
