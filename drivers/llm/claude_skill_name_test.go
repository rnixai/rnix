package llm

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPrepareClaudeSkillsBundle_NameStaysInside(t *testing.T) {
	project, src := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(project, ".rnix"), 0o700); err != nil {
		t.Fatal(err)
	}
	var skills []Skill
	for _, name := range []string{"good", "../../../../escaped", "..", ".", "", "a/b"} {
		skills = append(skills, Skill{Name: name, Body: "b", Dir: src})
	}
	root, err := prepareClaudeSkillsBundle(project, skills)
	if err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(filepath.Join(root, ".claude", "skills"))
	if len(entries) != 1 || entries[0].Name() != "good" {
		t.Errorf("bundle contains %v, want only good", entries)
	}
	_ = filepath.WalkDir(project, func(path string, d os.DirEntry, err error) error {
		if err == nil && d.Name() == "escaped" {
			t.Errorf("link created at %s", path)
		}
		return nil
	})
}
