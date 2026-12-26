package kernel

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

func TestReadRaw_LongLineAndLastMatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "raw.jsonl")
	var content strings.Builder
	for i, body := range []string{"failed attempt", strings.Repeat("x", 5<<20)} {
		line, _ := json.Marshal(vfs.RawCapture{TsMs: int64(i), Step: 1, Response: map[string]any{"body": body}})
		content.Write(line)
		content.WriteByte('\n')
	}
	content.WriteString("{broken\n" + `{"step":2}` + "\n")
	if err := os.WriteFile(path, []byte(content.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	all, parseErrors, err := ReadAllRawWithErrors(path)
	if err != nil || len(all) != 3 || parseErrors != 1 {
		t.Errorf("read %d records, %d parse errors, err = %v", len(all), parseErrors, err)
	}
	rec, parseErrors, err := ReadRawForStepWithErrors(path, 1)
	if err != nil || rec == nil || rec.TsMs != 1 || parseErrors != 1 {
		t.Errorf("step 1: %v, %d parse errors, err = %v; want its last record", rec != nil, parseErrors, err)
	}
	if rec, _, err := ReadRawForStepWithErrors(path, 9); rec != nil || err != nil {
		t.Errorf("step 9: %v, %v", rec, err)
	}
	if n, err := ScanRaw(filepath.Join(t.TempDir(), "none"), nil); n != 0 || err != nil {
		t.Errorf("missing file: %d, %v", n, err)
	}
}

func TestCountSteps(t *testing.T) {
	dir := t.TempDir()
	steps, idx := filepath.Join(dir, "steps.jsonl"), filepath.Join(dir, "steps.idx")
	if err := os.WriteFile(steps, []byte(strings.Repeat(`{"step":1}`+"\n", 3)), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := CountSteps(steps); n != 3 || err != nil {
		t.Errorf("without an index: %d, %v", n, err)
	}
	// A different count shows that the index is what is read.
	var entries strings.Builder
	entries.WriteString(`{"v":1,"jsonl_size":0}` + "\n")
	for i := range 5 {
		fmt.Fprintf(&entries, `{"o":%d,"s":%d,"a":"text"}`+"\n", i*10, i+1)
	}
	if err := os.WriteFile(idx, []byte(entries.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := CountSteps(steps); n != 5 || err != nil {
		t.Errorf("with an index: %d, %v", n, err)
	}
	stale := time.Now().Add(-time.Hour)
	if err := os.Chtimes(idx, stale, stale); err != nil {
		t.Fatal(err)
	}
	if n, err := CountSteps(steps); n != 3 || err != nil {
		t.Errorf("with a stale index: %d, %v", n, err)
	}
}

func TestReadProcInfoDir(t *testing.T) {
	base := t.TempDir()
	const processes = 200
	for i := range processes {
		info := vfs.ProcInfo{PID: 1, UUID: fmt.Sprintf("u%03d", i), CreatedAt: time.Now()}
		if err := SaveProcInfo(base, info); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(base, "steps", "u007", procInfoFilename), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(base, "steps", "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	got, err := readProcInfoDir(base)
	if err != nil || len(got) != processes-1 {
		t.Fatalf("read %d processes, err = %v", len(got), err)
	}
	for i, s := range got {
		if s.info.UUID != filepath.Base(s.dir) || i > 0 && got[i-1].dir >= s.dir {
			t.Fatalf("entry %d is %s in %s", i, s.info.UUID, s.dir)
		}
	}
	if got, err := readProcInfoDir(t.TempDir()); len(got) != 0 || err != nil {
		t.Errorf("no history: %d, %v", len(got), err)
	}
}

func TestEmitLog_KeepsNewestForReader(t *testing.T) {
	k := NewKernel(nil, nil, nil)
	defer k.Shutdown()
	proc := NewProcess(0, "log test", nil)
	total := cap(proc.LogChan) + 10
	for i := range total {
		k.emitLog(proc, i, "output", "entry", "")
	}
	var last types.LogEntry
	for range cap(proc.LogChan) {
		last = <-proc.LogChan
	}
	if last.Step != total-1 {
		t.Errorf("newest buffered entry is step %d, want %d", last.Step, total-1)
	}
}
