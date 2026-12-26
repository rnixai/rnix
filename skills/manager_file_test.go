package skills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPatch_KeepsTheWholeFrontmatter(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	front := "---\nname: s\ndescription: d # note\nlicense: MIT\nmetadata:\n  author: me\nsearch_hint: find me\nsynergy:\n  - with: other\n    instruction: both\n---\n"
	if err := os.WriteFile(path, []byte(front+"\nold\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := NewSkillManager(dir).Patch("s", "new body", nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != front+"\nnew body\n" {
		t.Errorf("file is now:\n%s", got)
	}
}

func TestCreate_StoresWhatWasGiven(t *testing.T) {
	dir := t.TempDir()
	mgr := NewSkillManager(dir)
	loader := NewSkillLoader([]string{dir})
	for i, desc := range []string{
		"plain text", "`code` first", "@mention", "- item", "? question", "%x", "a: b # c", `say "hi" \ done`,
		"two\nlines\tand a tab", "true", "NULL", "123", "1.5e3", "2026-01-02", "~", "= x", " padded ", "中文说明", "---", "!tag", "[a, b]",
	} {
		name := "s" + string(rune('a'+i))
		if err := mgr.Create(name, desc, "Read\n  Bash", "body", nil); err != nil {
			t.Errorf("%q: %v", desc, err)
			continue
		}
		got, err := loader.LoadFull(name)
		if err != nil {
			t.Errorf("%q: created but does not load: %v", desc, err)
			continue
		}
		if got.Manifest.Description != desc || strings.Join(got.Manifest.AllowedTools(), ",") != "Read,Bash" {
			t.Errorf("%q: loaded as %+v", desc, got.Manifest)
		}
	}
}

func TestDelete_DotIsNotASkill(t *testing.T) {
	dir := t.TempDir()
	mgr := NewSkillManager(dir)
	if err := mgr.Create("keep", "d", "", "b", nil); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Delete("."); err == nil {
		t.Error(`Delete(".") succeeded`)
	}
	if _, err := os.Stat(filepath.Join(dir, "keep", "SKILL.md")); err != nil {
		t.Errorf("other skills are gone: %v", err)
	}
}
