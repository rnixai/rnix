package cron

import (
	"cmp"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rnixai/rnix/internal/atomicfile"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/internal/xsync"
)

// CronJob represents a scheduled cron job.
type CronJob struct {
	ID         string    `json:"id"`
	Schedule   string    `json:"schedule"`
	Prompt     string    `json:"prompt"`
	Agent      string    `json:"agent"`
	Durable    bool      `json:"durable"`
	ProjectDir string    `json:"project_dir,omitempty"` // project of the creating process; empty = none
	CreatorPID types.PID `json:"creator_pid"`

	// Restrictions of the creating process; its jobs run under them too.
	AllowedDevices []string `json:"allowed_devices,omitempty"`
	AllowedTools   []string `json:"allowed_tools,omitempty"`
	DeniedDevices  []string `json:"denied_devices,omitempty"`

	CreatedAt  time.Time `json:"created_at"`
	NextRun    time.Time `json:"next_run"`
	LastRun    time.Time `json:"last_run,omitzero"`
	RunCount   int       `json:"run_count"`
	SkipCount  int       `json:"skip_count,omitempty"` // due runs skipped because the previous one had not ended
}

// JobStore manages cron job persistence and lookup.
type JobStore struct {
	jobs    *xsync.SyncMap[string, *CronJob]
	counter atomic.Int64
	mu      sync.Mutex // serializes every change, so none is lost or undone
	dataDir string
}

// MaxActiveJobs is the maximum number of concurrent cron jobs.
const MaxActiveJobs = 50

// NonDurableExpiry is how long non-durable jobs live before auto-expiry.
const NonDurableExpiry = 7 * 24 * time.Hour

// NewJobStore creates a new job store.
// dataDir is the path for persisting durable jobs (e.g., ".rnix/data/cron").
func NewJobStore(dataDir string) *JobStore {
	return &JobStore{
		jobs:    xsync.NewSyncMap[string, *CronJob](),
		dataDir: dataDir,
	}
}

// Count returns the number of active jobs.
func (s *JobStore) Count() int {
	count := 0
	s.jobs.Range(func(_ string, _ *CronJob) bool {
		count++
		return true
	})
	return count
}

// Add stores spec as a new job with a fresh ID, and persists it if durable.
func (s *JobStore) Add(spec CronJob) (*CronJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.Count() >= MaxActiveJobs {
		return nil, fmt.Errorf("maximum %d active cron jobs reached", MaxActiveJobs)
	}

	id := fmt.Sprintf("cron-%d", s.counter.Add(1))
	job := &spec
	job.ID = id
	job.CreatedAt = time.Now()

	s.jobs.Store(id, job)

	if job.Durable {
		if err := s.persist(); err != nil {
			s.jobs.Delete(id) // the caller reports a failure and does not schedule it
			return nil, fmt.Errorf("persist failed: %w", err)
		}
	}

	return job, nil
}

// Get returns a job by ID.
func (s *JobStore) Get(id string) *CronJob {
	job, ok := s.jobs.Load(id)
	if !ok {
		return nil
	}
	return job
}

// Delete removes a job by ID.
func (s *JobStore) Delete(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.jobs.Load(id)
	if !ok {
		return false
	}
	s.jobs.Delete(id)
	if err := s.persist(); err != nil {
		log.Printf("[cron] job %s deleted, but it may come back after a restart: %v", id, err)
	}
	return true
}

// List returns all active jobs, oldest first.
func (s *JobStore) List() []*CronJob {
	var result []*CronJob
	s.jobs.Range(func(_ string, job *CronJob) bool {
		result = append(result, job)
		return true
	})
	slices.SortFunc(result, func(a, b *CronJob) int {
		return cmp.Or(cmp.Compare(len(a.ID), len(b.ID)), cmp.Compare(a.ID, b.ID)) // cron-9 before cron-10
	})
	return result
}

// RecordRun counts one run of the job and sets its next run time. It returns the
// updated job, or nil if the job was deleted in the meantime.
func (s *JobStore) RecordRun(id string, nextRun time.Time) *CronJob {
	return s.update(id, func(job *CronJob) {
		job.LastRun = time.Now()
		job.NextRun = nextRun
		job.RunCount++
	})
}

// RecordSkip counts a due run that was skipped and sets the next run time.
func (s *JobStore) RecordSkip(id string, nextRun time.Time) *CronJob {
	return s.update(id, func(job *CronJob) {
		job.NextRun = nextRun
		job.SkipCount++
	})
}

// SetNextRun moves the next run time without counting a run.
func (s *JobStore) SetNextRun(id string, nextRun time.Time) *CronJob {
	return s.update(id, func(job *CronJob) { job.NextRun = nextRun })
}

func (s *JobStore) update(id string, change func(*CronJob)) *CronJob {
	s.mu.Lock()
	defer s.mu.Unlock()

	job, ok := s.jobs.Load(id)
	if !ok {
		return nil
	}
	// Clone the job to avoid races with concurrent List/Marshal
	updated := *job
	change(&updated)
	s.jobs.Store(id, &updated)
	if updated.Durable {
		_ = s.persist()
	}
	return &updated
}

// expired reports whether a non-durable job has outlived NonDurableExpiry.
func (j *CronJob) expired(now time.Time) bool {
	return !j.Durable && now.Sub(j.CreatedAt) > NonDurableExpiry
}

// PruneExpired removes non-durable jobs older than NonDurableExpiry.
func (s *JobStore) PruneExpired() int {
	now := time.Now()
	var expired []string
	s.jobs.Range(func(id string, job *CronJob) bool {
		if job.expired(now) {
			expired = append(expired, id)
		}
		return true
	})
	for _, id := range expired {
		s.jobs.Delete(id)
	}
	return len(expired)
}

// Load reads durable jobs from disk.
func (s *JobStore) Load() error {
	path := filepath.Join(s.dataDir, "jobs.json")
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read jobs file: %w", err)
	}

	var jobs []*CronJob
	if err := json.Unmarshal(data, &jobs); err != nil {
		return fmt.Errorf("parse jobs file: %w", err)
	}

	var maxID int64
	for _, job := range jobs {
		s.jobs.Store(job.ID, job)
		// Extract numeric suffix to restore counter
		var num int64
		if _, err := fmt.Sscanf(job.ID, "cron-%d", &num); err == nil && num > maxID {
			maxID = num
		}
	}
	s.counter.Store(maxID)

	return nil
}

// persist writes all durable jobs to disk atomically.
func (s *JobStore) persist() error {
	if s.dataDir == "" {
		return nil
	}

	var durableJobs []*CronJob
	s.jobs.Range(func(_ string, job *CronJob) bool {
		if job.Durable {
			durableJobs = append(durableJobs, job)
		}
		return true
	})

	if err := os.MkdirAll(s.dataDir, 0o700); err != nil {
		return err
	}

	data, err := json.MarshalIndent(durableJobs, "", "  ")
	if err != nil {
		return err
	}

	path := filepath.Join(s.dataDir, "jobs.json")
	return atomicfile.WriteFile(path, data, 0o600)
}
