package fs

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rnixai/rnix/vfs"
)

func writeVia(t *testing.T, workDir, path, content string) error {
	t.Helper()
	f, err := FileFactory()("/"+path, vfs.O_WRONLY, workDir)
	if err != nil {
		return err
	}
	defer f.Close()
	data, _ := json.Marshal(map[string]string{"content": content})
	return f.Write(context.Background(), data)
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skip(err)
	}
}

func TestWrite_SymlinksCannotLeaveTheWorkingDirectory(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	victim := filepath.Join(outside, "victim.txt")
	if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	symlink(t, outside, filepath.Join(dir, "d"))
	symlink(t, victim, filepath.Join(dir, "f"))
	symlink(t, filepath.Join(outside, "new.txt"), filepath.Join(dir, "dangling"))
	for _, p := range []string{"d/victim.txt", "d/sub/new.txt", "f", "dangling"} {
		if err := writeVia(t, dir, p, "x"); err == nil || !strings.Contains(err.Error(), "outside sandbox") {
			t.Errorf("%s: err = %v", p, err)
		}
	}
	entries, _ := os.ReadDir(outside)
	if data, _ := os.ReadFile(victim); string(data) != "keep" || len(entries) != 1 {
		t.Errorf("outside changed: %q, %v", data, entries)
	}

	// Links that stay inside keep working, also when the directory itself is one.
	if err := os.WriteFile(filepath.Join(dir, "real.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	symlink(t, "real.txt", filepath.Join(dir, "alias.txt"))
	link := filepath.Join(t.TempDir(), "wd")
	symlink(t, dir, link)
	if err := writeVia(t, link, "alias.txt", "b"); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "real.txt")); string(data) != "b" {
		t.Errorf("real.txt = %q", data)
	}
	if fi, _ := os.Lstat(filepath.Join(dir, "alias.txt")); fi.Mode()&os.ModeSymlink == 0 {
		t.Error("the symlink was replaced by a file")
	}
}

func TestWrite_ExecutionConfigIsProtected(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".rnix"), 0o755); err != nil {
		t.Fatal(err)
	}
	symlink(t, ".rnix", filepath.Join(dir, "cfg"))
	for _, p := range []string{".rnix/mcp.yaml", ".rnix/agents/a/agent.yaml", "sub/.rnix/providers.yaml", "cfg/mcp.yaml",
		".git/hooks/pre-commit", ".git/config", ".RNIX/mcp.yaml", "x/../.rnix/mcp.yaml"} {
		if err := writeVia(t, dir, p, "x"); err == nil || !strings.Contains(err.Error(), "protected") {
			t.Errorf("%s: err = %v", p, err)
		}
	}
	for _, p := range []string{".rnix/compose.yaml", ".rnixrc", ".github/workflows/ci.yml", ".gitignore", "a/config"} {
		if err := writeVia(t, dir, p, "x"); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
}

func TestWrite_CredentialsInHomeAreProtected(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if err := writeVia(t, home, ".ssh/authorized_keys", "x"); err == nil {
		t.Error("wrote into ~/.ssh")
	}
	if err := writeVia(t, home, "notes.txt", "x"); err != nil {
		t.Error(err)
	}
}
