//go:build unix

package ipc

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSocketDir_MustBelongToTheUser(t *testing.T) {
	old := SocketPathOverride
	SocketPathOverride = ""
	t.Cleanup(func() { SocketPathOverride = old })
	t.Setenv("XDG_RUNTIME_DIR", "")

	cases := map[string]struct {
		prepare func(dir string) error
		ok      bool
	}{
		"missing": {func(string) error { return nil }, true},
		"own":     {func(dir string) error { return os.Mkdir(dir, 0o700) }, true},
		"writable by others": {func(dir string) error {
			if err := os.Mkdir(dir, 0o700); err != nil {
				return err
			}
			return os.Chmod(dir, 0o777)
		}, false},
		"symlink": {func(dir string) error { return os.Symlink(t.TempDir(), dir) }, false},
		"file":    {func(dir string) error { return os.WriteFile(dir, nil, 0o600) }, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			tmp, err := os.MkdirTemp("", "sd") // short: socket paths are limited
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(tmp) })
			t.Setenv("TMPDIR", tmp)
			sock := SocketPath()
			if err := c.prepare(filepath.Dir(sock)); err != nil {
				t.Fatal(err)
			}
			if _, err := Dial(sock); err == nil || strings.Contains(err.Error(), "only you can write to") == c.ok {
				t.Errorf("Dial: %v", err)
			}
			if err := PrepareSocket(sock); (err == nil) != c.ok {
				t.Errorf("PrepareSocket: %v", err)
			}
		})
	}
}
