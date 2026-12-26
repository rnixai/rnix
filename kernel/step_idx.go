package kernel

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rnixai/rnix/internal/atomicfile"
	"github.com/rnixai/rnix/internal/jsonl"
	"github.com/rnixai/rnix/internal/types"
)

// ErrIdxUnavailable is returned when the idx file is missing, corrupt, or
// inconsistent with the jsonl file. Callers should fall back to a full scan
// of steps.jsonl (ReadAllStepsWithErrors).
var ErrIdxUnavailable = errors.New("idx unavailable")

// StepIdxEntry holds one parsed line from steps.idx (Story 72.2 AC3).
// It carries the byte offset into steps.jsonl plus the scalar fields needed
// to build a StepSummaryWire without parsing the full StepRecord.
type StepIdxEntry struct {
	Offset      int64   // byte offset in steps.jsonl
	Step        int     // step number
	Action      string  // action type
	Summary     string  // summary (verbatim, not truncated)
	ToolPath    string  // tool path
	HasError    bool    // has tool error
	DurationMs  float64 // tool duration in ms
	TokenCount  int     // token count
	TimestampMs int64   // timestamp in ms from process start
}

// idxHeader is the first line of steps.idx.
type idxHeader struct {
	V         int   `json:"v"`
	JSONLSize int64 `json:"jsonl_size"`
	MtimeMs   int64 `json:"jsonl_mtime_ms"`
}

// ReadStepsFromIdx reads step summaries from the sidecar idx file.
// Returns deduped entries (last-write-wins per step, first-seen order),
// the total record count (including duplicates), and parseErrors.
//
// Consistency check (AC5):
//   - idx missing → ErrIdxUnavailable
//   - header unmarshal failure → ErrIdxUnavailable
//   - header jsonl_size > actual jsonl size → ErrIdxUnavailable (corrupt)
//   - header + entries do not cover the jsonl + process DEAD → ErrIdxUnavailable
//     (stale: no live writer will complete the idx, so a full scan is required)
//     — AC5 row 3
//   - header jsonl_size <= actual + process ALIVE → valid (lag is normal, F11)
//
// procAlive reports whether the owning process can still append to the jsonl
// (i.e. it is present in the kernel process table). The caller determines this
// via GetProcess/GetProcessByUUID; ReadStepsFromIdx has no kernel access.
func ReadStepsFromIdx(idxPath, jsonlPath string, afterStep int, procAlive bool) ([]StepIdxEntry, int, int, error) {
	// Stat jsonl for consistency check.
	jsonlSize, _, err := jsonl.Stat(jsonlPath)
	if err != nil {
		return nil, 0, 0, ErrIdxUnavailable
	}

	f, err := os.Open(idxPath)
	if err != nil {
		return nil, 0, 0, ErrIdxUnavailable
	}
	defer f.Close()

	// Read header (first line).
	var header idxHeader
	headerRead := false
	var covered int64 // the jsonl up to here is described by the idx
	parseErrors := 0
	total := 0

	// Dedup state — mirrors ReadAllStepsWithErrors semantics (AC7).
	last := make(map[int]StepIdxEntry)
	var order []int

	scanErr := jsonl.Scan(f, idxPath, func(line []byte) error {
		if !headerRead {
			headerRead = true
			if err := json.Unmarshal(line, &header); err != nil {
				return ErrIdxUnavailable // header corrupt → whole idx invalid
			}
			if header.V != 1 {
				return ErrIdxUnavailable
			}
			// Consistency: header jsonl_size > actual → corrupt (jsonl truncated?).
			if header.JSONLSize > jsonlSize {
				return ErrIdxUnavailable
			}
			covered = header.JSONLSize
			return nil
		}

		var raw idxLine
		if err := json.Unmarshal(line, &raw); err != nil {
			parseErrors++
			return nil
		}
		if raw.Offset == covered {
			covered += raw.Length
		}
		total++
		entry := StepIdxEntry(raw.idxEntry)
		if _, seen := last[entry.Step]; !seen {
			order = append(order, entry.Step)
		}
		last[entry.Step] = entry
		return nil
	})
	if scanErr != nil {
		return nil, 0, 0, ErrIdxUnavailable
	}
	if !headerRead {
		return nil, 0, 0, ErrIdxUnavailable // empty idx file
	}
	// AC5 row 3: entries missing + process dead → stale. A dead process will
	// never complete its idx, so the lag is permanent — a full scan is the only
	// way to see the rest. Live processes lag normally (F11).
	if covered < jsonlSize && !procAlive {
		return nil, 0, 0, ErrIdxUnavailable
	}

	// Build result with afterStep filter (same as ReadAllStepsWithErrors).
	var result []StepIdxEntry
	for _, stepNum := range order {
		if afterStep > 0 && stepNum <= afterStep {
			continue
		}
		result = append(result, last[stepNum])
	}
	return result, total, parseErrors, nil
}

