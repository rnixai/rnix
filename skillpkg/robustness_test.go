package skillpkg

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/skills"
)

func TestInstaller_RejectsUnsafeNames(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	dir := t.TempDir()
	inst := newSingleScopeInstaller(NewRegistryClient(srv.URL, srv.Client()), skills.NewSkillLoader([]string{dir}), dir)
	for _, name := range []string{"", ".", "..", "../x", "a/b", `a\b`, "/etc", ".hidden", "a..b", "a b", "a?x=1", "a#b", "-x", "a\nb"} {
		if _, err := inst.Install(name, InstallOpts{Force: true}); err == nil || !strings.Contains(err.Error(), "invalid skill name") {
			t.Errorf("Install(%q): err = %v", name, err)
		}
		if _, err := inst.Update(name, UpdateOpts{}); err == nil || !strings.Contains(err.Error(), "invalid skill name") {
			t.Errorf("Update(%q): err = %v", name, err)
		}
	}
	if requests != 0 {
		t.Errorf("%d requests were sent", requests)
	}
}

func TestInstaller_UpdateDoesNotDowngrade(t *testing.T) {
	dir := t.TempDir()
	loader := skills.NewSkillLoader([]string{dir})
	at := func(version string) *Installer {
		srv, _, _ := setupMockRegistryWithVersion(t, "test-skill", version)
		return newSingleScopeInstaller(NewRegistryClient(srv.URL, srv.Client()), loader, dir)
	}
	if _, err := at("1.10.0").Install("test-skill", InstallOpts{}); err != nil {
		t.Fatal(err)
	}
	old := at("1.9.0")
	res, err := old.Update("test-skill", UpdateOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Updated || res.NewVersion != "1.9.0" {
		t.Errorf("result = %+v", res)
	}
	if e, _ := singleScopeRegistry(old, dir).Get("test-skill"); e.Version != "1.10.0" {
		t.Errorf("installed version = %s", e.Version)
	}
	if res, err := old.Update("test-skill", UpdateOpts{Force: true}); err != nil || !res.Updated {
		t.Errorf("with Force: %+v, %v", res, err)
	}
}

func TestOlderVersion(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"1.0.0", "1.0.1", true}, {"1.0.1", "1.0.0", false}, {"1.9", "1.10", true}, {"v1.0", "1.0.0", false},
		{"1.0.0-rc.1", "1.0.0", true}, {"1.0.0", "1.0.0-rc.1", false}, {"1.0.0-rc.2", "1.0.0-rc.10", true},
		{"1.0.0+a", "1.0.0+b", false}, {"2024-old", "main", false}, {"main", "1.0.0", false},
	} {
		if got := olderVersion(tc.a, tc.b); got != tc.want {
			t.Errorf("olderVersion(%q, %q) = %v", tc.a, tc.b, got)
		}
	}
}

func TestVerify_ChecksumCase(t *testing.T) {
	data := []byte("x")
	sum := strings.TrimPrefix(checksumOf(data), "sha256:")
	c := NewRegistryClient("http://unused", nil)
	for _, checksum := range []string{sum, strings.ToUpper(sum), "sha256:" + strings.ToUpper(sum), "SHA256:" + sum, sum + "\n"} {
		if err := c.Verify(&SkillPackage{Name: "s", Checksum: checksum, Data: data}); err != nil {
			t.Errorf("%q: %v", checksum, err)
		}
	}
}

// A reader never sees a half-written registry, and a linked registry stays a link.
func TestLocalRegistry_SaveReplacesFile(t *testing.T) {
	dir := t.TempDir()
	reg := NewLocalRegistry(dir)
	if err := reg.Add(RegistryEntry{Name: "a", Version: "1"}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, registryFileName)
	before, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer before.Close()
	if err := reg.Add(RegistryEntry{Name: "b", Version: "1"}); err != nil {
		t.Fatal(err)
	}
	oldInfo, _ := before.Stat()
	newInfo, _ := os.Stat(path)
	if os.SameFile(oldInfo, newInfo) {
		t.Error("the registry was rewritten in place")
	}
}

func TestListAll_LinkedSkillAndUnreadableScope(t *testing.T) {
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
	if err := os.Symlink(filepath.Join(root, "gone"), filepath.Join(good, "dangling")); err != nil {
		t.Fatal(err)
	}
	scopes := []config.ScopePath{{Path: bad}, {Path: good}}
	inst := NewInstaller(nil, skills.NewSkillLoader([]string{bad, good}), scopes, scopes[1])
	entries, diag, err := inst.ListAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name != "linked" {
		t.Errorf("entries = %+v", entries)
	}
	if len(diag.Skipped) != 1 || diag.Skipped[0].Path != bad {
		t.Errorf("skipped = %+v", diag.Skipped)
	}
}
