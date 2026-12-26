package kernel

import (
	"fmt"
	"log"
	"slices"
	"strings"

	"github.com/rnixai/rnix/skills"
	"github.com/rnixai/rnix/vfs"
)

// orchestrationOnlyDevices lists the "orchestration-only" VFS devices: devices
// that exist solely to decompose/orchestrate intent and provide no concrete
// execution capability (filesystem, shell, memory, …).
//
// Single source of truth (Story 37.5). An ActionSpawn-derived child would
// otherwise inherit its parent's AllowedDevices verbatim; these devices are
// stripped so the child ends up with the same executable device set as an
// intent-decompose child (cmd/rnix/main.go SpawnFunc). This eliminates the
// deadlock where a child left with only /dev/intent lacks execution devices,
// hallucinates /dev/shell, spawns recursively, and trips the depth breaker.
//
// Extension point: append new orchestration-only devices here as they appear.
var orchestrationOnlyDevices = []string{"/dev/intent"}

// stripOrchestrationDevices returns a new slice with every orchestration-only
// device removed, preserving the order of the remaining (real) devices.
//
// It never mutates its input. When the result is empty it returns nil so that
// spawn.go treats opts.AllowedDevices as unset and falls through to the
// fail-open branch — matching the SpawnFunc semantics for intent children.
func stripOrchestrationDevices(devs []string) []string {
	var out []string
	for _, d := range devs {
		if !slices.Contains(orchestrationOnlyDevices, d) {
			out = append(out, d)
		}
	}
	return out
}

