package xsync

import (
	"testing"
	"time"
)

// The callback runs unlocked: it may write to the map without deadlocking.
func TestSyncMap_RangeCallbackMayModifyMap(t *testing.T) {
	m := NewSyncMap[int, int]()
	for i := range 3 {
		m.Store(i, i)
	}
	done := make(chan int, 1)
	go func() {
		n := 0
		m.Range(func(k, _ int) bool {
			m.Delete(k)
			m.Store(k+100, k)
			n++
			return true
		})
		done <- n
	}()
	select {
	case n := <-done:
		if n != 3 {
			t.Errorf("visited %d entries, want 3", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("deadlock: Range holds the lock during the callback")
	}
}
