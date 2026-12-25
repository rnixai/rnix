package skills

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestLoad_ForeignFrontmatter(t *testing.T) {
	for name, tc := range map[string]struct {
		frontmatter string
		tools       []string
	}{
		"list":         {"---\nallowed-tools:\n  - Read\n  - Bash(git add:*)\n", []string{"Read", "Bash(git add:*)"}},
		"commas":       {"---\nallowed-tools: Read, Write,Bash(git add:*)\n", []string{"Read", "Write", "Bash(git add:*)"}},
		"spaces":       {"---\nallowed-tools: Read Write\n", []string{"Read", "Write"}},
		"metadata":     {"---\nmetadata:\n  version: 1.0\n  tags: [a, b]\n  nested: {k: v}\n  author: me\n", nil},
		"odd metadata": {"---\nmetadata: [a, b]\n", nil},
		"BOM":          {"\xef\xbb\xbf---\nallowed-tools: Read\n", []string{"Read"}},
	} {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "s"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "s", "SKILL.md"), []byte(tc.frontmatter+"name: s\ndescription: d\n---\nbody\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		info, err := NewSkillLoader([]string{dir}).LoadFull("s")
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got := info.Manifest.AllowedTools(); !slices.Equal(got, tc.tools) {
			t.Errorf("%s: tools = %q, want %q", name, got, tc.tools)
		}
		if name == "metadata" && (info.Manifest.Metadata["author"] != "me" || info.Manifest.Metadata["tags"] != `["a","b"]`) {
			t.Errorf("metadata = %q", info.Manifest.Metadata)
		}
	}
}
