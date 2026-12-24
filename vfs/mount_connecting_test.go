package vfs

import (
	"context"
	"testing"
	"time"
)

// One slow MCP server must not block listing, mounting or using the others.
func TestMountManager_SlowConnectDoesNotBlockOthers(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	mm := NewMountManager(NewDeviceRegistry(), func(cfg MCPConfig) (MCPTransport, error) {
		if cfg.Command != "slow" {
			return &mockMCPTransport{}, nil
		}
		return &mockMCPTransport{connectFn: func(context.Context) error {
			close(entered)
			<-release
			return nil
		}}, nil
	})
	slowDone := make(chan error, 1)
	go func() { slowDone <- mm.Mount("/dev/mcp/slow", MCPConfig{Command: "slow"}) }()
	<-entered

	others := make(chan []MCPMount, 1)
	go func() {
		if err := mm.Mount("/dev/mcp/fast", MCPConfig{Command: "fast"}); err != nil {
			t.Error(err)
		}
		others <- mm.ListMounts()
	}()
	select {
	case mounts := <-others:
		got := map[string]MCPStatus{}
		for _, m := range mounts {
			got[m.Path] = m.Status
		}
		if got["/dev/mcp/slow"] != MCPStatusConnecting || got["/dev/mcp/fast"] != MCPStatusConnected {
			t.Errorf("statuses = %v", got)
		}
	case <-time.After(5 * time.Second):
		t.Error("ListMounts blocked behind a connecting server")
	}
	close(release)
	if err := <-slowDone; err != nil {
		t.Fatal(err)
	}
	for _, m := range mm.ListMounts() {
		if m.Status != MCPStatusConnected {
			t.Errorf("%s = %v after connect", m.Path, m.Status)
		}
	}
}
