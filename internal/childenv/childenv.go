// Package childenv provides the environment for programs started on behalf of an
// agent: the daemon's own, without the API keys rnix is configured to use.
//
// This keeps keys out of command output and out of third-party servers. It is not
// a security boundary: such a program runs as the same user as the daemon.
package childenv

import (
	"os"
	"slices"
	"strings"
	"sync"
)

var (
	mu     sync.RWMutex
	hidden = map[string]bool{"RNIX_SERVE_TOKEN": true}
)

// needed are variables programs do not run without. A configuration that names one
// of them as a key must not take it away from everything else.
var needed = []string{"PATH", "HOME", "USER", "LOGNAME", "SHELL", "PWD", "LANG", "TERM", "TMPDIR", "TEMP", "TMP", "SYSTEMROOT", "COMSPEC", "PATHEXT", "USERPROFILE", "APPDATA", "LOCALAPPDATA"}

// Hide removes the named variables from every later Environ.
func Hide(names ...string) {
	mu.Lock()
	defer mu.Unlock()
	for _, n := range names {
		upper := strings.ToUpper(n)
		if n == "" || slices.Contains(needed, upper) || strings.HasPrefix(upper, "RNIX_") || strings.HasPrefix(upper, "XDG_") {
			continue
		}
		hidden[n] = true
	}
}

// Environ returns the environment for a child process.
func Environ() []string {
	mu.RLock()
	defer mu.RUnlock()
	return slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return hidden[name]
	})
}
