package skillpkg

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/rnixai/rnix/skills"
)

func TestInstaller_Install_Fresh(t *testing.T) {
	srv, _, _ := setupMockRegistry(t, "test-skill")
	dir := t.TempDir()

	client := NewRegistryClient(srv.URL, srv.Client())
	skillLoader := skills.NewSkillLoader([]string{dir})
	installer := newSingleScopeInstaller(client, skillLoader, dir)
	registry := singleScopeRegistry(installer, dir)

	result, err := installer.Install("test-skill", InstallOpts{})
	if err != nil {
		t.Fatalf("Install failed: %v", err)
	}
	if result.Name != "test-skill" {
		t.Errorf("expected name 'test-skill', got %q", result.Name)
	}
	if result.Version != "1.0.0" {
		t.Errorf("expected version '1.0.0', got %q", result.Version)
	}
	if !result.Fresh {
		t.Error("expected fresh install")
	}

	// Verify SKILL.md exists on disk
	skillPath := filepath.Join(dir, "test-skill", "SKILL.md")
	if _, err := os.Stat(skillPath); err != nil {
		t.Fatalf("SKILL.md not found after install: %v", err)
	}

	// Verify registry entry
	entry, err := registry.Get("test-skill")
	if err != nil {
		t.Fatalf("registry Get failed: %v", err)
	}
	if entry.Version != "1.0.0" {
		t.Errorf("expected registry version '1.0.0', got %q", entry.Version)
	}
	if entry.Source != "community" {
		t.Errorf("expected source 'community', got %q", entry.Source)
	}
}

func TestInstaller_Install_AlreadyInstalled(t *testing.T) {
	srv, _, _ := setupMockRegistry(t, "test-skill")
	dir := t.TempDir()

	client := NewRegistryClient(srv.URL, srv.Client())
	skillLoader := skills.NewSkillLoader([]string{dir})
	installer := newSingleScopeInstaller(client, skillLoader, dir)

	// First install
	_, err := installer.Install("test-skill", InstallOpts{})
	if err != nil {
		t.Fatalf("First install failed: %v", err)
	}

	// Second install without force
	_, err = installer.Install("test-skill", InstallOpts{})
	if err == nil {
		t.Fatal("expected AlreadyInstalledError")
	}
	if _, ok := err.(*AlreadyInstalledError); !ok {
		t.Fatalf("expected *AlreadyInstalledError, got %T: %v", err, err)
	}
}

func TestInstaller_Install_ForceOverwrite(t *testing.T) {
	srv, _, _ := setupMockRegistry(t, "test-skill")
	dir := t.TempDir()

	client := NewRegistryClient(srv.URL, srv.Client())
	skillLoader := skills.NewSkillLoader([]string{dir})
	installer := newSingleScopeInstaller(client, skillLoader, dir)

	// First install
	_, err := installer.Install("test-skill", InstallOpts{})
	if err != nil {
		t.Fatalf("First install failed: %v", err)
	}

	// Force install
	result, err := installer.Install("test-skill", InstallOpts{Force: true})
	if err != nil {
		t.Fatalf("Force install failed: %v", err)
	}
	if result.Fresh {
		t.Error("expected not fresh (overwrite)")
	}
}

func TestInstaller_Install_VerificationFailure(t *testing.T) {
	tarData := createTestTarGz(t, "bad-skill")

	mux := http.NewServeMux()
	mux.HandleFunc("/packages/bad-skill/latest.yaml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/yaml")
		fmt.Fprint(w, `version: "1.0.0"
checksum: "sha256:0000000000000000000000000000000000000000000000000000000000000000"
`)
	})
	mux.HandleFunc("/packages/bad-skill/1.0.0.tar.gz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/gzip")
		w.Write(tarData)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	client := NewRegistryClient(srv.URL, srv.Client())
	skillLoader := skills.NewSkillLoader([]string{dir})
	installer := newSingleScopeInstaller(client, skillLoader, dir)

	_, err := installer.Install("bad-skill", InstallOpts{})
	if err == nil {
		t.Fatal("expected verification error")
	}

	// Verify the skill directory was cleaned up (rollback)
	skillDir := filepath.Join(dir, "bad-skill")
	if _, statErr := os.Stat(skillDir); !os.IsNotExist(statErr) {
		t.Error("expected skill directory to be removed after verification failure")
	}
}

