package cron

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

func TestCronCreate_KeepsCreatorsLimits(t *testing.T) {
	dir := t.TempDir()
	d := NewDriver(dir, nil)
	defer d.Close()
	var limitsErr error
	d.SetLimitsFunc(func(job *CronJob) error {
		if job.CreatorPID != 7 {
			t.Errorf("CreatorPID = %d", job.CreatorPID)
		}
		job.AllowedDevices, job.AllowedTools, job.DeniedDevices = []string{"/dev/fs"}, []string{"Read"}, []string{"/dev/web"}
		return limitsErr
	})
	create := func() error {
		f, err := FileFactory(d)("/create", vfs.O_RDWR, "")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		f.(vfs.CallerProcessInfoAware).SetCallerProcessInfo(types.PID(7), 0)
		return f.Write(context.Background(), []byte(`{"schedule":"@daily","prompt":"p","durable":true}`))
	}
	if err := create(); err != nil {
		t.Fatal(err)
	}

	reloaded := NewJobStore(dir)
	if err := reloaded.Load(); err != nil {
		t.Fatal(err)
	}
	jobs := reloaded.List()
	if len(jobs) != 1 || !slices.Equal(jobs[0].AllowedDevices, []string{"/dev/fs"}) ||
		!slices.Equal(jobs[0].AllowedTools, []string{"Read"}) || !slices.Equal(jobs[0].DeniedDevices, []string{"/dev/web"}) {
		t.Errorf("jobs after a restart = %+v", jobs)
	}

	limitsErr = errors.New("unknown process")
	if err := create(); err == nil {
		t.Error("a job whose limits are unknown must not be created")
	}
}
