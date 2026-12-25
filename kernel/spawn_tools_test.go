package kernel

import (
	"slices"
	"strings"
	"testing"
)

// SpawnOpts.Tools narrows what a process may use and never widens it.
func TestSpawn_ToolsLimit(t *testing.T) {
	tests := map[string]struct {
		opts    SpawnOpts
		want    []string
		wantErr string
	}{
		"no limit":            {opts: SpawnOpts{}},
		"named tools only":    {opts: SpawnOpts{Tools: []string{"Read", "Grep", "Read"}}, want: []string{"Grep", "Read"}},
		"within the parent's": {opts: SpawnOpts{Tools: []string{"Read", "Bash"}, AllowedTools: []string{"Read"}, AllowedDevices: []string{"/dev/fs"}}, want: []string{"Read"}},
		"outside the parent's": {opts: SpawnOpts{Tools: []string{"Bash"}, AllowedTools: []string{"Read"}, AllowedDevices: []string{"/dev/fs"}},
			wantErr: "no overlap"},
		"one unknown name": {opts: SpawnOpts{Tools: []string{"Read", "Bash(git:*)"}}, wantErr: "unknown tools"},
		"empty list":       {opts: SpawnOpts{Tools: []string{}}, wantErr: "empty"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			k := newNormalizeKernel(t)
			tt.opts.SkipReasonLoop = true
			pid, err := k.Spawn("x", nil, tt.opts)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Spawn error = %v, want one containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			proc, _ := k.GetProcess(pid)
			got := slices.Sorted(slices.Values(proc.AllowedTools))
			if !slices.Equal(got, tt.want) {
				t.Errorf("AllowedTools = %v, want %v", got, tt.want)
			}
		})
	}
}
