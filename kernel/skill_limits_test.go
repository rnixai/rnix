package kernel

import (
	"testing"

	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

type toolsDriver []string

func (d toolsDriver) ToolDefs() []vfs.ToolDef {
	var defs []vfs.ToolDef
	for _, name := range d {
		defs = append(defs, vfs.ToolDef{Name: name})
	}
	return defs
}

func TestCheckDeclaredTools(t *testing.T) {
	reg := vfs.NewDeviceRegistry()
	factory := func(string, vfs.OpenFlag, string) (vfs.VFSFile, error) { return nil, nil }
	_ = reg.RegisterWithDriver("/dev/fs", factory, toolsDriver{"Read", "Write"})
	_ = reg.RegisterWithDriver("/dev/shell", factory, toolsDriver{"Bash"})
	k := NewKernel(vfs.NewVFS(reg), nil, nil)
	defer k.Shutdown()

	for name, c := range map[string]struct {
		limits    ChildLimits
		mounts    []string
		declared  []string
		wantError bool
	}{
		"unrestricted":              {ChildLimits{}, nil, []string{"Bash", "/dev/fs", "Complete"}, false},
		"tool allowed":              {ChildLimits{AllowedTools: []string{"Read"}, AllowedDevices: []string{"/dev/fs"}}, nil, []string{"Read", "Complete"}, false},
		"sibling tool":              {ChildLimits{AllowedTools: []string{"Read"}, AllowedDevices: []string{"/dev/fs"}}, nil, []string{"Write"}, true},
		"device grants more":        {ChildLimits{AllowedTools: []string{"Read"}, AllowedDevices: []string{"/dev/fs"}}, nil, []string{"/dev/fs"}, true},
		"device form of all tools":  {ChildLimits{AllowedTools: []string{"Read", "Write"}, AllowedDevices: []string{"/dev/fs"}}, nil, []string{"/dev/fs"}, false},
		"only devices are limited":  {ChildLimits{AllowedDevices: []string{"/dev/fs"}}, nil, []string{"Bash"}, true},
		"name on an allowed device": {ChildLimits{AllowedDevices: []string{"/dev/fs"}}, nil, []string{"Read"}, false},
		"denied device":             {ChildLimits{DeniedDevices: []string{"/dev/shell"}}, nil, []string{"Bash"}, true},
		"foreign MCP server":        {ChildLimits{}, nil, []string{"/mnt/mcp/9-other"}, true},
		"own MCP server":            {ChildLimits{}, []string{"/mnt/mcp/9-other"}, []string{"/mnt/mcp/9-other"}, false},
		"unknown":                   {ChildLimits{}, nil, []string{"Nope"}, true},
	} {
		proc := &Process{
			PID: types.PID(500), State: types.StateRunning, AllowedTools: c.limits.AllowedTools, AllowedDevices: c.limits.AllowedDevices,
			DeniedDevices: c.limits.DeniedDevices, MCPMounts: c.mounts,
		}
		k.AddProcess(proc)
		if err := k.CheckDeclaredTools(proc.PID, c.declared); (err != nil) != c.wantError {
			t.Errorf("%s: %v", name, err)
		}
		k.procTable.Delete(proc.PID)
	}
	if err := k.CheckDeclaredTools(501, []string{"Read"}); err == nil {
		t.Error("an unknown process passed")
	}
}
