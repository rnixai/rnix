//go:build linux

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func (e *daemonEnv) writeConfig(yaml string) {
	e.t.Helper()
	if err := os.WriteFile(filepath.Join(filepath.Dir(e.project), "cfg/rnix/config.yaml"), []byte(yaml), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

func TestMemoryExtraction_IsBoundedAndConfigurable(t *testing.T) {
	const rounds = 30
	tests := []struct {
		name, config, model string
	}{
		{"default", "", "m"},
		{"model", "memory:\n  writeback:\n    model: small\n", "small"},
		{"disabled", "memory:\n  writeback:\n    enabled: false\n", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newDaemonEnv(t)
			e.writeConfig(tt.config)
			extraction := func(r scriptedRequest) bool {
				return strings.Contains(r.system(), "knowledge extraction")
			}
			requests := e.useScript(func(r scriptedRequest) (string, string) {
				if extraction(r) {
					return "", `{"entries": []}`
				}
				if n := len(r.toolResults()); n < rounds {
					return "Bash", fmt.Sprintf(`{"command":"echo round-%d; head -c 20000 /dev/zero | tr '\\0' x"}`, n)
				}
				return "", "all done"
			})
			e.mustRun("-i", "gather numbers")

			find := func() (out []scriptedRequest) {
				for _, r := range requests() {
					if extraction(r) {
						out = append(out, r)
					}
				}
				return out
			}
			if tt.model == "" {
				time.Sleep(3 * time.Second)
				if got := find(); len(got) != 0 {
					t.Errorf("%d extraction requests although disabled", len(got))
				}
				return
			}
			eventually(t, 20*time.Second, "extraction request", func() bool { return len(find()) > 0 })
			got := find()[0]
			if got.Model != tt.model {
				t.Errorf("model = %q, want %q", got.Model, tt.model)
			}
			prompt := fmt.Sprint(got.Messages[len(got.Messages)-1].Content)
			if len(prompt) > 70*1024 {
				t.Errorf("prompt has %d bytes", len(prompt))
			}
			for _, want := range []string{"gather numbers", fmt.Sprintf("round-%d", rounds-1), "all done"} {
				if !strings.Contains(prompt, want) {
					t.Errorf("prompt lacks %q", want)
				}
			}
		})
	}
}

func TestGc_RawCapturesHaveDefaultLimits(t *testing.T) {
	for name, tt := range map[string]struct {
		config string
		kept   bool
	}{
		"default":    {"", false},
		"disabled":   {"gc:\n  raw_retention_days: 0\n  raw_max_total_mb: 0\n", true},
		"invalid":    {"gc:\n  raw_retention_days: never\n  raw_max_total_mb: 0\n", true},
		"unreadable": {"gc: [\n", true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newDaemonEnv(t)
			e.writeConfig(tt.config)
			write := func(uuid string, age time.Duration) string {
				dir := filepath.Join(e.dataDir, "projects", "p", "steps", uuid)
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(dir, "raw.jsonl")
				if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				when := time.Now().Add(-age)
				if err := os.Chtimes(path, when, when); err != nil {
					t.Fatal(err)
				}
				return path
			}
			old, recent := write("old", 40*24*time.Hour), write("recent", time.Hour)
			exists := func(path string) bool { _, err := os.Stat(path); return err == nil }

			e.mustRun("daemon", "start")
			if tt.kept {
				time.Sleep(2 * time.Second)
				if !exists(old) {
					t.Error("raw.jsonl deleted although the limits are off")
				}
			} else {
				eventually(t, 10*time.Second, "deletion of the old raw.jsonl", func() bool { return !exists(old) })
			}
			if !exists(recent) {
				t.Error("recent raw.jsonl deleted")
			}
			if out := e.mustRun("gc", "--dry-run"); !strings.Contains(out, "kept forever") {
				t.Errorf("gc --dry-run does not say that no retention rule is set: %s", out)
			}
		})
	}
}