// CountSteps returns the number of records in a steps.jsonl file. It counts the
// lines of the sidecar index where there is an up-to-date one: the records carry
// whole conversations, so reading them only to count them is slow.
func CountSteps(stepsPath string) (int, error) {
	_, modTime, err := jsonl.Stat(stepsPath)
	if err != nil {
		return 0, err
	}
	idxPath := filepath.Join(filepath.Dir(stepsPath), "steps.idx")
	// The writer appends to the index right after the record.
	if info, err := os.Stat(idxPath); err == nil && info.ModTime().Add(time.Second).After(modTime) {
		if _, total, parseErrors, err := ReadStepsFromIdx(idxPath, stepsPath, 0, true); err == nil && parseErrors == 0 {
			return total, nil
		}
	}

	f, err := jsonl.Open(stepsPath)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	count := 0
	err = jsonl.Scan(f, stepsPath, func([]byte) error {
		count++
		return nil
	})
	return count, err
}

// ReadStepOffsetFromIdx finds the jsonl byte offset of the LAST record for the
// given step number. Returns -1 if the step is not found in the idx.
//
// Story 72.2 F10: used by handleGetStepDetail to Seek directly to the record
// instead of sequential-scanning the full jsonl.
func ReadStepOffsetFromIdx(idxPath, jsonlPath string, step int) (int64, error) {
	// Stat jsonl for consistency check.
	jsonlSize, _, err := jsonl.Stat(jsonlPath)
	if err != nil {
		return -1, ErrIdxUnavailable
	}

	f, err := os.Open(idxPath)
	if err != nil {
		return -1, ErrIdxUnavailable
	}
	defer f.Close()

	var offset int64 = -1
	headerRead := false

	scanErr := jsonl.Scan(f, idxPath, func(line []byte) error {
		if !headerRead {
			headerRead = true
			var header idxHeader
			if err := json.Unmarshal(line, &header); err != nil {
				return ErrIdxUnavailable
			}
			if header.V != 1 || header.JSONLSize > jsonlSize {
				return ErrIdxUnavailable
			}
			return nil
		}
		var raw idxEntry
		if err := json.Unmarshal(line, &raw); err != nil {
			return nil // skip malformed
		}
		if raw.Step == step {
			offset = raw.Offset // last-write-wins
		}
		return nil
	})
	if scanErr != nil {
		return -1, ErrIdxUnavailable
	}
	return offset, nil
}

