package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveWebAllowPrivateNetwork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if allow, warn := ResolveWebAllowPrivateNetwork(path); allow || warn != "" {
		t.Errorf("no file: %v, %q", allow, warn)
	}
	for content, want := range map[string]struct{ allow, warn bool }{
		"shell: {}\n":                              {false, false},
		"web:\n  allow_private_network: true\n":    {true, false},
		"web:\n  allow_private_network: [broken\n": {false, true},
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if allow, warn := ResolveWebAllowPrivateNetwork(path); allow != want.allow || (warn != "") != want.warn {
			t.Errorf("%q: %v, %q", content, allow, warn)
		}
	}
}
