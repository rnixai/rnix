package kernel

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/rnixai/rnix/internal/jsonl"
	"github.com/rnixai/rnix/internal/types"
)

// SyscallEventDisk is the JSON-serializable representation of a SyscallEvent on disk.
type SyscallEventDisk struct {
	TimestampMs float64        `json:"ts_ms"`
	PID         uint64         `json:"pid"`
	Syscall     string         `json:"syscall"`
	Args        map[string]any `json:"args,omitempty"`
	Result      any            `json:"result,omitempty"`
	Error       string         `json:"error,omitempty"`
	DurationMs  float64        `json:"dur_ms"`
	TraceID     string         `json:"trace_id,omitempty"`
	SpanID      string         `json:"span_id,omitempty"`
}

func syscallEventToDisk(ev types.SyscallEvent) SyscallEventDisk {
	d := SyscallEventDisk{
		TimestampMs: float64(ev.Timestamp) / float64(time.Millisecond),
		PID:         uint64(ev.PID),
		Syscall:     ev.Syscall,
		Args:        ev.Args,
		Result:      ev.Result,
		DurationMs:  float64(ev.Duration) / float64(time.Millisecond),
		TraceID:     string(ev.TraceID),
		SpanID:      string(ev.SpanID),
	}
	if ev.Err != nil {
		d.Error = ev.Err.Error()
	}
	return d
}

// EventWriter writes SyscallEvent entries as NDJSON to disk.
type EventWriter struct {
	out *jsonl.Appender
	mu  sync.Mutex
}

// NewEventWriter creates an EventWriter that writes to .rnix/data/steps/<uuid>/events.jsonl.
func NewEventWriter(baseDir string, procUUID string) (*EventWriter, error) {
	dir := filepath.Join(baseDir, "steps", procUUID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	out, err := jsonl.OpenAppend(filepath.Join(dir, "events.jsonl"), 0o600)
	if err != nil {
		return nil, err
	}
	return &EventWriter{out: out}, nil
}

// WriteEvent marshals and appends a SyscallEvent as a single NDJSON line.
func (ew *EventWriter) WriteEvent(ev types.SyscallEvent) error {
	ew.mu.Lock()
	defer ew.mu.Unlock()

	data, err := json.Marshal(syscallEventToDisk(ev))
	if err != nil {
		return err
	}
	_, err = ew.out.Append(data)
	return err
}

// Close closes the underlying file.
func (ew *EventWriter) Close() error {
	ew.mu.Lock()
	defer ew.mu.Unlock()
	return ew.out.Close()
}

// ReadAllEvents reads all syscall events from an events.jsonl file.
//
// Thin wrapper over ReadAllEventsWithErrors — existing callers keep the 2-value
// signature; the parse-error count is discarded here (Story 72.1 AC4).
func ReadAllEvents(path string) ([]SyscallEventDisk, error) {
	events, _, err := ReadAllEventsWithErrors(path)
	return events, err
}

// ReadAllEventsWithErrors is ReadAllEvents plus a count of lines that failed to
// unmarshal (Story 72.1 AC4). Blank lines are skipped without counting.
func ReadAllEventsWithErrors(path string) ([]SyscallEventDisk, int, error) {
	var events []SyscallEventDisk
	parseErrors, err := ScanEvents(path, func(ev SyscallEventDisk) error {
		events = append(events, ev)
		return nil
	})
	if err != nil {
		return nil, parseErrors, err
	}
	return events, parseErrors, nil
}

// ScanEvents calls fn for each event of an events.jsonl file, without loading the
// whole file. It stops at the first error of fn and returns it. Lines that fail to
// unmarshal are skipped and counted.
func ScanEvents(path string, fn func(SyscallEventDisk) error) (parseErrors int, err error) {
	f, err := jsonl.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	err = jsonl.Scan(f, path, func(line []byte) error {
		var ev SyscallEventDisk
		if json.Unmarshal(line, &ev) != nil {
			parseErrors++
			return nil
		}
		return fn(ev)
	})
	return parseErrors, err
}
