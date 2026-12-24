// Package atomicfile replaces files so that readers see either the old or the
// new content, never a partial one, even when several writers race.
package atomicfile

import (
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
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