// ParseIdxEntryFromJSONL parses a single steps.jsonl line into a StepIdxEntry
// without loading the full StepRecord (skips Messages, RawResponse, etc.).
// Story 72.2: used by server-side cache incremental reads and RebuildIdx.
func ParseIdxEntryFromJSONL(line []byte, offset int64) (StepIdxEntry, error) {
	var lite struct {
		Step         int    `json:"step"`
		Action       string `json:"action"`
		Summary      string `json:"summary"`
		ToolPath     string `json:"tool_path"`
		ToolError    string `json:"tool_error"`
		TokenCount   int    `json:"token_count"`
		Timestamp    int64  `json:"timestamp"`     // time.Duration marshals as ns
		ToolDuration int64  `json:"tool_duration"` // ns
		ToolCalls    []struct {
			Error string `json:"error"`
		} `json:"tool_calls"`
	}
	if err := json.Unmarshal(line, &lite); err != nil {
		return StepIdxEntry{}, err
	}
	hasErr := lite.ToolError != ""
	if !hasErr {
		for i := range lite.ToolCalls {
			if lite.ToolCalls[i].Error != "" {
				hasErr = true
				break
			}
		}
	}
	return StepIdxEntry{
		Offset:      offset,
		Step:        lite.Step,
		Action:      lite.Action,
		Summary:     lite.Summary,
		ToolPath:    lite.ToolPath,
		HasError:    hasErr,
		DurationMs:  float64(lite.ToolDuration) / 1e6, // ns → ms
		TokenCount:  lite.TokenCount,
		TimestampMs: lite.Timestamp / 1e6, // ns → ms
	}, nil
}

// ReadStepIdxFromJSONL builds the step list from the jsonl itself, for when the
// idx is unavailable. Unlike ReadAllStepsWithErrors it does not hold the
// conversation of every step in memory.
func ReadStepIdxFromJSONL(jsonlPath string) ([]StepIdxEntry, int, int, error) {
	f, err := jsonl.Open(jsonlPath)
	if err != nil {
		return nil, 0, 0, err
	}
	defer f.Close()

	last := make(map[int]StepIdxEntry)
	var order []int
	total, parseErrors := 0, 0
	var offset int64
	if err := jsonl.Scan(f, jsonlPath, func(line []byte) error {
		entry, err := ParseIdxEntryFromJSONL(line, offset)
		offset += int64(len(line))
		if err != nil {
			parseErrors++
			return nil
		}
		total++
		if _, seen := last[entry.Step]; !seen {
			order = append(order, entry.Step)
		}
		last[entry.Step] = entry
		return nil
	}); err != nil {
		return nil, 0, parseErrors, err
	}
	entries := make([]StepIdxEntry, len(order))
	for i, step := range order {
		entries[i] = last[step]
	}
	return entries, total, parseErrors, nil
}

