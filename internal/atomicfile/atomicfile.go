// Package atomicfile replaces files so that readers see either the old or the
// new content, never a partial one, even when several writers race.
package atomicfile

import (
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
)

// Create opens a new temporary file next to target. Every call gets its own
// name: with a shared one, two writers interleave into the same file and the
// rename publishes the mixture.
func Create(target string, perm os.FileMode) (*os.File, error) {
	var lastErr error
	for range 100 {
		name := fmt.Sprintf("%s.%d-%08x.tmp", target, os.Getpid(), rand.Uint32())
		f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		lastErr = err
	}
	return nil, lastErr
}

// WriteFile atomically replaces target with data.
func WriteFile(target string, data []byte, perm os.FileMode) error {
	f, err := Create(target, perm)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), target)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}

// Rewrite replaces the content of a user's file. Unlike WriteFile it keeps the
// permissions of an existing file and writes through a symlink. Where the file
// cannot be replaced (its directory is read-only, or it is a mount point or a
// device), it is written in place, without the all-or-nothing guarantee.
func Rewrite(target string, data []byte) error {
	if real, err := filepath.EvalSymlinks(target); err == nil {
		target = real
	}
	info, statErr := os.Stat(target)
	if statErr == nil && !info.Mode().IsRegular() {
		return os.WriteFile(target, data, 0o644)
	}
	if statErr == nil {
		// Replacing a file takes no write permission on the file itself.
		f, err := os.OpenFile(target, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		f.Close()
	}
	// A short name of its own: target's may already be as long as names can get.
	f, err := Create(filepath.Join(filepath.Dir(target), ".rnix"), 0o644)
	if err != nil {
		if statErr == nil && errors.Is(err, fs.ErrPermission) {
			return os.WriteFile(target, data, 0o644)
		}
		return err
	}
	defer os.Remove(f.Name()) // no-op once renamed
	_, err = f.Write(data)
	if err == nil && statErr == nil {
		err = f.Chmod(info.Mode().Perm())
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(f.Name(), target); err != nil {
		if statErr == nil {
			return os.WriteFile(target, data, 0o644)
		}
		return err
	}
	return nil
}
