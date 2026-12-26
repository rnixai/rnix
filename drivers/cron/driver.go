package cron

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

// SpawnFunc is called when a cron job triggers. It spawns a new agent process.
// Returns the PID of the spawned process.
type SpawnFunc func(job CronJob) (types.PID, error)

// CronDriver manages scheduled recurring jobs.
type CronDriver struct {
	store   *JobStore
	spawn   SpawnFunc
	limits  func(job *CronJob) error
	running func(pid types.PID) bool
	timers  map[string]*time.Timer
	lastPID map[string]types.PID // job ID → process of its latest run
	mu      sync.Mutex
	done    chan struct{}
	closed  bool
}

// Compile-time interface check.
var _ vfs.ToolDescriptor = (*CronDriver)(nil)

// NewDriver creates a new CronDriver.
func NewDriver(dataDir string, spawn SpawnFunc) *CronDriver {
	return &CronDriver{
		store:  NewJobStore(dataDir),
		spawn:  spawn,
		timers: make(map[string]*time.Timer),
		lastPID: make(map[string]types.PID),
		done:   make(chan struct{}),
	}
}

// SetLimitsFunc sets the function that fills in the restrictions of the process
// job.CreatorPID when it creates a job. Call it before the device is used.
func (d *CronDriver) SetLimitsFunc(fn func(job *CronJob) error) { d.limits = fn }

// SetRunningFunc sets the function that reports whether the process of an earlier
// run has not ended yet. A job whose previous run is still going skips the due
// run, so that slow jobs do not pile up. Call it before the device is used.
func (d *CronDriver) SetRunningFunc(fn func(pid types.PID) bool) { d.running = fn }

// LoadAndStart loads persisted jobs and starts their timers.
func (d *CronDriver) LoadAndStart() error {
	if err := d.store.Load(); err != nil {
		return err
	}

	d.store.PruneExpired()

	for _, job := range d.store.List() {
		d.scheduleJob(job)
	}
	return nil
}

// Close stops all timers and cleans up.
func (d *CronDriver) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.closed {
		return
	}
	d.closed = true
	close(d.done)

	for id, timer := range d.timers {
		timer.Stop()
		delete(d.timers, id)
	}
}

// ToolDefs returns the VFS tool definitions for the cron device.
func (d *CronDriver) ToolDefs() []vfs.ToolDef {
	return []vfs.ToolDef{
		{
			Name:              "CronCreate",
			Description:       loadPrompt("CronCreate"),
			IsReadOnly:        false,
			IsConcurrencySafe: false,
			IsDestructive:     false,
			ShouldDefer:       true,
			SearchHint:        "cron schedule timer periodic recurring",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"schedule": map[string]any{
						"type":        "string",
						"description": "5-field cron expression (e.g. \"*/5 * * * *\")",
					},
					"prompt": map[string]any{
						"type":        "string",
						"description": "Prompt to enqueue at each fire time",
					},
					"agent": map[string]any{
						"type":        "string",
						"description": "Optional agent name (default: stem)",
					},
					"durable": map[string]any{
						"type":        "boolean",
						"description": "If true, persist across restarts",
					},
				},
				"required": []string{"schedule", "prompt"},
			},
		},
		{
			Name:              "CronList",
			Description:       loadPrompt("CronList"),
			IsReadOnly:        true,
			IsConcurrencySafe: false,
			IsDestructive:     false,
			ShouldDefer:       true,
			SearchHint:        "cron list scheduled jobs",
			Parameters: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			Name:              "CronDelete",
			Description:       loadPrompt("CronDelete"),
			IsReadOnly:        false,
			IsConcurrencySafe: false,
			IsDestructive:     false,
			ShouldDefer:       true,
			SearchHint:        "cron delete remove job",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id": map[string]any{
						"type":        "string",
						"description": "Cron job ID to delete",
					},
				},
				"required": []string{"id"},
			},
		},
	}
}

// FileFactory returns a VFS file factory for the cron device.
func FileFactory(d *CronDriver) vfs.VFSFileFactory {
	return func(subpath string, flags vfs.OpenFlag, workDir string) (vfs.VFSFile, error) {
		return &CronFile{
			driver:     d,
			devicePath: "/dev/cron" + subpath,
		}, nil
	}
}

