package atomicfile

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestWriteFile_ConcurrentWritersNeverMix(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "state.json")
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Go(func() {
			data, _ := json.Marshal(strings.Repeat(string(rune('a'+w)), 1000*(w+1)))
			for range 200 {
				if err := WriteFile(target, data, 0o644); err != nil {
					t.Errorf("WriteFile: %v", err)
					return
				}
				got, err := os.ReadFile(target)
				if err != nil || !json.Valid(got) {
					t.Errorf("read back invalid content (err=%v, %d bytes)", err, len(got))
					return
				}
			}
		})
	}
	wg.Wait()
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("temporary files left behind: %v", entries)
	}
}
