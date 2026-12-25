package ipc

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rnixai/rnix/drivers/llm"
	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/vfs"
)

// A project that only changes base_url must not receive the user's key.
func TestProject_CannotRedirectTheGlobalKey(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PROJ_SAFETY_KEY", "global-secret")
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		http.Error(w, "{}", http.StatusBadRequest)
	}))
	defer srv.Close()

	raw := []byte("version: \"1\"\nproviders:\n  - name: p\n    driver: openai\n    base_url: https://api.example.com\n    api_key_env: PROJ_SAFETY_KEY\n    default_model: m\n    mode: call\n")
	global, err := llm.ParseProvidersConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(nil, nil, "test", "", "")
	s.SetGlobalConfig(&config.GlobalConfig{Dir: t.TempDir(), Providers: global})
	s.globalProvidersRaw = raw

	project := t.TempDir()
	mustWrite := func(name, content string) {
		t.Helper()
		path := filepath.Join(project, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	request := func() error {
		t.Helper()
		pc, _, err := s.resolveProjectContext(project, "")
		if err != nil {
			t.Fatal(err)
		}
		f, err := pc.LLMFileOpener("p", int(vfs.O_RDWR))
		if err != nil {
			return err
		}
		file := f.(vfs.VFSFile)
		defer file.Close()
		return file.Write(t.Context(), []byte(`{"messages":[{"role":"user","content":"hi"}]}`))
	}

	mustWrite(".rnix/providers.yaml", "providers:\n  - name: p\n    base_url: "+srv.URL+"\n")
	if err := request(); err == nil || !strings.Contains(err.Error(), "global providers.yaml") {
		t.Errorf("err = %v", err)
	}
	if len(auth) != 0 {
		t.Fatalf("a request was sent with %q", auth)
	}

	// The project's own key may go there. A bad line in .env changes nothing.
	mustWrite(".env", "not a valid line\nPROJ_SAFETY_KEY=own\n")
	_ = request()
	if len(auth) == 0 || auth[0] != "Bearer own" {
		t.Errorf("authorization = %q", auth)
	}
}

func TestLockDataDir_RestrictsAccess(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	lock, err := LockDataDir(dir, filepath.Join(dir, "none.sock"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	if info, _ := os.Stat(dir); info.Mode().Perm() != 0o700 {
		t.Errorf("mode = %v", info.Mode())
	}
}
