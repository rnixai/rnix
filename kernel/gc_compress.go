package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/rnixai/rnix/internal/jsonl"
)

// minCompressBytes: smaller files are not worth it, there is little to save.
const minCompressBytes = 64 << 10

// compressRecords compresses the records of finished processes that have not
// been written to for CompressAfterDays. Every step repeats the conversation so
// far, so they typically shrink to a few percent.
//
// Readers go through jsonl.Open and see no difference. Writers go through
// jsonl.OpenAppend, which restores the file, so a process can still be resumed.
func (k *KernelImpl) compressRecords(ctx context.Context, cfg GcConfig) (files int, saved int64) {
	if cfg.CompressAfterDays <= 0 {
		return 0, 0
	}
	now := time.Now()
	cutoff := now.Add(-time.Duration(cfg.CompressAfterDays) * 24 * time.Hour)
	var rawCutoff time.Time // older ones are about to be deleted
	if cfg.RawRetentionDays > 0 {
		rawCutoff = now.Add(-time.Duration(cfg.RawRetentionDays) * 24 * time.Hour)
	}
	for _, baseDir := range AllBaseDirs(k.dataDir) {
		stepsDir := filepath.Join(baseDir, "steps")
		entries, err := os.ReadDir(stepsDir)
		if err != nil {
			continue // RunGc reports it
		}
		for _, entry := range entries {
			uuid := entry.Name()
			dir := filepath.Join(stepsDir, uuid)
			for _, name := range []string{"raw.jsonl", "steps.jsonl", "events.jsonl"} {
				if ctx.Err() != nil {
					return files, saved
				}
				path := filepath.Join(dir, name)
				info, err := os.Lstat(path)
				if err != nil || !info.Mode().IsRegular() || info.Size() < minCompressBytes ||
					!info.ModTime().Before(cutoff) || !isFinishedOnDisk(dir) {
					continue
				}
				if name == "raw.jsonl" && info.ModTime().Before(rawCutoff) {
					continue
				}
				n, err := jsonl.Compress(ctx, path, func(replace func() error) error {
					// Not while a resume may be opening the file to continue it.
					_, err := k.removeUnlessLive(uuid, replace)
					return err
				})
				switch {
				case err == nil:
					if n > 0 {
						files++
						saved += n
					}
				case errors.Is(err, jsonl.ErrChanged), errors.Is(err, os.ErrNotExist), ctx.Err() != nil:
				default:
					log.Printf("[gc] warn: compress %s: %v", path, err)
				}
			}
		}
	}
	return files, saved
}

// isFinishedOnDisk reports whether the process in dir has ended, as opposed to
// being suspended.
func isFinishedOnDisk(dir string) bool {
	data, err := os.ReadFile(filepath.Join(dir, procInfoFilename))
	if err != nil {
		return false
	}
	var d procInfoDisk
	return json.Unmarshal(data, &d) == nil && (d.State == "dead" || d.State == "zombie")
}