// CronFile is a per-open VFS file handle for the cron device.
type CronFile struct {
	driver     *CronDriver
	devicePath string
	projectDir string
	callerPID  types.PID
	buf        []byte
	requested  bool // a request was handled; its result is or was in buf
	closed     bool
}

// SetProjectConfig implements vfs.ProjectConfigAware: jobs run in the project of
// the process that created them.
func (f *CronFile) SetProjectConfig(cfg any) {
	if pc, ok := cfg.(*config.ProjectConfig); ok && pc != nil {
		f.projectDir = pc.ProjectDir
	}
}

// SetCallerProcessInfo implements vfs.CallerProcessInfoAware.
func (f *CronFile) SetCallerProcessInfo(pid types.PID, _ int) { f.callerPID = pid }

func (f *CronFile) Write(_ context.Context, data []byte) error {
	if f.closed {
		return &types.DriverError{Op: "write", Device: f.devicePath, Err: fmt.Errorf("file closed"), Code: types.ErrInvalid}
	}

	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return &types.DriverError{Op: "write", Device: f.devicePath, Err: fmt.Errorf("invalid JSON: %w", err), Code: types.ErrInvalid}
	}

	op := f.detectOp(raw)
	var result any
	var err error

	switch op {
	case "create":
		result, err = f.opCreate(raw)
	case "list":
		result, err = f.opList()
	case "delete":
		result, err = f.opDelete(raw)
	default:
		err = &types.DriverError{Op: "write", Device: f.devicePath, Err: fmt.Errorf("cannot determine operation"), Code: types.ErrInvalid}
	}

	if err != nil {
		return err
	}

	f.buf, _ = json.Marshal(result)
	f.requested = true
	return nil
}

func (f *CronFile) Read(_ int) ([]byte, error) {
	if f.closed {
		return nil, &types.DriverError{Op: "read", Device: f.devicePath, Err: fmt.Errorf("file closed"), Code: types.ErrInvalid}
	}
	if f.buf == nil && !f.requested {
		// A tool call without arguments reaches the device as a bare read:
		// that is CronList.
		if err := f.Write(context.Background(), []byte("{}")); err != nil {
			return nil, err
		}
	}
	if f.buf == nil {
		return nil, &types.DriverError{Op: "read", Device: f.devicePath, Err: fmt.Errorf("no data available"), Code: types.ErrInvalid}
	}
	data := f.buf
	f.buf = nil
	return data, nil
}

func (f *CronFile) Close() error {
	if f.closed {
		return &types.DriverError{Op: "close", Device: f.devicePath, Err: fmt.Errorf("already closed"), Code: types.ErrInvalid}
	}
	f.closed = true
	return nil
}

func (f *CronFile) Stat() (vfs.FileStat, error) {
	return vfs.FileStat{
		DevicePath: f.devicePath,
		IsDevice:   true,
	}, nil
}

func (f *CronFile) detectOp(raw map[string]any) string {
	if _, ok := raw["schedule"]; ok {
		return "create"
	}
	if _, ok := raw["id"]; ok {
		return "delete"
	}
	return "list"
}

func (f *CronFile) opCreate(raw map[string]any) (*CronJob, error) {
	schedule, _ := raw["schedule"].(string)
	prompt, _ := raw["prompt"].(string)
	agent, _ := raw["agent"].(string)
	durable, _ := raw["durable"].(bool)

	if schedule == "" {
		return nil, &types.DriverError{Op: "CronCreate", Device: f.devicePath, Err: fmt.Errorf("schedule is required"), Code: types.ErrInvalid}
	}
	if prompt == "" {
		return nil, &types.DriverError{Op: "CronCreate", Device: f.devicePath, Err: fmt.Errorf("prompt is required"), Code: types.ErrInvalid}
	}
	if agent == "" {
		agent = "stem"
	}

	expr, err := ParseCron(schedule)
	if err != nil {
		return nil, &types.DriverError{Op: "CronCreate", Device: f.devicePath, Err: fmt.Errorf("invalid schedule: %w", err), Code: types.ErrInvalid}
	}

	nextRun := expr.NextAfter(time.Now())
	if nextRun.IsZero() {
		return nil, &types.DriverError{Op: "CronCreate", Device: f.devicePath, Err: fmt.Errorf("invalid schedule: no date matches %q", schedule), Code: types.ErrInvalid}
	}

	spec := CronJob{Schedule: schedule, Prompt: prompt, Agent: agent, ProjectDir: f.projectDir, Durable: durable, NextRun: nextRun}
	if f.driver.limits != nil && f.callerPID > 0 {
		spec.CreatorPID = f.callerPID
		if err := f.driver.limits(&spec); err != nil {
			return nil, &types.DriverError{Op: "CronCreate", Device: f.devicePath, Err: err, Code: types.ErrInternal}
		}
	}
	job, err := f.driver.store.Add(spec)
	if err != nil {
		return nil, &types.DriverError{Op: "CronCreate", Device: f.devicePath, Err: err, Code: types.ErrResourceExhausted}
	}

	f.driver.scheduleJob(job)

	return job, nil
}

