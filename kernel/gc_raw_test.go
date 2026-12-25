package kernel

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// writeRawCapture creates a finished process with steps.jsonl and a raw.jsonl of
// the given size and age.
func writeRawCapture(t *testing.T, dataDir, project, uuid string, size int64, age time.Duration) {
	t.Helper()
	dir := filepath.Join(dataDir, "projects", project, "steps", uuid)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "steps.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	raw := filepath.Join(dir, "raw.jsonl")
	if err := os.WriteFile(raw, make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(-age)
	if err := os.Chtimes(raw, when, when); err != nil {
		t.Fatal(err)
	}
}

// remainingRaw returns the processes that still have a raw.jsonl, and fails if
// any other file is gone.
func remainingRaw(t *testing.T, dataDir string) []string {
	t.Helper()
	steps, err := filepath.Glob(filepath.Join(dataDir, "projects", "*", "steps", "*", "steps.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 4 {
		t.Errorf("%d processes left, want all 4", len(steps))
	}
	var left []string
	for _, s := range steps {
		if _, err := os.Stat(filepath.Join(filepath.Dir(s), "raw.jsonl")); err == nil {
			left = append(left, filepath.Base(filepath.Dir(s)))
		}
	}
	slices.Sort(left)
	return left
}

func TestRunGc_RawCaptures(t *testing.T) {
	const day = 24 * time.Hour
	tests := []struct {
		name     string
		cfg      GcConfig
		live     string
		want     []string
		wantSize int64
	}{
		{"no limits", GcConfig{}, "", []string{"a-40d", "b-20d", "c-10d", "d-1d"}, 0},
		{"by age", GcConfig{RawRetentionDays: 15}, "", []string{"c-10d", "d-1d"}, 2000},
		{"by total size, oldest first across projects", GcConfig{RawMaxTotalBytes: 2500}, "", []string{"c-10d", "d-1d"}, 2000},
		{"a process in the table is kept", GcConfig{RawRetentionDays: 15}, "a-40d", []string{"a-40d", "c-10d", "d-1d"}, 1000},
		{"a live file counts toward the total", GcConfig{RawMaxTotalBytes: 2500}, "a-40d", []string{"a-40d", "d-1d"}, 2000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k := newThrottleTestKernel(t)
			dataDir := t.TempDir()
			k.SetDataDir(dataDir)
			writeRawCapture(t, dataDir, "p1", "a-40d", 1000, 40*day)
			writeRawCapture(t, dataDir, "p2", "b-20d", 1000, 20*day)
			writeRawCapture(t, dataDir, "p1", "c-10d", 1000, 10*day)
			writeRawCapture(t, dataDir, "p2", "d-1d", 1000, day)
			if tt.live != "" {
				proc := NewProcess(0, "live", nil)
				proc.UUID = tt.live
				k.procTable.Store(proc.PID, proc)
			}
			k.SetGcConfig(tt.cfg)

			dry, err := k.RunGc(true, false)
			if err != nil {
				t.Fatal(err)
			}
			if left := remainingRaw(t, dataDir); len(left) != 4 {
				t.Fatalf("dry run deleted files, left %v", left)
			}
			got, err := k.RunGc(false, true)
			if err != nil {
				t.Fatal(err)
			}
			if left := remainingRaw(t, dataDir); !slices.Equal(left, tt.want) {
				t.Errorf("left %v, want %v", left, tt.want)
			}
			if got.RawBytes != tt.wantSize || dry.RawBytes != tt.wantSize || dry.RawFiles != got.RawFiles {
				t.Errorf("deleted %d bytes, announced %d; want %d", got.RawBytes, dry.RawBytes, tt.wantSize)
			}
			if got.RemovedCount != 0 {
				t.Errorf("RemovedCount = %d, want 0", got.RemovedCount)
			}
		})
	}
}

func TestGcConfig_RawLimitsAreOnByDefaultOnly(t *testing.T) {
	if !DefaultGcConfig().prunesRaw() {
		t.Error("raw captures are unlimited by default")
	}
	if newThrottleTestKernel(t).GcCfg().prunesRaw() {
		t.Error("a kernel without configuration deletes files")
	}
}