// ReadStepAtOffset reads a single StepRecord from jsonl at the given byte
// offset. Story 72.2 F10: used by handleGetStepDetail for O(line) reads via
// idx, eliminating the O(file) sequential scan of ReadStep.
func ReadStepAtOffset(jsonlPath string, offset int64) (*types.StepRecord, error) {
	f, err := jsonl.OpenAt(jsonlPath, offset)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	reader := bufio.NewReaderSize(f, 64*1024)
	line, err := reader.ReadBytes('\n')
	if err != nil && err != io.EOF {
		return nil, err
	}
	var rec types.StepRecord
	if err := json.Unmarshal(line, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

// IdxPathForJSONL returns the idx path for a given steps.jsonl path.
//
// Story 72.2 P12: guards against a path that does not end in ".jsonl" — the old
// unconditional slice would mis-trim such a path and panic on inputs shorter
// than the suffix (an IPC handler has no recover, so a panic would crash the
// daemon). Non-.jsonl inputs fall back to appending ".idx" to the whole path.
func IdxPathForJSONL(jsonlPath string) string {
	const suffix = ".jsonl"
	if strings.HasSuffix(jsonlPath, suffix) {
		return jsonlPath[:len(jsonlPath)-len(suffix)] + ".idx"
	}
	return jsonlPath + ".idx"
}

// RebuildIdx scans the full jsonl and builds the idx file atomically.
// Called in a background goroutine; guarded by idxRebuildSem (F7, cap=2).
// If the semaphore is full, returns immediately without blocking.
//
// Story 72.2 AC4: uses a temp file + os.Rename for atomic replacement,
// preventing half-built idx from being read.
//
// Story 72.2 P4: rebuild is SKIPPED while the owning process is alive. A live
// StepWriter holds an O_APPEND fd on steps.idx; os.Rename only swaps the
// directory entry, so the writer's fd would keep pointing at the unlinked old
// inode — every subsequent append would vanish from disk and the fresh idx
// would freeze at the rename instant, silently missing later steps (and a
// post-restart resume could splice a second header onto the file). Dead
// processes have no live writer, so rename is safe for them — which is exactly
// who needs the on-disk idx (the live path is served from the server cache's
// incremental jsonl merge, F3/F11). The caller passes procAlive.
func RebuildIdx(jsonlPath string, procAlive bool) {
	if procAlive {
		return // would orphan the live StepWriter's append fd — see P4 above
	}

	// Non-blocking semaphore acquire (F7).
	select {
	case idxRebuildSem <- struct{}{}:
		defer func() { <-idxRebuildSem }()
	default:
		return // semaphore full, skip
	}

	if rebuildIdxStart != nil {
		rebuildIdxStart()
	}
	if rebuildIdxDone != nil {
		defer rebuildIdxDone()
	}

	idxPath := IdxPathForJSONL(jsonlPath)

	f, err := jsonl.Open(jsonlPath)
	if err != nil {
		return
	}
	defer f.Close()

	tmp, err := atomicfile.Create(idxPath, 0o600)
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	defer func() {
		tmp.Close()
		os.Remove(tmpPath) // clean up on any failure path
	}()

	// Write header.
	header := fmt.Sprintf(`{"v":1,"jsonl_size":%d,"jsonl_mtime_ms":%d}`,
		f.Size, f.ModTime.UnixMilli())
	if _, err := tmp.WriteString(header + "\n"); err != nil {
		return
	}

	// Scan jsonl and write idx entries.
	// 🔴 jsonl.Scan returns lines INCLUDING the trailing '\n', so offset
	// advances by len(line) exactly — no +1.
	//
	// Story 72.2 P6 (known limitation): jsonl.Scan does NOT invoke fn for blank
	// or whitespace-only lines, yet those lines still occupy bytes on disk. The
	// offset accumulation below only runs inside fn, so a blank line's bytes are
	// not counted and every subsequent idx offset drifts low by that amount.
	// rnix never writes blank lines to steps.jsonl (WriteStep always emits
	// exactly one '\n'-terminated record), so this is unreachable on rnix-written
	// data — it could only bite a hand-edited or crash-torn file. Even then the
	// consequence is bounded: a drifted offset makes ReadStepAtOffset land on a
	// wrong/invalid line, and handleGetStepDetail's rec.Step check (P2) plus its
	// full-scan fallback turn that into a correct result rather than wrong data.
	var offset int64
	scanErr := jsonl.Scan(f, jsonlPath, func(line []byte) error {
		entry, err := ParseIdxEntryFromJSONL(line, offset)
		if err != nil {
			// Skip malformed lines (same as ReadAllStepsWithErrors).
			offset += int64(len(line))
			return nil
		}
		data, err := json.Marshal(idxEntry(entry))
		if err != nil {
			offset += int64(len(line))
			return nil
		}
		if _, err := tmp.Write(append(data, '\n')); err != nil {
			return err
		}
		offset += int64(len(line))
		return nil
	})
	if scanErr != nil {
		return
	}

	if err := tmp.Sync(); err != nil {
		return
	}
	if err := tmp.Close(); err != nil {
		return
	}

	// Atomic replace.
	if err := os.Rename(tmpPath, idxPath); err != nil {
		return
	}
}

// idxRebuildSem is the global concurrency gate for background idx rebuilds
// (Story 72.2 F7, cap=2).
var idxRebuildSem = make(chan struct{}, 2)

// rebuildIdxStart / rebuildIdxDone are test-only hooks (nil in production) that
// let TestRebuildIdx_ConcurrentMax2 observe the real RebuildIdx critical
// section instead of re-implementing the semaphore logic in the test (P13).
var (
	rebuildIdxStart func()
	rebuildIdxDone  func()
)
