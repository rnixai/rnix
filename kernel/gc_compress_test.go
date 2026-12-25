package kernel

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rnixai/rnix/internal/jsonl"
	"github.com/rnixai/rnix/internal/types"
)

func TestCompressRecords(t *testing.T) {
	const day = 24 * time.Hour
	big := bytes.Repeat([]byte("{\"step\":1,\"action\":\"text\",\"summary\":\"hello\"}\n"), 4000)
	for name, tc := range map[string]struct {
		state string
		data  []byte
		age   time.Duration
		live  bool
		after int // CompressAfterDays
		want  []string
	}{
		"finished":           {"dead", big, 2 * day, false, 1, []string{"steps", "events", "raw"}},
		"written recently":   {"dead", big, time.Hour, false, 1, nil},
		"small":              {"dead", big[:1000], 2 * day, false, 1, nil},
		"suspended":          {"suspended", big, 2 * day, false, 1, nil},
		"no process record":  {"", big, 2 * day, false, 1, nil},
		"in the table":       {"dead", big, 2 * day, true, 1, nil},
		"off":                {"dead", big, 2 * day, false, 0, nil},
		"raw due for delete": {"dead", big, 40 * day, false, 1, []string{"steps", "events"}},
	} {
		t.Run(name, func(t *testing.T) {
			k := newThrottleTestKernel(t)
			dataDir := t.TempDir()
			k.SetDataDir(dataDir)
			dir := filepath.Join(dataDir, "projects", "p", "steps", "u1")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if tc.state != "" {
				if err := os.WriteFile(filepath.Join(dir, procInfoFilename), []byte(`{"uuid":"u1","state":"`+tc.state+`"}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			when := time.Now().Add(-tc.age)
			for _, n := range []string{"steps", "events", "raw"} {
				path := filepath.Join(dir, n+".jsonl")
				if err := os.WriteFile(path, tc.data, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(path, when, when); err != nil {
					t.Fatal(err)
				}
			}
			if tc.live {
				proc := NewProcess(0, "live", nil)
				proc.UUID = "u1"
				k.procTable.Store(proc.PID, proc)
			}
			files, _ := k.compressRecords(context.Background(), normalizeGcConfig(GcConfig{CompressAfterDays: tc.after, RawRetentionDays: 30}))
			if files != len(tc.want) {
				t.Errorf("compressed %d files, want %d", files, len(tc.want))
			}
			compressed := map[string]bool{}
			for _, n := range tc.want {
				compressed[n] = true
			}
			for _, n := range []string{"steps", "events", "raw"} {
				path := filepath.Join(dir, n+".jsonl")
				_, plainErr := os.Stat(path)
				_, zErr := os.Stat(path + jsonl.CompressedSuffix)
				if (zErr == nil) != compressed[n] || (plainErr == nil) == compressed[n] {
					t.Errorf("%s: plain %v, compressed %v", n, plainErr, zErr)
				}
				if !jsonl.Exists(path) {
					t.Errorf("%s is gone", n)
				}
			}
		})
	}
}

// The limits for raw captures count and delete compressed files too.
func TestRunGc_CompressedRawCaptures(t *testing.T) {
	const day = 24 * time.Hour
	k := newThrottleTestKernel(t)
	dataDir := t.TempDir()
	k.SetDataDir(dataDir)
	for uuid, age := range map[string]time.Duration{"a-40d": 40 * day, "b-20d": 20 * day, "c-10d": 10 * day, "d-1d": day} {
		writeRawCapture(t, dataDir, "p", uuid, 100_000, age)
	}
	for _, uuid := range []string{"a-40d", "c-10d"} {
		path := filepath.Join(dataDir, "projects", "p", "steps", uuid, "raw.jsonl")
		if _, err := jsonl.Compress(context.Background(), path, func(r func() error) error { return r() }); err != nil {
			t.Fatal(err)
		}
	}
	k.SetGcConfig(GcConfig{RawRetentionDays: 30, RawMaxTotalBytes: 150_000})
	if _, err := k.RunGc(false, true); err != nil {
		t.Fatal(err)
	}
	for uuid, want := range map[string]bool{"a-40d": false, "b-20d": false, "c-10d": true, "d-1d": true} {
		if got := jsonl.Exists(filepath.Join(dataDir, "projects", "p", "steps", uuid, "raw.jsonl")); got != want {
			t.Errorf("%s kept = %v, want %v", uuid, got, want)
		}
	}
}

// Step offsets, the index and appending all refer to the uncompressed file.
func TestCompressedSteps_ReadAndContinue(t *testing.T) {
	base := t.TempDir()
	sw, err := NewStepWriter(base, "u1")
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 50; i++ {
		if err := sw.WriteStep(types.StepRecord{Step: i, Action: "text", Summary: "again and again and again"}); err != nil {
			t.Fatal(err)
		}
	}
	sw.Close()
	path := filepath.Join(base, "steps", "u1", "steps.jsonl")
	if _, err := jsonl.Compress(context.Background(), path, func(r func() error) error { return r() }); err != nil {
		t.Fatal(err)
	}

	check := func(last int) {
		t.Helper()
		if recs, total, err := ReadAllSteps(path, 0); err != nil || total != last || recs[last-1].Step != last {
			t.Fatalf("ReadAllSteps: %d records, %v", total, err)
		}
		offset, err := ReadStepOffsetFromIdx(IdxPathForJSONL(path), path, last)
		if err != nil || offset < 0 {
			t.Fatalf("offset = %d, %v", offset, err)
		}
		if rec, err := ReadStepAtOffset(path, offset); err != nil || rec.Step != last {
			t.Fatalf("ReadStepAtOffset = %+v, %v", rec, err)
		}
	}
	check(50)
	RebuildIdx(path, false)
	if entries, _, _, err := ReadStepsFromIdx(IdxPathForJSONL(path), path, 0, false); err != nil || len(entries) != 50 {
		t.Errorf("after RebuildIdx: %d entries, %v", len(entries), err)
	}

	if sw, err = NewStepWriter(base, "u1"); err != nil {
		t.Fatal(err)
	}
	if err := sw.WriteStep(types.StepRecord{Step: 51, Action: "text"}); err != nil {
		t.Fatal(err)
	}
	sw.Close()
	check(51)
}