func (f *CronFile) opList() ([]*CronJob, error) {
	jobs := f.driver.store.List()
	if jobs == nil {
		jobs = []*CronJob{} // "[]", not "null", for the model
	}
	return jobs, nil
}

func (f *CronFile) opDelete(raw map[string]any) (map[string]any, error) {
	id, _ := raw["id"].(string)
	if id == "" {
		return nil, &types.DriverError{Op: "CronDelete", Device: f.devicePath, Err: fmt.Errorf("id is required"), Code: types.ErrInvalid}
	}

	if !f.driver.deleteJob(id) {
		return nil, &types.DriverError{Op: "CronDelete", Device: f.devicePath, Err: fmt.Errorf("job %q not found", id), Code: types.ErrNotFound}
	}

	return map[string]any{"deleted": id}, nil
}

// scheduleJob sets up a timer for the next run of a cron job. A nil job, or one
// deleted in the meantime, is not scheduled.
func (d *CronDriver) scheduleJob(job *CronJob) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.closed || job == nil || d.store.Get(job.ID) == nil {
		return
	}

	if time.Until(job.NextRun) < 0 {
		// The run was missed (daemon not running): continue with the next one.
		expr, err := ParseCron(job.Schedule)
		if err != nil {
			return
		}
		if job = d.store.SetNextRun(job.ID, expr.NextAfter(time.Now())); job == nil {
			return
		}
	}
	if job.NextRun.IsZero() {
		log.Printf("[cron] job %s: no valid next run time, disabling", job.ID)
		return
	}

	d.timers[job.ID] = time.AfterFunc(time.Until(job.NextRun), func() {
		d.fireJob(job)
	})
}

// fireJob executes a cron job and reschedules it.
func (d *CronDriver) fireJob(job *CronJob) {
	// Check if we're shutting down
	select {
	case <-d.done:
		return
	default:
	}

	if job.expired(time.Now()) {
		log.Printf("[cron] job %s expired, removing", job.ID)
		d.deleteJob(job.ID)
		return
	}

	if d.store.Get(job.ID) == nil {
		return // deleted while the timer fired
	}
	expr, err := ParseCron(job.Schedule)
	if err != nil {
		log.Printf("[cron] job %s: invalid schedule: %v", job.ID, err)
		return
	}

	d.mu.Lock()
	last := d.lastPID[job.ID]
	d.mu.Unlock()
	if last > 0 && d.running != nil && d.running(last) {
		log.Printf("[cron] job %s: previous run (PID %d) has not ended, skipping this one", job.ID, last)
		d.scheduleJob(d.store.RecordSkip(job.ID, expr.NextAfter(time.Now())))
		return
	}

	// Spawn the agent process
	if d.spawn != nil {
		pid, err := d.spawn(*job)
		if err != nil {
			log.Printf("[cron] job %s spawn failed (agent=%s): %v", job.ID, job.Agent, err)
		} else {
			log.Printf("[cron] job %s spawned PID %d", job.ID, pid)
			d.mu.Lock()
			d.lastPID[job.ID] = pid
			d.mu.Unlock()
		}
	}

	d.scheduleJob(d.store.RecordRun(job.ID, expr.NextAfter(time.Now())))
}

// deleteJob stops and removes a job. It reports false if there is no such job.
func (d *CronDriver) deleteJob(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if timer, ok := d.timers[id]; ok {
		timer.Stop()
		delete(d.timers, id)
	}
	delete(d.lastPID, id)
	return d.store.Delete(id)
}

// HasJobs reports whether any job is waiting for its next run.
func (d *CronDriver) HasJobs() bool { return d.store.Count() > 0 }
