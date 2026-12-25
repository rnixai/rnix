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

// checkWriteProtection returns an error if the file must not be written although
// it is inside the working directory. Both spellings of the path are checked: as
// given (absPath under root) and with symlinks resolved.
func checkWriteProtection(workDir, root, absPath, realRoot, realPath string) error {
	p := newProtection(workDir)
	if p.covers(absPath) || p.covers(realPath) {
		return types.NewDriverError("Write", "/dev/fs",
			fmt.Errorf("%s is protected: credential stores and the rnix configuration cannot be written with this tool", absPath), types.ErrPermission)
	}
	if configuresExecution(root, absPath) || configuresExecution(realRoot, realPath) {
		return types.NewDriverError("Write", "/dev/fs",
			fmt.Errorf("%s is protected: files in .rnix (except compose files), .git/hooks and .git/config decide which programs run and with what access. Tell the user what to change instead", absPath), types.ErrPermission)
	}
	return nil
}

// configuresExecution reports whether the file below root is rnix or git
// configuration that can start programs or widen an agent's access. Compose files
// are the exception: agents are asked to write them, and only the user runs them.
func configuresExecution(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	// Some filesystems ignore case.
	parts := strings.Split(strings.ToLower(rel), string(filepath.Separator))
	for i, part := range parts {
		rest := parts[i+1:]
		switch part {
		case ".rnix":
			compose := len(rest) == 1 && strings.HasPrefix(rest[0], "compose") &&
				(strings.HasSuffix(rest[0], ".yaml") || strings.HasSuffix(rest[0], ".yml"))
			if !compose {
				return true
			}
		case ".git":
			if len(rest) > 0 && (rest[0] == "hooks" || rest[0] == "config") {
				return true
			}
		}
	}
	return false
}

// followSymlinks resolves the symlinks in abs, including those of a path whose
// last parts, or whose link target, do not exist yet.
func followSymlinks(abs string) string {
	for range 40 { // limit for links that form a loop
		if real, err := filepath.EvalSymlinks(abs); err == nil {
			return real
		}
		// Split off the parts that do not exist.
		existing, rest := abs, ""
		for {
			if _, err := os.Lstat(existing); err == nil {
				break
			}
			parent := filepath.Dir(existing)
			if parent == existing {
				return abs
			}
			rest = filepath.Join(filepath.Base(existing), rest)
			existing = parent
		}
		if real, err := filepath.EvalSymlinks(existing); err == nil {
			return filepath.Join(real, rest)
		}
		target, err := os.Readlink(existing)
		if err != nil {
			return abs
		}
		if !filepath.IsAbs(target) {
			dir := filepath.Dir(existing)
			if real, err := filepath.EvalSymlinks(dir); err == nil {
				dir = real
			}
			target = filepath.Join(dir, target)
		}
		abs = filepath.Join(target, rest)
	}
	return abs
}
