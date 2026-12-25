package main

import (
	"cmp"
	"os"
	"path/filepath"

	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

// composeScope tells the processes of one compose file from those of others:
// node names like "build" and intents taken from a template are not unique.
type composeScope struct {
	file       string // absolute path
	projectDir string
}

func newComposeScope(file string) composeScope {
	if abs, err := filepath.Abs(file); err == nil {
		file = abs
	}
	cwd, _ := os.Getwd()
	projectDir, _ := config.ProjectDir(cwd)
	return composeScope{file: file, projectDir: cmp.Or(projectDir, cwd)}
}

// owns reports whether p was started from this compose file. Processes of older
// versions did not record the file; for those the project has to match.
func (s composeScope) owns(p vfs.ProcInfo) bool {
	if p.ComposeNode == "" {
		return false
	}
	if p.ComposeFile != "" {
		return p.ComposeFile == s.file
	}
	return p.ProjectDir != "" && p.ProjectDir == s.projectDir
}

// only returns the processes started from this compose file.
func (s composeScope) only(procs []vfs.ProcInfo) []vfs.ProcInfo {
	var out []vfs.ProcInfo
	for _, p := range procs {
		if s.owns(p) {
			out = append(out, p)
		}
	}
	return out
}

// composeProcSucceeded reports whether p ended with success.
func composeProcSucceeded(p vfs.ProcInfo) bool {
	if p.State != types.StateDead && p.State != types.StateZombie {
		return false
	}
	if p.ExitCodeSet {
		return p.ExitCode == 0
	}
	return p.ExitReason == "" || p.ExitReason == "completed"
}
