package childenv

import (
	"slices"
	"testing"
)

func TestEnviron(t *testing.T) {
	t.Setenv("CHILDENV_KEY", "secret")
	t.Setenv("CHILDENV_KEY_2", "kept")
	t.Setenv("RNIX_SERVE_TOKEN", "secret")
	t.Setenv("HOME", "/home/x")
	Hide("", "CHILDENV_KEY", "HOME")
	env := Environ()
	for kv, want := range map[string]bool{
		"CHILDENV_KEY=secret": false, "RNIX_SERVE_TOKEN=secret": false,
		"CHILDENV_KEY_2=kept": true, "HOME=/home/x": true,
	} {
		if slices.Contains(env, kv) != want {
			t.Errorf("%s: present = %v", kv, !want)
		}
	}
}