// unionDevices returns the de-duplicated union of a and b in a new slice,
// preserving first-seen order (all of a, then any of b not already present).
// Both inputs are de-duplicated, so the result is free of duplicates even if a
// itself contains repeats. Used to build an ActionSpawn child's DeniedDevices:
// the parent's existing blacklist is preserved AND the orchestration-only
// devices are added. This carries the same /dev/intent deny as cmd/rnix/main.go
// SpawnFunc but is strictly stronger — SpawnFunc hard-sets []string{"/dev/intent"}
// (intent children have no parent denylist to keep), whereas ActionSpawn also
// retains the parent's denies, blocking recursive orchestration without dropping
// inherited restrictions.
func unionDevices(a, b []string) []string {
	var out []string
	for _, d := range a {
		if !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	for _, d := range b {
		if !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	return out
}

// deviceRegistry returns the VFS device registry, or nil when no VFS is attached.
// SkipReasonLoop script-runner spawns run with a nil VFS; centralizing the nil
// check here lets every caller pass the result straight to expandDevicesToTools
// (which treats a nil registry as "no tools") without repeating the guard — keeps
// the nil-VFS invariant consistent with spawn.go's derivation path (Story 54.1
// review patch B).
func (k *KernelImpl) deviceRegistry() *vfs.DeviceRegistry {
	if k.vfs == nil {
		return nil
	}
	return k.vfs.DeviceRegistry()
}

// expandDevicesToTools expands a set of base device paths into the full list of
// tool names those devices expose (Story 54.1 — shared infrastructure for AC2 and
// AC4). It powers two backward-compatibility paths: expanding a legacy
// `allowed-tools: /dev/fs` declaration into [Read Write Edit Glob Grep], and
// rebuilding a persisted process's AllowedTools from its AllowedDevices on
// resume / load_suspended. MCP mount paths have dynamic, per-server tool names
// and yield NO base tool names here (callers keep the path in AllowedDevices).
//
// It mirrors collectFromDriver in toolgen.go: for each non-MCP, non-LLM device
// path it looks up the registered driver, asserts vfs.ToolDescriptor, and
// collects every ToolDef.Name. Names are de-duplicated (first-seen order) so
// overlapping devices do not inflate the list. Unknown paths, MCP mounts, LLM
// devices, and drivers without a ToolDescriptor are silently skipped. Returns
// nil for empty/nil input so callers can treat "no tools" and "unconstrained"
// identically.
func expandDevicesToTools(reg *vfs.DeviceRegistry, devices []string) []string {
	if reg == nil || len(devices) == 0 {
		return nil
	}
	var tools []string
	seen := make(map[string]struct{})
	for _, devPath := range devices {
		// MCP mounts expose dynamic tool names — keep them path-gated, not here.
		if strings.HasPrefix(devPath, mcpPathPrefix) {
			continue
		}
		// LLM devices are not user-invocable tools (mirror collectFromDriver).
		if strings.HasPrefix(devPath, "/dev/llm") {
			continue
		}
		driver, ok := reg.GetDriver(devPath)
		if !ok {
			continue // silently skip unknown paths
		}
		td, ok := driver.(vfs.ToolDescriptor)
		if !ok {
			continue
		}
		for _, def := range td.ToolDefs() {
			if _, dup := seen[def.Name]; dup {
				continue
			}
			seen[def.Name] = struct{}{}
			tools = append(tools, def.Name)
		}
	}
	return tools
}

// narrowTools intersects declared tool names with an allowed set. When nothing is
// left it falls back to the declared kernel meta tools (Complete, Agent, …),
// which no device backs and no parent constraint lists. An empty result means
// there is genuinely no overlap; callers must reject it, because an empty
// whitelist reads as "unrestricted".
func narrowTools(reg *vfs.DeviceRegistry, allowed, declared []string) []string {
	if out := intersectDevices(allowed, declared); len(out) > 0 {
		return out
	}
	roots := toolDeviceRoots(reg)
	var meta []string
	for _, t := range declared {
		if skills.IsKnownToolName(t) && roots[t] == "" {
			meta = append(meta, t)
		}
	}
	return meta
}

// restoreAllowedTools restores a process's tool-name whitelist from a persisted
// snapshot (Story 54.1, NFR87 — zero-break migration). When the snapshot carries
// an explicit AllowedTools it is used verbatim. Legacy snapshots predate the
// field and hold only AllowedDevices; for them the tool set is rebuilt by
// expanding the device whitelist so resume / daemon-restart revival keeps
// tool-level enforcement behaving exactly as the device-level enforcement did
// before this story. proc.AllowedDevices must already be restored when called.
func (k *KernelImpl) restoreAllowedTools(proc *Process, persisted []string) {
	if len(persisted) > 0 {
		proc.AllowedTools = append([]string(nil), persisted...)
		return
	}
	if len(proc.AllowedDevices) > 0 {
		proc.AllowedTools = expandDevicesToTools(k.deviceRegistry(), proc.AllowedDevices)
	}
}

// ChildLimits are the restrictions that whatever a process starts must inherit.
type ChildLimits struct {
	AllowedDevices []string
	AllowedTools   []string
	DeniedDevices  []string
}

// ChildLimits derives them for proc. Orchestration devices are not passed on: a
// process that holds nothing else starts unrestricted children by design.
func (k *KernelImpl) ChildLimits(proc *Process) ChildLimits {
	proc.mu.Lock()
	devices := slices.Clone(proc.AllowedDevices)
	tools := slices.Clone(proc.AllowedTools)
	denied := slices.Clone(proc.DeniedDevices)
	proc.mu.Unlock()

	childDevices := stripOrchestrationDevices(devices)
	childTools := intersectDevices(tools, expandDevicesToTools(k.deviceRegistry(), childDevices))
	if len(childTools) == 0 && len(childDevices) == len(devices) {
		// Nothing orchestration-only was stripped, so an empty intersection
		// means the parent holds only kernel meta tools. Empty would read as
		// "unrestricted" in the child — inherit the parent's list instead.
		childTools = tools
	}
	return ChildLimits{AllowedDevices: childDevices, AllowedTools: childTools, DeniedDevices: denied}
}

// splitMCPMounts separates the MCP mounts in a device whitelist from the
// devices that actually limit the process, see baseDeviceWhitelistActive.
func splitMCPMounts(allowed []string) (devices, mounts []string) {
	for _, dev := range allowed {
		if strings.HasPrefix(dev, mcpPathPrefix) {
			mounts = append(mounts, dev)
		} else {
			devices = append(devices, dev)
		}
	}
	return devices, mounts
}

// applyToolLimit narrows the limits in opts to opts.Tools.
func (k *KernelImpl) applyToolLimit(opts *SpawnOpts) error {
	if opts.Tools == nil {
		return nil
	}
	var tools, devices, unknown []string
	for _, name := range opts.Tools {
		t, d := k.normalizeDeclaredAllowedTools([]string{name})
		if len(t) == 0 && len(d) == 0 {
			unknown = append(unknown, name)
		}
		tools, devices = append(tools, t...), append(devices, d...)
	}
	if len(unknown) > 0 {
		return fmt.Errorf("spawn: unknown tools %q (use names such as Read, Bash; patterns like Bash(git:*) are not supported)", unknown)
	}
	if len(tools) == 0 { // an empty whitelist would mean "unrestricted"
		return fmt.Errorf("spawn: the list of allowed tools is empty")
	}
	slices.Sort(tools)
	slices.Sort(devices)
	tools, devices = slices.Compact(tools), slices.Compact(devices)
	if len(opts.AllowedTools) > 0 {
		if tools = narrowTools(k.deviceRegistry(), opts.AllowedTools, tools); len(tools) == 0 {
			return fmt.Errorf("spawn: tools %v have no overlap with parent constraint %v", opts.Tools, opts.AllowedTools)
		}
	}
	if parentDevices, _ := splitMCPMounts(opts.AllowedDevices); len(parentDevices) > 0 && len(devices) > 0 {
		if devices = intersectDevices(parentDevices, devices); len(devices) == 0 {
			return fmt.Errorf("spawn: tools %v have no overlap with parent constraint %v", opts.Tools, opts.AllowedDevices)
		}
	}
	opts.AllowedTools = tools
	if len(devices) > 0 {
		opts.AllowedDevices = devices
	}
	return nil
}

// normalizeDeclaredAllowedTools normalizes a skill/agent's declared allowed-tools
// values into two orthogonal projections. After Story 54.5 a declaration may use
// semantic tool names ("Read", "Bash", "IntentDecompose", …) instead of device
// paths, so the spawn/specialize paths must translate them:
//
//   - tools:   the authoritative tool-name whitelist (→ proc.AllowedTools, the
//     tool-level enforcement source of truth).
//   - devices: the device ROOTS those tools resolve to (→ proc.AllowedDevices,
//     used for routing, buildToolDefs presentation, and parent-constraint
//     intersection).
//
// Rules (dev-story implements — Story 54.5 Task 1):
//   - value is a device path (isDevicePath: /dev/ or /mnt/mcp/ prefix) →
//     devices += value;  tools += expandDevicesToTools([value])   (backward compat)
//   - value is a known tool name with a resolvable device root →
//     tools += value;    devices += deviceRoot(value)
//   - value is a known meta tool with no device (Complete / Agent …) → tools += value
//   - unknown value → skipped with a log line (lenient, mirrors loader tolerance).
//     When EVERY declared value is unknown both results are empty, which downstream
//     reads as "unrestricted" — callers must check for that (see Spawn).
//
// tools and devices are each de-duplicated.
//
// CRITICAL (设备根反查坑): the tool-name → device-root reverse lookup MUST iterate
// the registry via RangeDrivers and return the driver's registered device ROOT
// (e.g. /dev/intent), NOT toolMap[name].VFSPath which for multiplex devices carries
// the subpath (/dev/intent/decompose) and would break stripOrchestrationDevices.
func (k *KernelImpl) normalizeDeclaredAllowedTools(declared []string) (tools, devices []string) {
	if len(declared) == 0 {
		return nil, nil
	}
	reg := k.deviceRegistry()
	toolRoots := toolDeviceRoots(reg)

	seenTool := make(map[string]struct{}, len(declared))
	seenDev := make(map[string]struct{}, len(declared))
	addTool := func(t string) {
		if _, dup := seenTool[t]; dup {
			return
		}
		seenTool[t] = struct{}{}
		tools = append(tools, t)
	}
	addDev := func(d string) {
		if _, dup := seenDev[d]; dup {
			return
		}
		seenDev[d] = struct{}{}
		devices = append(devices, d)
	}

	for _, v := range declared {
		switch {
		case isDevicePathValue(v):
			// Backward compat: a declared device path passes straight through and
			// expands into its tool names (Story 54.1 expandDevicesToTools semantics).
			addDev(v)
			for _, t := range expandDevicesToTools(reg, []string{v}) {
				addTool(t)
			}
		case toolRoots[v] != "":
			// Semantic tool name backed by a VFS device: keep the tool name (the
			// authoritative whitelist) and add its device ROOT (routing / intersect).
			addTool(v)
			addDev(toolRoots[v])
		case skills.IsKnownToolName(v):
			// Known tool name with no device backing (kernel meta tool: Complete /
			// Agent / …). Tools-only — meta actions bypass VFS device enforcement.
			addTool(v)
		default:
			// Unknown value: skip (lenient, mirrors the loader's tolerance).
			log.Printf("[kernel] allowed-tools: ignoring unknown value %q", v)
		}
	}
	// Deterministic order: AllowedTools / AllowedDevices are whitelist sets
	// (enforcement gates by Contains, not position), but sorting keeps spawn output,
	// persisted snapshots, and tests stable regardless of declaration order or the
	// (map-based, unordered) RangeDrivers iteration — e.g. the agent union already
	// sorts tool names, which would otherwise surface /dev/shell before /dev/fs.
	slices.Sort(tools)
	slices.Sort(devices)
	return tools, devices
}

// isDevicePathValue reports whether an allowed-tools value is a legacy device-path
// form (/dev/ or /mnt/mcp/ prefix). Mirrors skills.isDevicePath; kept local so the
// two-line predicate does not force a skills export.
func isDevicePathValue(v string) bool {
	return strings.HasPrefix(v, "/dev/") || strings.HasPrefix(v, mcpPathPrefix)
}

// toolDeviceRoots builds a tool-name → device-ROOT reverse index by iterating the
// registry exactly as expandDevicesToTools / buildToolDefs do (RangeDrivers). For
// every non-LLM, non-MCP device whose driver is a vfs.ToolDescriptor it maps each
// ToolDef.Name to the driver's registered device ROOT — the RangeDrivers key (e.g.
// "/dev/intent"), NEVER devPath+def.Subpath ("/dev/intent/decompose"). Using the
// subpath form (as toolMap[name].VFSPath does) would make the resulting
// AllowedDevices entry miss stripOrchestrationDevices's "/dev/intent" comparison
// and break orchestration stripping (Story 54.5 设备根反查坑). First registration
// wins on name collisions. Returns an empty map for a nil registry (SkipReasonLoop
// nil-VFS spawns).
func toolDeviceRoots(reg *vfs.DeviceRegistry) map[string]string {
	index := make(map[string]string)
	if reg == nil {
		return index
	}
	reg.RangeDrivers(func(devPath string, driver any) bool {
		if strings.HasPrefix(devPath, "/dev/llm") || strings.HasPrefix(devPath, mcpPathPrefix) {
			return true
		}
		td, ok := driver.(vfs.ToolDescriptor)
		if !ok {
			return true
		}
		for _, def := range td.ToolDefs() {
			if _, dup := index[def.Name]; !dup {
				index[def.Name] = devPath
			}
		}
		return true
	})
	return index
}
