package kernel

import (
	"fmt"
	"slices"
	"strings"

	"github.com/rnixai/rnix/internal/types"
)

// CheckDeclaredTools returns an error if process pid may not itself use one of the
// declared tools (tool names or device paths). It guards what a process writes
// into a skill, and follows the rules of executeVFSTool.
func (k *KernelImpl) CheckDeclaredTools(pid types.PID, declared []string) error {
	proc, ok := k.GetProcess(pid)
	if !ok {
		return fmt.Errorf("calling process %d not found", pid)
	}
	proc.mu.Lock()
	allowedTools := slices.Clone(proc.AllowedTools)
	allowedDevices := slices.Clone(proc.AllowedDevices)
	deniedDevices := slices.Clone(proc.DeniedDevices)
	mounts := slices.Clone(proc.MCPMounts)
	proc.mu.Unlock()

	for _, value := range declared {
		tools, devices := k.normalizeDeclaredAllowedTools([]string{value})
		if len(tools) == 0 && len(devices) == 0 {
			return fmt.Errorf("unknown tool %q", value)
		}
		for _, device := range devices {
			for _, denied := range deniedDevices {
				if device == denied || strings.HasPrefix(device, denied+"/") {
					return fmt.Errorf("%q is blocked for this process", value)
				}
			}
			switch {
			case strings.HasPrefix(device, mcpPathPrefix):
				if !deviceAllowed(device, allowedDevices) && !deviceAllowed(device, mounts) {
					return fmt.Errorf("MCP server %s is not available to this process", device)
				}
			case toolWhitelistActive(allowedTools):
				if len(tools) == 0 { // a device without tools: nothing to compare
					return fmt.Errorf("%q is not in this process's allowed tools %v", value, allowedTools)
				}
				for _, tool := range tools {
					if !slices.Contains(allowedTools, tool) {
						return fmt.Errorf("%q is not in this process's allowed tools %v", tool, allowedTools)
					}
				}
			case baseDeviceWhitelistActive(allowedDevices):
				if !deviceAllowed(device, allowedDevices) {
					return fmt.Errorf("%q is not in this process's allowed devices %v", value, allowedDevices)
				}
			}
		}
	}
	return nil
}
