package fs

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/internal/types"
)

// protectedHomePaths are credential stores under the home directory. Read may
// open files anywhere on the host, but not these.
var protectedHomePaths = []string{
	".ssh", ".gnupg", ".aws", ".azure", ".kube", ".docker/config.json",
	".config/gcloud", ".config/gh", ".netrc", ".git-credentials",
	".codex/auth.json", ".claude/.credentials.json",
}

// protection answers which host paths must not be handed to a model: credential
// stores, the rnix configuration and /proc (memory and environment of other
// processes). A process whose working directory lies inside such a directory was
// put there by the user and may read it.
type protection struct {
	roots   []string
	allowed []string // readable parts of protected roots
}

func newProtection(workDir string) protection {
	dirs := []string{"/proc"}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		for _, p := range protectedHomePaths {
			dirs = append(dirs, filepath.Join(home, filepath.FromSlash(p)))
		}
	}
	globalDir, _ := config.GlobalDir()
	if globalDir != "" {
		dirs = append(dirs, globalDir)
	}

	var p protection
	for _, dir := range dirs {
		if workDir != "" && isWithin(workDir, dir) {
			continue
		}
		roots := []string{dir}
		if real, err := filepath.EvalSymlinks(dir); err == nil && real != dir {
			roots = append(roots, real)
		}
		p.roots = append(p.roots, roots...)
		if dir == globalDir {
			// Skills and agents bring files that agents are meant to read.
			for _, root := range roots {
				p.allowed = append(p.allowed, filepath.Join(root, "skills"), filepath.Join(root, "agents"))
			}
		}
	}
	return p
}

// covers reports whether the absolute path abs is protected, without following
// symlinks.
func (p protection) covers(abs string) bool {
	within := func(dir string) bool { return isWithin(abs, dir) }
	return slices.ContainsFunc(p.roots, within) && !slices.ContainsFunc(p.allowed, within)
}

// check returns an error if hostPath, or what it links to, is protected.
func (p protection) check(op, hostPath string) error {
	abs, err := filepath.Abs(hostPath)
	if err != nil {
		return nil
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		real = abs // does not exist
	}
	if p.covers(abs) || p.covers(real) {
		return types.NewDriverError(op, "/dev/fs",
			fmt.Errorf("%s is protected: credential stores, the rnix configuration and /proc cannot be read with this tool", hostPath), types.ErrPermission)
	}
	return nil
}

func isWithin(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, string(filepath.Separator))+string(filepath.Separator))
}
