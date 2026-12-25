package kernel

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

// A process that dies while writing leaves half a line. The next one continues the
// same files and must leave them readable.
func TestStepWriter_ContinuesAfterACrash(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "steps", "u")
	write := func(steps ...int) {
		t.Helper()
		sw, err := NewStepWriter(base, "u")
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range steps {
			if err := sw.WriteStep(types.StepRecord{Step: n, Action: "text"}); err != nil {
				t.Fatal(err)
			}
		}
		if err := sw.Close(); err != nil {
			t.Fatal(err)
		}
	}
	write(1, 2)
	for _, name := range []string{"steps.jsonl", "steps.idx"} {
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(`{"s":3,"step":3,"mess`)
		f.Close()
	}
	write(3)

	path := filepath.Join(dir, "steps.jsonl")
	entries, _, parseErrors, err := ReadStepsFromIdx(IdxPathForJSONL(path), path, 0, true)
	if err != nil || parseErrors != 0 || len(entries) != 3 {
		t.Fatalf("idx: %d entries, %d parse errors, %v", len(entries), parseErrors, err)
	}
	for _, e := range entries {
		rec, err := ReadStepAtOffset(path, e.Offset)
		if err != nil || rec.Step != e.Step {
			t.Errorf("step %d at offset %d: %+v, %v", e.Step, e.Offset, rec, err)
		}
	}
	if last, _, _, err := (&KernelImpl{}).parseStepsJSONL(path, 0); err != nil || last != 3 {
		t.Errorf("resume cannot read the history: last step %d, %v", last, err)
	}
}

func TestProcessRecords_ArePrivate(t *testing.T) {
	base := filepath.Join(t.TempDir(), "data")
	sw, err := NewStepWriter(base, "u")
	if err != nil {
		t.Fatal(err)
	}
	defer sw.Close()
	ew, err := NewEventWriter(base, "u")
	if err != nil {
		t.Fatal(err)
	}
	defer ew.Close()
	rw, _ := NewRawWriter(base, "u")
	if err := rw.WriteRaw(vfs.RawCapture{}); err != nil {
		t.Fatal(err)
	}
	defer rw.Close()
	err = filepath.WalkDir(base, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if info, err := d.Info(); err != nil || info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s: %v, %v", path, info.Mode(), err)
		}
		return nil
	})
	if err != nil {
		t.Error(err)
	}
}
