package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// builtBinDir holds the rnix binary built by the lifecycle tests, if any.
var builtBinDir string

// TestMain isolates the daemon socket and the user's configuration and data for the
// entire cmd/rnix test binary.
//
// Pointing XDG_RUNTIME_DIR at an empty temp directory makes ipc.SocketPath()
// resolve to a non-existent socket, so any test that dials the daemon without
// standing up its own mock server fails fast ("daemon not available") instead
// of connecting to whatever real daemon happens to be running on the dev
// machine. This keeps the suite deterministic regardless of host state:
//   - an old daemon that doesn't recognize a new IPC method would otherwise
//     accept the connection but never reply, hanging the test until timeout;
//   - a daemon that does reply returns live process data that pollutes shared
//     state and fails unrelated tests.
//
// Mock-server tests that set ipc.SocketPathOverride to their own socket are
// unaffected; when they reset the override to "", SocketPath() falls back to
// the empty XDG_RUNTIME_DIR set here, so it still resolves to no daemon.
//
// Story 44.2 review P5: if MkdirTemp fails we MUST exit non-zero rather than
// fall through to m.Run() — otherwise the whole suite silently runs against
// whatever live daemon happens to be on the dev box, which is exactly the
// failure mode this TestMain exists to prevent.
func TestMain(m *testing.M) {
	// Commands under test auto-start a daemon by re-executing os.Args[0], which
	// here is the test binary. Without this check it would run the whole suite
	// again, whose tests start the next one, and so on.
	if len(os.Args) > 1 && os.Args[1] == "daemon" {
		fmt.Fprintln(os.Stderr, "testmain: the test binary is not a daemon")
		os.Exit(1)
	}
	dir, err := os.MkdirTemp("", "rnix-test-nosock-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "testmain: MkdirTemp failed; aborting to avoid running against a live daemon:", err)
		os.Exit(1)
	}
	// Some tests build the binary: keep Go's caches where they are.
	if env, err := exec.Command("go", "env", "-json", "GOCACHE", "GOMODCACHE", "GOPATH").Output(); err == nil {
		var dirs map[string]string
		if json.Unmarshal(env, &dirs) == nil {
			for name, value := range dirs {
				os.Setenv(name, value)
			}
		}
	}
	os.Setenv("XDG_RUNTIME_DIR", dir)
	// Commands read and write the user's configuration and data.
	os.Setenv("HOME", dir)
	os.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	os.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	code := m.Run()
	os.RemoveAll(dir)
	if builtBinDir != "" {
		os.RemoveAll(builtBinDir)
	}
	os.Exit(code)
}