// brokenRegistry serves a checksummed package whose SKILL.md cannot be loaded.
func brokenRegistry(t *testing.T, name string) *RegistryClient {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	body := []byte("no frontmatter here")
	if err := tw.WriteHeader(&tar.Header{Name: "SKILL.md", Mode: 0o644, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	_ = gw.Close()
	data := buf.Bytes()
	mux := http.NewServeMux()
	mux.HandleFunc("/packages/"+name+"/latest.yaml", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "version: \"2.0.0\"\nchecksum: %q\n", checksumOf(data))
	})
	mux.HandleFunc("/packages/"+name+"/2.0.0.tar.gz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(data) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return NewRegistryClient(srv.URL, srv.Client())
}

func dirNames(t *testing.T, dir string) (names []string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	return names
}

func TestInstaller_Install_SkillLoaderValidation(t *testing.T) {
	dir := t.TempDir()
	installer := newSingleScopeInstaller(brokenRegistry(t, "test-skill"), skills.NewSkillLoader([]string{dir}), dir)
	if _, err := installer.Install("test-skill", InstallOpts{}); err == nil {
		t.Fatal("expected validation error")
	}
	if got := dirNames(t, dir); len(got) != 0 {
		t.Errorf("failed install left %v behind", got)
	}
}

// A failed upgrade must leave the installed version and the user's files alone;
// a successful one replaces shipped files and keeps the user's.
func TestInstaller_UpgradeNeverLosesFiles(t *testing.T) {
	srv, _, _ := setupMockRegistry(t, "test-skill")
	dir := t.TempDir()
	loader := skills.NewSkillLoader([]string{dir})
	good := newSingleScopeInstaller(NewRegistryClient(srv.URL, srv.Client()), loader, dir)
	if _, err := good.Install("test-skill", InstallOpts{}); err != nil {
		t.Fatal(err)
	}
	notes := filepath.Join(dir, "test-skill", "local", "notes.md")
	skillMD := filepath.Join(dir, "test-skill", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(notes), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(notes, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(skillMD)

	bad := newSingleScopeInstaller(brokenRegistry(t, "test-skill"), loader, dir)
	if _, err := bad.Install("test-skill", InstallOpts{Force: true}); err == nil {
		t.Fatal("expected validation error")
	}
	check := func(when string) {
		t.Helper()
		if after, _ := os.ReadFile(skillMD); !bytes.Equal(after, before) {
			t.Errorf("%s: SKILL.md = %q", when, after)
		}
		if got, _ := os.ReadFile(notes); string(got) != "mine" {
			t.Errorf("%s: user file = %q", when, got)
		}
		if got := dirNames(t, dir); len(got) != 1 {
			t.Errorf("%s: directories = %v", when, got)
		}
	}
	check("after failed upgrade")
	if err := os.WriteFile(skillMD, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := good.Install("test-skill", InstallOpts{Force: true}); err != nil {
		t.Fatal(err)
	}
	check("after successful upgrade")
}

func TestInstaller_Install_NotFoundInRegistry(t *testing.T) {
	srv, _, _ := setupMockRegistry(t, "test-skill")
	dir := t.TempDir()

	client := NewRegistryClient(srv.URL, srv.Client())
	skillLoader := skills.NewSkillLoader([]string{dir})
	installer := newSingleScopeInstaller(client, skillLoader, dir)

	_, err := installer.Install("nonexistent-skill", InstallOpts{})
	if err == nil {
		t.Fatal("expected error for nonexistent skill")
	}
}
