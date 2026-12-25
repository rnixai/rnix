//go:build unix

package atomicfile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRewrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, strings.Repeat("n", 250))
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o750); err != nil {
		t.Fatal(err)
	}
	reader, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if err := Rewrite(path, []byte("new")); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(path)
	if data, _ := os.ReadFile(path); string(data) != "new" || info.Mode().Perm() != 0o750 {
		t.Errorf("content %q, mode %v", data, info.Mode())
	}
	// The old file was replaced, not truncated and rewritten.
	buf := make([]byte, 8)
	if n, _ := reader.Read(buf); string(buf[:n]) != "old" {
		t.Errorf("a reader of the old file sees %q", buf[:n])
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("left over: %v", entries)
	}
	if os.Geteuid() == 0 {
		return // root ignores permissions
	}

	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	if err := Rewrite(path, []byte("in place")); err != nil {
		t.Errorf("writable file in a read-only directory: %v", err)
	}
	_ = os.Chmod(dir, 0o700)
	_ = os.Chmod(path, 0o400)
	if err := Rewrite(path, []byte("x")); err == nil {
		t.Error("replaced a read-only file")
	}
}
