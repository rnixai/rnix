package kernel

import (
	"strings"
	"testing"
)

// A process without any restriction still reaches only its own MCP servers.
func TestMCP_ForeignMountIsRefused(t *testing.T) {
	k := newSpawnTestKernel(t, newSpawnMockMountManager())
	call := func(p *Process, path string) error {
		_, err := k.executeVFSTool(p, llmToolCall{ID: "1", Name: path, Input: map[string]any{}}, toolMapping{Type: "vfs", VFSPath: path})
		return err
	}
	refused := func(err error) bool {
		return err != nil && strings.Contains(err.Error(), "permission denied: MCP server")
	}

	const foreign = "/mnt/mcp/7-github/tools/delete-repo"
	unrestricted := &Process{PID: 9001}
	if err := call(unrestricted, foreign); !refused(err) {
		t.Errorf("foreign mount: %v", err)
	}
	if err := call(unrestricted, "/mnt/mcp/../mcp/7-github/tools/x"); !refused(err) {
		t.Errorf("foreign mount with dots: %v", err)
	}
	owner := &Process{PID: 7, MCPMounts: []string{"/mnt/mcp/7-github"}}
	if err := call(owner, foreign); refused(err) {
		t.Errorf("own mount: %v", err)
	}
	child := &Process{PID: 9002, AllowedDevices: []string{"/mnt/mcp/7-github"}}
	if err := call(child, foreign); refused(err) {
		t.Errorf("inherited mount: %v", err)
	}
}
