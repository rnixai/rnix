package memory

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestStore_UnknownTargetIsRejected(t *testing.T) {
	dir := t.TempDir()
	s := NewMemoryStore(dir, "", DefaultMemoryConfig())
	if err := s.Add("memory", "keep me", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Add("project", "overwrites", ""); err == nil {
		t.Error("unknown target must be rejected")
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "MEMORY.md")); string(data) != "§keep me\n" {
		t.Errorf("MEMORY.md = %q", data)
	}
}

func TestProvider_RewriteKeepsMultiLineAndHandWrittenText(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "MEMORY.md")
	if err := os.WriteFile(path, []byte("# Notes\nby hand\n§first\nsecond line\n\n  indented\n§last\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	load := func() *FileMemoryProvider {
		p := NewFileMemoryProvider(dir, map[string]int{"memory": 4096})
		if err := p.Load(); err != nil {
			t.Fatal(err)
		}
		return p
	}
	want := []string{"# Notes\nby hand", "first\nsecond line\n\n  indented", "last"}
	p := load()
	if got := p.entriesSnapshot("memory"); !slices.Equal(got, want) {
		t.Fatalf("entries = %q, want %q", got, want)
	}
	if err := p.Add("memory", "new\nentry"); err != nil {
		t.Fatal(err)
	}
	if got := load().entriesSnapshot("memory"); !slices.Equal(got, append(want, "new\nentry")) {
		t.Errorf("after rewrite = %q", got)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600 kept", info.Mode().Perm())
	}
	files, _ := os.ReadDir(dir)
	for _, f := range files {
		if strings.Contains(f.Name(), ".tmp-") {
			t.Errorf("temp file left behind: %s", f.Name())
		}
	}
}

func TestProvider_FailedWriteKeepsOldFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	p := NewFileMemoryProvider(dir, map[string]int{"memory": 4096})
	if err := p.Add("memory", "old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := p.Add("memory", "new"); err == nil {
		t.Fatal("want write error")
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "MEMORY.md")); string(data) != "§old\n" {
		t.Errorf("MEMORY.md = %q, want the old content", data)
	}
}
