package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// A key that lives only in the project .env is what a spawn uses
// (ipc/server_spawn.go loads it per spawn). doctor must see it too, instead of
// reporting "required environment variable ... is not set".
func TestDoctor_KeyFromProjectDotenv(t *testing.T) {
	cfgHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("DOCTOR_DOTENV_TEST_KEY", "")
	t.Setenv("RNIX_ENV", "")
	if err := os.MkdirAll(filepath.Join(cfgHome, "rnix"), 0o755); err != nil {
		t.Fatal(err)
	}
	providers := "version: \"1\"\ndefault_provider: p\nproviders:\n- name: p\n  driver: openai\n  default_model: m\n  base_url: http://127.0.0.1:1\n  api_key_env: DOCTOR_DOTENV_TEST_KEY\n"
	if err := os.WriteFile(filepath.Join(cfgHome, "rnix", "providers.yaml"), []byte(providers), 0o644); err != nil {
		t.Fatal(err)
	}
	proj := t.TempDir()
	if err := os.MkdirAll(filepath.Join(proj, ".rnix"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, ".env"), []byte("DOCTOR_DOTENV_TEST_KEY=secret-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(proj)

	savedJSON, savedProvider := flagJSON, doctorProvider
	defer func() { flagJSON, doctorProvider = savedJSON, savedProvider }()
	flagJSON, doctorProvider = false, "p"

	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetContext(context.Background())
	exitCode = 0
	if err := runDoctor(cmd, nil); err != nil {
		t.Fatalf("runDoctor: %v", err)
	}
	out := buf.String()
	if strings.Contains(out, "is not set") {
		t.Errorf("key defined in project .env reported as unset:\n%s", out)
	}
	if !strings.Contains(out, "DOCTOR_DOTENV_TEST_KEY is set") {
		t.Errorf("expected the key to be reported as set:\n%s", out)
	}
	if !strings.Contains(out, "project .env files loaded") {
		t.Errorf("expected a dotenv_loaded info line:\n%s", out)
	}
	if strings.Contains(out, "secret-value") {
		t.Errorf("doctor leaked a .env value:\n%s", out)
	}
	// The override must not leak past runDoctor.
	if doctorGetenv("DOCTOR_DOTENV_TEST_KEY") != "" {
		t.Error("doctorGetenv still points at the .env lookup after runDoctor returned")
	}
}
