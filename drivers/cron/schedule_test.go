package cron

import (
	"context"
	"testing"
	"time"

	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/internal/types"
)

func addJob(t *testing.T, d *CronDriver, durable bool) *CronJob {
	t.Helper()
	job, err := d.store.Add(CronJob{Schedule: "@hourly", Prompt: "p", Agent: "stem", Durable: durable, NextRun: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func TestFireJob_CountsOnceAndReschedules(t *testing.T) {
	d := NewDriver(t.TempDir(), func(CronJob) (types.PID, error) { return 1, nil })
	defer d.Close()
	job := addJob(t, d, true)
	d.store.SetNextRun(job.ID, time.Now().Add(-time.Second))
	d.fireJob(d.store.Get(job.ID))
	got := d.store.Get(job.ID)
	if got.RunCount != 1 {
		t.Errorf("RunCount = %d after one run", got.RunCount)
	}
	if !got.NextRun.After(time.Now()) || d.timers[job.ID] == nil {
		t.Errorf("job not rescheduled: next=%v", got.NextRun)
	}
}

func TestFireJob_DeletedWhileRunningStaysDeleted(t *testing.T) {
	var d *CronDriver
	d = NewDriver(t.TempDir(), func(job CronJob) (types.PID, error) {
		d.deleteJob(job.ID)
		return 1, nil
	})
	defer d.Close()
	job := addJob(t, d, true)
	d.fireJob(job)
	if d.HasJobs() || d.timers[job.ID] != nil {
		t.Error("a job deleted during its run was scheduled again")
	}
}

func TestFireJob_ExpiredJobIsRemoved(t *testing.T) {
	d := NewDriver("", func(CronJob) (types.PID, error) {
		t.Error("expired job ran")
		return 1, nil
	})
	defer d.Close()
	job := addJob(t, d, false)
	job.CreatedAt = time.Now().Add(-NonDurableExpiry - time.Hour)
	d.fireJob(job)
	if d.HasJobs() {
		t.Error("expired job still keeps the daemon alive")
	}
}

func TestCronCreate_RemembersProject(t *testing.T) {
	d := NewDriver("", nil)
	defer d.Close()
	f := &CronFile{driver: d}
	f.SetProjectConfig(&config.ProjectConfig{ProjectDir: "/work/proj"})
	if err := f.Write(context.Background(), []byte(`{"schedule":"@hourly","prompt":"p"}`)); err != nil {
		t.Fatal(err)
	}
	if jobs := d.store.List(); len(jobs) != 1 || jobs[0].ProjectDir != "/work/proj" {
		t.Errorf("jobs = %+v", jobs)
	}
}
