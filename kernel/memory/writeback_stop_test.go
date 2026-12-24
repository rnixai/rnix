package memory

import (
	"sync"
	"testing"
)

// Processes keep finishing while the daemon shuts down.
func TestWritebackWorker_SubmitDuringAndAfterStop(t *testing.T) {
	for range 200 {
		w := NewWritebackWorker(nil, nil, WritebackConfig{}, "")
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				for range 20 {
					w.Submit(writebackJob{UUID: "u"})
				}
			})
		}
		w.Stop()
		w.Submit(writebackJob{UUID: "late"})
		wg.Wait()
	}
}
