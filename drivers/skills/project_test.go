package skills

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

func manage(t *testing.T, d *SkillManageDriver, projectDir, req string) error {
	t.Helper()
	f, err := SkillManageFileFactory(d)("", vfs.O_RDWR, projectDir)
	if err != nil {
		t.Fatal(err)
	}
	f.(vfs.ProjectConfigAware).SetProjectConfig(&config.ProjectConfig{ProjectDir: projectDir})
	f.(vfs.CallerProcessInfoAware).SetCallerProcessInfo(7, 0)
	return f.Write(context.Background(), []byte(req))
}

func TestSkillManage_WritesToTheCallersProject(t *testing.T) {
	d := NewProjectSkillManageDriver(nil)
	for _, name := range []string{"one", "two"} {
		dir := t.TempDir()
		req := `{"action":"create","name":"` + name + `","description":"d","body":"b"}`
		if err := manage(t, d, dir, req); err == nil {
			t.Error("created a skill outside a project")
		}
		if err := os.Mkdir(filepath.Join(dir, ".rnix"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := manage(t, d, dir, req); err != nil {
			t.Fatal(err)
		}
		entries, _ := os.ReadDir(filepath.Join(dir, ".rnix", "skills"))
		if len(entries) != 1 || entries[0].Name() != name {
			t.Errorf("project %s has %v", name, entries)
		}
	}
}

func TestSkillManage_ChecksTheCallersTools(t *testing.T) {
	d := NewProjectSkillManageDriver(func(pid types.PID, tools []string) error {
		if pid != 7 {
			t.Errorf("checked process %d", pid)
		}
		for _, tool := range tools {
			if tool != "Read" {
				return errors.New(tool + " is not allowed")
			}
		}
		return nil
	})
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".rnix"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := manage(t, d, dir, `{"action":"create","name":"a","description":"d","allowed_tools":"Read Bash","body":"b"}`); err == nil || !strings.Contains(err.Error(), "Bash") {
		t.Errorf("err = %v, want Bash refused", err)
	}
	if err := manage(t, d, dir, `{"action":"create","name":"a","description":"d","allowed_tools":"Read","body":"b"}`); err != nil {
		t.Error(err)
	}
}
