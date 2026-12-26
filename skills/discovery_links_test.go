package skills

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDiscoverAll_LinkedSkillAndUnreadableDir(t *testing.T) {
	root := t.TempDir()
	good, bad, elsewhere := filepath.Join(root, "good"), filepath.Join(root, "bad"), filepath.Join(root, "src", "linked")
	for _, d := range []string{good, elsewhere} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(bad, nil, 0o644); err != nil { // a file where a directory should be
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(elsewhere, "SKILL.md"), []byte("---\nname: linked\ndescription: d\n---\nbody"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(good, "linked")); err != nil {
		t.Fatal(err)
	}
	dirs := []string{bad, good}
	found, err := NewSkillDiscovery(NewSkillLoader(dirs), dirs).DiscoverAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].Manifest.Name != "linked" {
		t.Errorf("found = %+v", found)
	}
}
