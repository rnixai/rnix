package cron

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rnixai/rnix/internal/types"
)

func TestFireJob_SkipsWhilePreviousRunIsGoing(t *testing.T) {
	spawned := 0
	d := NewDriver(t.TempDir(), func(CronJob) (types.PID, error) { spawned++; return types.PID(spawned), nil })
	defer d.Close()
	running := true
	d.SetRunningFunc(func(types.PID) bool { return running })
	job := addJob(t, d, true)
	for range 3 {
		d.fireJob(d.store.Get(job.ID))
	}
	got := d.store.Get(job.ID)
	if spawned != 1 || got.RunCount != 1 || got.SkipCount != 2 {
		t.Errorf("spawned %d, run_count %d, skip_count %d; want 1, 1, 2", spawned, got.RunCount, got.SkipCount)
	}
	if d.timers[job.ID] == nil || !got.NextRun.After(time.Now()) {
		t.Error("a skipped job must stay scheduled")
	}
	running = false
	if d.fireJob(got); spawned != 2 {
		t.Error("the job did not run after the previous run ended")
	}
}

func TestFireJob_DeletedBeforeItRuns(t *testing.T) {
	d := NewDriver("", func(CronJob) (types.PID, error) { t.Error("deleted job ran"); return 1, nil })
	defer d.Close()
	job := addJob(t, d, false)
	d.deleteJob(job.ID)
	d.fireJob(job)
}

func TestStoreAdd_FailedPersistLeavesNoJob(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s := NewJobStore(notADir)
	if _, err := s.Add(CronJob{Schedule: "@hourly", Durable: true}); err == nil {
		t.Fatal("Add succeeded without a place to store the job")
	}
	if n := s.Count(); n != 0 {
		t.Errorf("%d jobs listed that nothing will run", n)
	}
}

func TestStoreList_OldestFirst(t *testing.T) {
	s := NewJobStore("")
	for range 12 {
		if _, err := s.Add(CronJob{Schedule: "@hourly"}); err != nil {
			t.Fatal(err)
		}
	}
	jobs := s.List()
	if jobs[1].ID != "cron-2" || jobs[9].ID != "cron-10" || jobs[11].ID != "cron-12" {
		t.Errorf("order: %s, %s, %s", jobs[1].ID, jobs[9].ID, jobs[11].ID)
	}
}

func TestNextAfter_DaysAndLongGaps(t *testing.T) {
	from := time.Date(2026, 12, 25, 12, 30, 0, 0, time.UTC) // a Friday
	for expr, want := range map[string]time.Time{
		"0 9 1 * 1":    time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC), // the 1st or a Monday
		"0 9 */1 * 1":  time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC),
		"0 9 1 * *":    time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC),
		"0 0 29 2 *":   time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC),
		"45 12 * * *":  time.Date(2026, 12, 25, 12, 45, 0, 0, time.UTC),
		"15 12 25 * *": time.Date(2027, 1, 25, 12, 15, 0, 0, time.UTC),
		"0 0 30 2 *":   {},
	} {
		c, err := ParseCron(expr)
		if err != nil {
			t.Fatal(err)
		}
		if got := c.NextAfter(from); !got.Equal(want) {
			t.Errorf("%s: next = %v, want %v", expr, got, want)
		}
	}
}

func TestCronCreate_RefusesScheduleWithoutDates(t *testing.T) {
	d := NewDriver("", nil)
	defer d.Close()
	f := &CronFile{driver: d}
	if err := f.Write(context.Background(), []byte(`{"schedule":"0 0 30 2 *","prompt":"p"}`)); err == nil {
		t.Error("a schedule that never fires was accepted")
	}
	if d.HasJobs() {
		t.Error("the job was stored")
	}
}
