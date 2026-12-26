package kernel

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/rnixai/rnix/internal/atomicfile"
	"github.com/rnixai/rnix/internal/types"
)

// BehaviorSample records a single agent execution's behavioral summary.
type BehaviorSample struct {
	AgentTemplate string         `json:"agent_template"`
	SyscallCounts map[string]int `json:"syscall_counts"`
	DeviceAccess  []string       `json:"device_access"`
	TokensUsed    int            `json:"tokens_used"`
	TokenRate     float64        `json:"token_rate"`
	DurationMs    int64          `json:"duration_ms"`
	ExitNormal    bool           `json:"exit_normal"`
	Timestamp     time.Time      `json:"timestamp"`
}

// NormalProfile describes the normal behavior range for an agent template.
// Computed from historical BehaviorSample data using statistical methods.
type NormalProfile struct {
	AgentTemplate    string             `json:"agent_template"`
	SampleCount      int                `json:"sample_count"`
	SyscallMean      map[string]float64 `json:"syscall_mean"`
	SyscallStdDev    map[string]float64 `json:"syscall_std_dev"`
	SyscallMax       map[string]float64 `json:"syscall_max,omitempty"` // per-syscall max observed in any single sample (IN-3 F2); nil on legacy profiles
	TokenRateMean    float64            `json:"token_rate_mean"`
	TokenRateStdDev  float64            `json:"token_rate_std_dev"`
	DurationMeanMs   float64            `json:"duration_mean_ms"`
	DurationStdDevMs float64            `json:"duration_std_dev_ms"`
	LastUpdated      time.Time          `json:"last_updated"`
}

// MinSamplesForProfile is the minimum number of samples required to build a NormalProfile.
const MinSamplesForProfile = 5

// ComputeProfile builds a NormalProfile from historical behavior samples.
// Returns nil if fewer than minSamples samples are provided.
func ComputeProfile(agentTemplate string, samples []BehaviorSample, minSamples int) *NormalProfile {
	if len(samples) < minSamples {
		return nil
	}

	n := float64(len(samples))

	// Aggregate syscall names across all samples
	syscallSums := make(map[string]float64)
	for _, s := range samples {
		for name, count := range s.SyscallCounts {
			syscallSums[name] += float64(count)
		}
	}

	// Compute syscall means
	syscallMean := make(map[string]float64, len(syscallSums))
	for name, sum := range syscallSums {
		syscallMean[name] = sum / n
	}

	// Compute syscall standard deviations
	syscallStdDev := make(map[string]float64, len(syscallMean))
	for name, mean := range syscallMean {
		var sumSqDiff float64
		for _, s := range samples {
			diff := float64(s.SyscallCounts[name]) - mean
			sumSqDiff += diff * diff
		}
		syscallStdDev[name] = math.Sqrt(sumSqDiff / n)
	}

	// Compute per-syscall max observed in any single sample (IN-3 F2)
	syscallMax := make(map[string]float64, len(syscallMean))
	for _, s := range samples {
		for name, count := range s.SyscallCounts {
			if float64(count) > syscallMax[name] {
				syscallMax[name] = float64(count)
			}
		}
	}

	// Compute token rate mean and stddev
	var tokenRateSum float64
	for _, s := range samples {
		tokenRateSum += s.TokenRate
	}
	tokenRateMean := tokenRateSum / n

	var tokenRateSqSum float64
	for _, s := range samples {
		diff := s.TokenRate - tokenRateMean
		tokenRateSqSum += diff * diff
	}
	tokenRateStdDev := math.Sqrt(tokenRateSqSum / n)

	// Compute duration mean and stddev
	var durationSum float64
	for _, s := range samples {
		durationSum += float64(s.DurationMs)
	}
	durationMean := durationSum / n

	var durationSqSum float64
	for _, s := range samples {
		diff := float64(s.DurationMs) - durationMean
		durationSqSum += diff * diff
	}
	durationStdDev := math.Sqrt(durationSqSum / n)

	return &NormalProfile{
		AgentTemplate:    agentTemplate,
		SampleCount:      len(samples),
		SyscallMean:      syscallMean,
		SyscallStdDev:    syscallStdDev,
		SyscallMax:       syscallMax,
		TokenRateMean:    tokenRateMean,
		TokenRateStdDev:  tokenRateStdDev,
		DurationMeanMs:   durationMean,
		DurationStdDevMs: durationStdDev,
		LastUpdated:      time.Now(),
	}
}

// --- ImmuneStore: persistence engine ---

// ImmuneStore manages behavior sample persistence and NormalProfile read/write.
// Data is stored in baseDir (typically $PROJECT/.rnix/immune/).
type ImmuneStore struct {
	mu      sync.Mutex
	baseDir string
}

// NewImmuneStore creates a new ImmuneStore rooted at baseDir.
func NewImmuneStore(baseDir string) *ImmuneStore {
	return &ImmuneStore{baseDir: baseDir}
}

// RecordSample appends a behavior sample to the agent template's JSONL file.
func (s *ImmuneStore) RecordSample(sample BehaviorSample) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.MkdirAll(s.baseDir, 0o700); err != nil {
		return err
	}

	filePath := filepath.Join(s.baseDir, sample.AgentTemplate+".jsonl")
	f, err := os.OpenFile(filePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()

	data, err := json.Marshal(sample)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	_, err = f.Write(data)
	return err
}

// GetSamples reads all historical behavior samples for the given agent template.
// Returns an empty slice if no file exists.
func (s *ImmuneStore) GetSamples(agentTemplate string) ([]BehaviorSample, error) {
	filePath := filepath.Join(s.baseDir, agentTemplate+".jsonl")
	f, err := os.Open(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return []BehaviorSample{}, nil
		}
		return nil, err
	}
	defer f.Close()

	var samples []BehaviorSample
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var sample BehaviorSample
		if err := json.Unmarshal(line, &sample); err != nil {
			return nil, err
		}
		samples = append(samples, sample)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if samples == nil {
		samples = []BehaviorSample{}
	}
	return samples, nil
}

// SaveProfile saves a NormalProfile to disk as a complete JSON file.
func (s *ImmuneStore) SaveProfile(profile *NormalProfile) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	profileDir := filepath.Join(s.baseDir, "profiles")
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		return err
	}

	filePath := filepath.Join(profileDir, profile.AgentTemplate+"-profile.json")
	data, err := json.Marshal(profile)
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(filePath, data, 0o600)
}

// LoadProfile loads a NormalProfile from disk.
// Returns nil, nil if the file does not exist (not an error).
func (s *ImmuneStore) LoadProfile(agentTemplate string) (*NormalProfile, error) {
	filePath := filepath.Join(s.baseDir, "profiles", agentTemplate+"-profile.json")
	data, err := os.ReadFile(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	var profile NormalProfile
	if err := json.Unmarshal(data, &profile); err != nil {
		return nil, err
	}
	return &profile, nil
}

// RewriteThreats replaces the threat memory file (threats.jsonl) with the
// given signatures. This is the only write path for threat memory (IN-3 F3):
// the in-memory list is the source of truth (upsert / TTL / cap / forget
// applied there) and is flushed here as a whole.
//
// Written via temp file + rename so a crash mid-write cannot truncate the
// threat memory: whole-file rewrite would otherwise lose every signature,
// where the previous append-only path risked only the last line.
func (s *ImmuneStore) RewriteThreats(threats []ThreatSignature) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.MkdirAll(s.baseDir, 0o700); err != nil {
		return err
	}

	var buf []byte
	for _, sig := range threats {
		data, err := json.Marshal(sig)
		if err != nil {
			return err
		}
		buf = append(buf, data...)
		buf = append(buf, '\n')
	}

	target := filepath.Join(s.baseDir, "threats.jsonl")
	tmp, err := os.CreateTemp(s.baseDir, ".threats-*.jsonl")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		// No-op once the rename succeeded; cleans up on any early return.
		_ = os.Remove(tmpName)
	}()

	if _, err := tmp.Write(buf); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return err
	}
	return os.Rename(tmpName, target)
}

// LoadThreats loads all threat signatures from the threat memory file.
// Returns an empty slice if the file does not exist.
func (s *ImmuneStore) LoadThreats() ([]ThreatSignature, error) {
	filePath := filepath.Join(s.baseDir, "threats.jsonl")
	f, err := os.Open(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return []ThreatSignature{}, nil
		}
		return nil, err
	}
	defer f.Close()

	var threats []ThreatSignature
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var sig ThreatSignature
		if err := json.Unmarshal(line, &sig); err != nil {
			return nil, err
		}
		threats = append(threats, sig)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if threats == nil {
		threats = []ThreatSignature{}
	}
	return threats, nil
}

// LoadAllProfiles loads all saved NormalProfiles from the profiles directory.
func (s *ImmuneStore) LoadAllProfiles() (map[string]*NormalProfile, error) {
	profileDir := filepath.Join(s.baseDir, "profiles")
	entries, err := os.ReadDir(profileDir)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]*NormalProfile{}, nil
		}
		return nil, err
	}

	profiles := make(map[string]*NormalProfile)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if len(name) <= len("-profile.json") {
			continue
		}
		if name[len(name)-len("-profile.json"):] != "-profile.json" {
			continue
		}

		filePath := filepath.Join(profileDir, name)
		data, err := os.ReadFile(filePath)
		var profile NormalProfile
		if err == nil {
			err = json.Unmarshal(data, &profile)
		}
		if err != nil {
			// One damaged file must not disable every other profile.
			log.Printf("[immune] skip profile %s: %v", filePath, err)
			continue
		}
		profiles[profile.AgentTemplate] = &profile
	}
	return profiles, nil
}

// immuneSyscalls are the calls a process makes itself, the only events that
// describe its behavior. Everything else on the event stream is left out:
// driver events (Driver*), whose number depends on how the model chunks its
// output, and events the kernel emits about a process (HeartbeatMonitor, Kill,
// Suspend, Compact, ...).
var immuneSyscalls = map[string]struct{}{
	"Open": {}, "Read": {}, "Write": {}, "Close": {},
	"Mount": {}, "Unmount": {},
	"CtxAlloc": {}, "CtxRead": {}, "CtxWrite": {},
	"Spawn": {}, "SpawnSupervisor": {}, "SpawnThread": {}, "JoinThread": {},
	"SpawnCoroutine": {}, "ResumeCoroutine": {}, "Yield": {},
	"Signal": {}, "SignalTree": {}, "SigBlock": {}, "SigUnblock": {}, "Recv": {},
}

func isImmuneSyscall(name string) bool {
	_, ok := immuneSyscalls[name]
	return ok
}

// baselineSamples returns the samples that describe normal behavior: runs that
// ended normally and took measurable time (replayed and test runs take none).
// Counts recorded before immuneSyscalls existed are reduced to it.
func baselineSamples(samples []BehaviorSample) []BehaviorSample {
	out := make([]BehaviorSample, 0, len(samples))
	for _, s := range samples {
		if !s.ExitNormal || s.DurationMs <= 0 {
			continue
		}
		counts := make(map[string]int, len(s.SyscallCounts))
		for name, n := range s.SyscallCounts {
			if isImmuneSyscall(name) {
				counts[name] = n
			}
		}
		s.SyscallCounts = counts
		out = append(out, s)
	}
	return out
}

// dropForeignMetrics removes statistics of events that are not syscalls from a
// profile saved by an earlier version.
func dropForeignMetrics(p *NormalProfile) {
	for _, m := range []map[string]float64{p.SyscallMean, p.SyscallStdDev, p.SyscallMax} {
		maps.DeleteFunc(m, func(name string, _ float64) bool { return !isImmuneSyscall(name) })
	}
}

// --- BehaviorCollector: runtime behavior aggregation ---

// BehaviorCollector monitors a single process and aggregates SyscallEvent data.
type BehaviorCollector struct {
	mu            sync.Mutex
	pid           types.PID
	agentTemplate string
	projectID     string // immune store bucket this process's data lands in (IN-3 F6)
	startTime     time.Time
	syscallCounts map[string]int
	deviceAccess  map[string]struct{}
	reported      map[string]int // syscall → count at the last alert
	partial       bool           // counts miss what happened before a restart; see OnProcessResume
}

// realertFactor is how far a count must grow past the last alert before the
// same syscall of the same process is reported again.
const realertFactor = 2

// shouldReport records an alert for syscall at count and reports whether it is
// new: the first for this syscall, or a clear escalation of the last one.
func (c *BehaviorCollector) shouldReport(syscall string, count int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if last, ok := c.reported[syscall]; ok && count < last*realertFactor {
		return false
	}
	if c.reported == nil {
		c.reported = make(map[string]int)
	}
	c.reported[syscall] = count
	return true
}

// NewBehaviorCollector creates a new BehaviorCollector for the given process.
// projectID selects the per-project immune store bucket ("global" when the
// process has no project context).
func NewBehaviorCollector(pid types.PID, agentTemplate, projectID string) *BehaviorCollector {
	return &BehaviorCollector{
		pid:           pid,
		agentTemplate: agentTemplate,
		projectID:     projectID,
		startTime:     time.Now(),
		syscallCounts: make(map[string]int),
		deviceAccess:  make(map[string]struct{}),
	}
}

// Observe processes a SyscallEvent and updates behavior statistics.
func (c *BehaviorCollector) Observe(event types.SyscallEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.syscallCounts[event.Syscall]++

	// Extract device path from Args if present
	if args := event.Args; args != nil {
		if path, ok := args["path"].(string); ok && path != "" {
			c.deviceAccess[path] = struct{}{}
		}
		if device, ok := args["device"].(string); ok && device != "" {
			c.deviceAccess[device] = struct{}{}
		}
	}
}

// Finalize produces the final BehaviorSample when the process exits.
func (c *BehaviorCollector) Finalize(tokensUsed int, exitNormal bool) BehaviorSample {
	c.mu.Lock()
	defer c.mu.Unlock()

	duration := time.Since(c.startTime)
	durationMs := duration.Milliseconds()
	if durationMs == 0 && duration > 0 {
		durationMs = 1
	}

	var tokenRate float64
	if durationMs > 0 {
		tokenRate = float64(tokensUsed) / (float64(durationMs) / 1000.0)
	}

	// Convert device access set to sorted slice
	devices := make([]string, 0, len(c.deviceAccess))
	for d := range c.deviceAccess {
		devices = append(devices, d)
	}

	// Copy syscall counts
	counts := make(map[string]int, len(c.syscallCounts))
	maps.Copy(counts, c.syscallCounts)

	return BehaviorSample{
		AgentTemplate: c.agentTemplate,
		SyscallCounts: counts,
		DeviceAccess:  devices,
		TokensUsed:    tokensUsed,
		TokenRate:     tokenRate,
		DurationMs:    durationMs,
		ExitNormal:    exitNormal,
		Timestamp:     time.Now(),
	}
}

// GetSyscallCount returns the current cumulative count for the given syscall name.
func (c *BehaviorCollector) GetSyscallCount(syscallName string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.syscallCounts[syscallName]
}

// GetAgentTemplate returns the agent template name for this collector.
func (c *BehaviorCollector) GetAgentTemplate() string {
	return c.agentTemplate
}

// --- Anomaly Detection Types (Story 22.2) ---

// AnomalyType enumerates the kinds of anomalies the immune system can detect.
type AnomalyType string

const (
	AnomalySyscallFreq  AnomalyType = "syscall_freq"  // lifetime syscall count anomaly — see naming note below (IN-3 F6)
	AnomalyTokenRate    AnomalyType = "token_rate"     // token consumption rate anomaly
	AnomalyDeviceAccess AnomalyType = "device_access"  // unexpected device access anomaly
)

// Naming note (IN-3 F6): despite the name, "syscall_freq" is a lifetime-count
// check — it compares the process's cumulative call count for one syscall
// against full-run baseline totals. There is no time window and no rate. The
// enum string is kept as-is for on-disk / wire compatibility (threats.jsonl,
// AlertWire.Type, dashboard AlertTypeColor mapping).

// AnomalyAlert records a single anomaly detection event.
type AnomalyAlert struct {
	PID           types.PID   `json:"pid"`
	AgentTemplate string      `json:"agent_template"`
	Type          AnomalyType `json:"type"`
	Detail        string      `json:"detail"`    // human-readable description
	Deviation     float64     `json:"deviation"` // deviation multiplier (actual / mean)
	Timestamp     time.Time   `json:"timestamp"`
}

// ThreatSignature describes a known anomalous behavior pattern (antibody memory).
type ThreatSignature struct {
	ID            string      `json:"id"`
	Type          AnomalyType `json:"type"`
	AgentTemplate string      `json:"agent_template"`
	Metric        string      `json:"metric"`    // specific metric name (e.g., syscall name "Open", or "token_rate")
	Threshold     float64     `json:"threshold"` // deviation multiplier that triggered this signature
	CreatedAt     time.Time   `json:"created_at"`
}

// --- AnomalyDetector: statistical anomaly detection engine (Story 22.2) ---

// DefaultDeviationThreshold is the default deviation threshold (standard deviation multiplier).
// When actual value > mean + threshold * stddev, the behavior is considered anomalous.
// 3.0 corresponds to 99.7% confidence interval of a normal distribution.
const DefaultDeviationThreshold = 3.0

// minAnomalyFloor is the absolute lower gate for syscall-count anomalies
// (IN-3 F2): a handful of calls is never an anomaly, regardless of how rare
// the syscall is in the baseline. Kills the base-rate fallacy where a syscall
// seen in 1/N historical runs makes its first normal call show as an Nx
// deviation (mean=1/N, σ≈√(1/N) → cur=1 breaks mean+3σ whenever p≲0.1).
const minAnomalyFloor = 5.0

// histMaxGrowthFactor is the growth gate over the historical per-sample max
// (IN-3 F2): the current count must also exceed max-observed × this factor.
// Guards against heavy-tailed mixed workloads where mean+3σ sits below counts
// that past runs already reached legitimately (e.g. long multi-step tasks).
const histMaxGrowthFactor = 1.5

// AnomalyDetector detects behavioral anomalies by comparing runtime metrics against NormalProfiles.
type AnomalyDetector struct {
	threshold float64 // standard deviation multiplier
}

// NewAnomalyDetector creates a new AnomalyDetector with the given threshold.
func NewAnomalyDetector(threshold float64) *AnomalyDetector {
	return &AnomalyDetector{threshold: threshold}
}

// CheckSyscallAnomaly checks whether the current syscall count is anomalous.
// Returns nil if normal or if profile is nil / has no data for this syscall.
//
// Semantics (IN-3 F6 naming note applies): this is a lifetime-count check —
// currentCount is the process's cumulative count, compared against full-run
// baseline statistics. Three gates must ALL be exceeded (IN-3 F2):
//  1. cur > mean + threshold·σ (statistical gate)
//  2. cur > minAnomalyFloor (absolute floor — rare-syscall base-rate guard)
//  3. cur > histMax × histMaxGrowthFactor (growth gate; skipped when the
//     profile has no max data, e.g. legacy profiles without syscall_max)
func (d *AnomalyDetector) CheckSyscallAnomaly(
	pid types.PID,
	agentTemplate string,
	syscallName string,
	currentCount int,
	profile *NormalProfile,
) *AnomalyAlert {
	if profile == nil {
		return nil
	}

	mean, ok := profile.SyscallMean[syscallName]
	if !ok || mean == 0 {
		return nil
	}

	stddev := profile.SyscallStdDev[syscallName]
	upperBound := mean + d.threshold*stddev
	cur := float64(currentCount)

	if cur <= upperBound {
		return nil
	}
	if cur <= minAnomalyFloor {
		return nil
	}
	if histMax := profile.SyscallMax[syscallName]; histMax > 0 && cur <= histMax*histMaxGrowthFactor {
		return nil
	}

	deviation := cur / mean
	return &AnomalyAlert{
		PID:           pid,
		AgentTemplate: agentTemplate,
		Type:          AnomalySyscallFreq,
		Detail:        fmt.Sprintf("%s count %.0f exceeds baseline %.1f by %.1fx", syscallName, cur, mean, deviation),
		Deviation:     deviation,
		Timestamp:     time.Now(),
	}
}

// CheckTokenRateAnomaly checks whether the current token rate is anomalous.
// Returns nil if normal or if profile is nil / has zero mean.
func (d *AnomalyDetector) CheckTokenRateAnomaly(
	pid types.PID,
	agentTemplate string,
	currentRate float64,
	profile *NormalProfile,
) *AnomalyAlert {
	if profile == nil {
		return nil
	}

	mean := profile.TokenRateMean
	if mean == 0 {
		return nil
	}

	stddev := profile.TokenRateStdDev
	upperBound := mean + d.threshold*stddev

	if currentRate <= upperBound {
		return nil
	}

	deviation := currentRate / mean
	return &AnomalyAlert{
		PID:           pid,
		AgentTemplate: agentTemplate,
		Type:          AnomalyTokenRate,
		Detail:        fmt.Sprintf("token rate %.1f tok/s exceeds baseline %.1f tok/s by %.1fx", currentRate, mean, deviation),
		Deviation:     deviation,
		Timestamp:     time.Now(),
	}
}

// MatchThreat checks if the current behavior matches a known threat signature.
// Match criteria: same agent_template + same anomaly_type + same metric.
// Returns the first matching threat, or nil if no match.
func (d *AnomalyDetector) MatchThreat(
	agentTemplate string,
	anomalyType AnomalyType,
	metric string,
	threats []ThreatSignature,
) *ThreatSignature {
	for i := range threats {
		t := &threats[i]
		if t.AgentTemplate == agentTemplate && t.Type == anomalyType && t.Metric == metric {
			return t
		}
	}
	return nil
}

// --- ImmuneDaemon: core monitoring engine ---

// ImmuneDaemon is the security monitoring daemon.
// It passively monitors agent behavior through event-driven hooks (no polling).
//
// Storage layout (IN-3 F6): behavior data is bucketed per project under
// <baseDir>/<projectID>/{<template>.jsonl, profiles/, threats.jsonl}. The
// store passed to NewImmuneDaemon is the bucket root; per-bucket sub-stores
// are created lazily. Legacy top-level files (pre-bucketing) are ignored.
type ImmuneDaemon struct {
	mu           sync.RWMutex
	config       ImmuneConfig
	store        *ImmuneStore            // bucket root — do not read/write directly, use storeForLocked
	bucketStores map[string]*ImmuneStore // projectID → sub-store, lazily created
	profiles     map[string]*NormalProfile // key: projectID + "/" + template (immuneScopedKey)
	collectors   map[types.PID]*BehaviorCollector
	running      bool
	stopCh       chan struct{}

	// Story 22.2: anomaly detection and threat memory
	detector   *AnomalyDetector
	threats    map[string][]ThreatSignature // projectID → signatures (copy-on-write slices)
	alerts     map[types.PID]*AnomalyAlert
	suspendFn  func(pid types.PID) error
	suspending map[types.PID]bool // re-entrancy guard for suspendFn

	// flushMu serializes threat-memory snapshot+write pairs (IN-3 F3). Disk
	// writes happen outside d.mu (never hold the hot-path lock across I/O), so
	// without this two concurrent detections could each snapshot under d.mu and
	// then race to rename() — the older snapshot landing last would silently
	// drop the newer signature. Taking the snapshot INSIDE flushMu makes the
	// last writer always the freshest. Lock order: flushMu → d.mu, never the
	// reverse.
	flushMu sync.Mutex

	// Story 22.3: uptime tracking
	startedAt time.Time

	// Story 22.4: capability migration
	similarity  *SimilarityMatrix
	coopHistory map[string]map[string]int // agentA -> agentB -> count
	repStore    *ReputationStore
	migrateFunc MigrateFunc

	// Story 22.5: collaboration topology
	coopRecords map[string]map[string]*CoopRecord // agentA -> agentB -> typed record

	// Story 51.3: agent template→skills accumulator for similarity matrix feed
	agentSkills map[string][]string // template name → skill list (deduplicated by template)
	skillsMu    sync.Mutex          // held for a whole RecordAgentSkills call; taken before mu
}

// immuneGlobalBucket is the store bucket for processes without a project context.
const immuneGlobalBucket = "global"

// immuneScopedKey builds the in-memory profile key for a (project, template)
// pair. Statistics are project-scoped (IN-3 F6); similarity / cooperation
// remain agent-level and do NOT use scoped keys.
func immuneScopedKey(projectID, template string) string {
	if projectID == "" {
		projectID = immuneGlobalBucket
	}
	return projectID + "/" + template
}

// NewImmuneDaemon creates a new ImmuneDaemon backed by the given store and config.
// store is the bucket root: per-project data lives in subdirectories of it.
func NewImmuneDaemon(store *ImmuneStore, cfg ImmuneConfig) *ImmuneDaemon {
	return &ImmuneDaemon{
		config:       cfg,
		store:        store,
		bucketStores: make(map[string]*ImmuneStore),
		profiles:     make(map[string]*NormalProfile),
		collectors:   make(map[types.PID]*BehaviorCollector),
		threats:      make(map[string][]ThreatSignature),
		alerts:       make(map[types.PID]*AnomalyAlert),
		suspending:   make(map[types.PID]bool),
		stopCh:       make(chan struct{}),
	}
}

// storeForLocked returns (creating if needed) the sub-store for a project
// bucket. Caller must hold d.mu.
func (d *ImmuneDaemon) storeForLocked(projectID string) *ImmuneStore {
	if projectID == "" {
		projectID = immuneGlobalBucket
	}
	if s, ok := d.bucketStores[projectID]; ok {
		return s
	}
	s := NewImmuneStore(filepath.Join(d.store.baseDir, projectID))
	d.bucketStores[projectID] = s
	return s
}

// storeFor is the locking variant of storeForLocked.
func (d *ImmuneDaemon) storeFor(projectID string) *ImmuneStore {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.storeForLocked(projectID)
}

// listBuckets returns the projectID bucket directories under the store root.
// Legacy top-level files are not buckets and are skipped (IN-3 F6: ignoring
// them is the stock cleanup — polluted pre-bucketing data is never loaded).
func (d *ImmuneDaemon) listBuckets() ([]string, error) {
	entries, err := os.ReadDir(d.store.baseDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var buckets []string
	for _, e := range entries {
		if e.IsDir() && e.Name() != "profiles" {
			buckets = append(buckets, e.Name())
		}
	}
	return buckets, nil
}

// cleanThreats deduplicates (same template+type+metric keeps newest CreatedAt),
// drops signatures older than ttlDays (0 = never expire), and evicts the
// oldest beyond maxThreats (0 = no cap). Reports whether anything was removed.
func cleanThreats(threats []ThreatSignature, ttlDays, maxThreats int, now time.Time) ([]ThreatSignature, bool) {
	// Dedup: keep the newest signature per key, preserving first-seen order.
	type key struct {
		template string
		typ      AnomalyType
		metric   string
	}
	newest := make(map[key]ThreatSignature, len(threats))
	order := make([]key, 0, len(threats))
	for _, t := range threats {
		k := key{t.AgentTemplate, t.Type, t.Metric}
		if prev, ok := newest[k]; ok {
			if t.CreatedAt.After(prev.CreatedAt) {
				newest[k] = t
			}
		} else {
			newest[k] = t
			order = append(order, k)
		}
	}

	out := make([]ThreatSignature, 0, len(order))
	cutoff := time.Time{}
	if ttlDays > 0 {
		cutoff = now.AddDate(0, 0, -ttlDays)
	}
	for _, k := range order {
		t := newest[k]
		if !cutoff.IsZero() && t.CreatedAt.Before(cutoff) {
			continue
		}
		out = append(out, t)
	}

	if maxThreats > 0 && len(out) > maxThreats {
		sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
		out = out[len(out)-maxThreats:]
	}

	return out, len(out) != len(threats)
}

// upsertThreat returns a new slice with sig replacing any same-key entry or
// appended, evicting the oldest entry beyond maxThreats. Copy-on-write:
// readers holding the previous slice are never mutated under them.
func upsertThreat(threats []ThreatSignature, sig ThreatSignature, maxThreats int) []ThreatSignature {
	out := make([]ThreatSignature, 0, len(threats)+1)
	replaced := false
	for _, t := range threats {
		if t.AgentTemplate == sig.AgentTemplate && t.Type == sig.Type && t.Metric == sig.Metric {
			out = append(out, sig)
			replaced = true
			continue
		}
		out = append(out, t)
	}
	if !replaced {
		out = append(out, sig)
	}
	if maxThreats > 0 && len(out) > maxThreats {
		oldest := 0
		for i := range out {
			if out[i].CreatedAt.Before(out[oldest].CreatedAt) {
				oldest = i
			}
		}
		out = append(out[:oldest], out[oldest+1:]...)
	}
	return out
}

// SetDetector sets the anomaly detector engine.
func (d *ImmuneDaemon) SetDetector(detector *AnomalyDetector) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.detector = detector
}

// SetSuspendFunc sets the callback used to suspend (SIGPAUSE) a process.
// If nil, anomalies are recorded but processes are not suspended.
func (d *ImmuneDaemon) SetSuspendFunc(fn func(pid types.PID) error) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.suspendFn = fn
}

// IsWarnOnly returns whether the daemon is in warn-only mode. Nil-safe.
func (d *ImmuneDaemon) IsWarnOnly() bool {
	if d == nil {
		return false
	}
	return d.config.WarnOnly
}

// Start initializes the ImmuneDaemon and loads existing NormalProfiles and threat signatures.
func (d *ImmuneDaemon) Start() error {
	if d == nil {
		return nil
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if d.running {
		return nil
	}

	// Initialize default anomaly detector if none set (Story 22.2)
	if d.detector == nil {
		d.detector = NewAnomalyDetector(d.config.DeviationThreshold)
	}

	// Load profiles and threat signatures from per-project buckets (IN-3 F6).
	// Legacy top-level files are ignored — see listBuckets.
	d.profiles = make(map[string]*NormalProfile)
	d.threats = make(map[string][]ThreatSignature)
	buckets, err := d.listBuckets()
	if err != nil {
		return err
	}
	now := time.Now()
	for _, projectID := range buckets {
		sub := d.storeForLocked(projectID)

		profiles, err := sub.LoadAllProfiles()
		if err != nil {
			return err
		}
		for tpl, p := range profiles {
			dropForeignMetrics(p)
			d.profiles[immuneScopedKey(projectID, tpl)] = p
		}

		// Threat memory: non-fatal, continue without it (Story 22.2 behavior).
		threats, err := sub.LoadThreats()
		if err != nil {
			threats = []ThreatSignature{}
		}
		// One-time hygiene pass (IN-3 F3): dedup + TTL + cap, rewrite on change.
		// Signatures of events that are not syscalls are false positives of
		// earlier versions and go too.
		loaded := len(threats)
		threats = slices.DeleteFunc(threats, func(t ThreatSignature) bool {
			return t.Type == AnomalySyscallFreq && !isImmuneSyscall(t.Metric)
		})
		foreign := len(threats) != loaded
		cleaned, changed := cleanThreats(threats, d.config.ThreatTTLDays, d.config.MaxThreats, now)
		changed = changed || foreign
		d.threats[projectID] = cleaned
		if changed {
			if err := sub.RewriteThreats(cleaned); err != nil {
				log.Printf("[immune] warn: rewrite threats for bucket %q failed: %v", projectID, err)
			}
		}
	}

	d.startedAt = time.Now()
	d.running = true
	return nil
}

// Stop shuts down the ImmuneDaemon.
func (d *ImmuneDaemon) Stop() {
	if d == nil {
		return
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if !d.running {
		return
	}
	d.running = false
	close(d.stopCh)
}

// OnProcessStart creates a BehaviorCollector for the new process.
// projectID selects the immune store bucket (IN-3 F6); "" maps to the global
// bucket. Processes without an agent template are skipped entirely (IN-3 F6):
// ad-hoc bare spawns share no behavioral identity, so a "" baseline is
// meaningless and only breeds cross-workload false positives.
func (d *ImmuneDaemon) OnProcessStart(pid types.PID, agentTemplate, projectID string) {
	if d == nil || agentTemplate == "" {
		return
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if !d.running {
		return
	}

	if projectID == "" {
		projectID = immuneGlobalBucket
	}
	d.collectors[pid] = NewBehaviorCollector(pid, agentTemplate, projectID)
}

// OnProcessResume is OnProcessStart for a process restored from disk. If it
// replaces an instance that is still being monitored (oldPID, else 0), it takes
// over that instance's counts. Otherwise the calls made before are unknown: the
// process is monitored, but its counts do not enter the baseline, which
// describes whole runs.
func (d *ImmuneDaemon) OnProcessResume(oldPID, pid types.PID, agentTemplate, projectID string) {
	if d == nil {
		return
	}
	d.mu.Lock()
	old := d.collectors[oldPID]
	delete(d.collectors, oldPID)
	delete(d.alerts, oldPID)
	if old != nil {
		old.mu.Lock()
		old.pid = pid
		old.mu.Unlock()
		d.collectors[pid] = old
	}
	d.mu.Unlock()
	if old != nil {
		return
	}

	d.OnProcessStart(pid, agentTemplate, projectID)
	d.mu.Lock()
	if c := d.collectors[pid]; c != nil {
		c.partial = true
	}
	d.mu.Unlock()
}

// AgentTemplateForPID resolves the agent template name registered for pid via
// OnProcessStart. Returns "" if d is nil, the pid has no collector, or the
// collector is nil. Used by spawn/Send cooperation feed injection points to map
// a PID to its agent template without adding a field to the Process struct
// (Story 51.2 / EM-3).
func (d *ImmuneDaemon) AgentTemplateForPID(pid types.PID) string {
	if d == nil {
		return ""
	}

	d.mu.RLock()
	defer d.mu.RUnlock()

	c, ok := d.collectors[pid]
	if !ok || c == nil {
		return ""
	}
	return c.agentTemplate
}

// OnSyscallEvent forwards a SyscallEvent to the corresponding BehaviorCollector
// and performs anomaly detection (Story 22.2, reworked by IN-3 F1/F5).
//
// Detection order matters: the statistical check ALWAYS runs first and is the
// only alert source. A matching threat signature no longer raises an alert by
// itself — it only annotates the alert Detail and suppresses re-minting the
// signature. This kills the "first call hits a known threat" determinstic
// false positive (signatures used to short-circuit before any count check)
// and keeps Alert.Deviation an actual current measurement (provenance).
//
// Only calls made by the process itself count (immuneSyscalls), and a syscall
// that stays above its limit is reported once, then again each time its count
// doubles.
func (d *ImmuneDaemon) OnSyscallEvent(pid types.PID, event types.SyscallEvent) {
	if d == nil || !isImmuneSyscall(event.Syscall) {
		return
	}

	d.mu.RLock()
	collector, ok := d.collectors[pid]
	if !ok {
		d.mu.RUnlock()
		return
	}
	// Re-entrancy guard: skip anomaly detection if already suspending this PID.
	// This prevents Kill → emitEvent → OnSyscallEvent → suspendFn → Kill recursion.
	if d.suspending[pid] {
		d.mu.RUnlock()
		collector.Observe(event)
		return
	}
	detector := d.detector
	agentTpl := collector.GetAgentTemplate()
	projectID := collector.projectID
	profile := d.profiles[immuneScopedKey(projectID, agentTpl)]
	threats := d.threats[projectID]
	suspendFn := d.suspendFn
	warnOnly := d.config.WarnOnly
	d.mu.RUnlock()

	collector.Observe(event)

	// Skip anomaly detection if no detector or no profile
	if detector == nil || profile == nil {
		return
	}

	// Statistical anomaly detection: lifetime syscall count vs baseline.
	currentCount := collector.GetSyscallCount(event.Syscall)
	alert := detector.CheckSyscallAnomaly(pid, agentTpl, event.Syscall, currentCount, profile)
	if alert == nil || !collector.shouldReport(event.Syscall, currentCount) {
		return
	}

	// Known-threat annotation (IN-3 F1/F5): the signature adds context to the
	// alert but never replaces the measured deviation, and an existing
	// signature is not re-minted.
	matched := detector.MatchThreat(agentTpl, AnomalySyscallFreq, event.Syscall, threats)
	if matched != nil {
		alert.Detail += fmt.Sprintf("; matches known threat %s (created %s)", matched.ID, matched.CreatedAt.Format("2006-01-02"))
	}

	// Mint (if new) and flush under flushMu so the snapshot taken here is the
	// one that reaches disk last — see the flushMu field comment. Lock order:
	// flushMu → d.mu.
	d.flushMu.Lock()
	d.mu.Lock()
	d.alerts[pid] = alert

	var persistStore *ImmuneStore
	var persistSnapshot []ThreatSignature
	if matched == nil {
		sig := ThreatSignature{
			ID:            fmt.Sprintf("threat-%d", time.Now().UnixNano()),
			Type:          AnomalySyscallFreq,
			AgentTemplate: agentTpl,
			Metric:        event.Syscall,
			Threshold:     alert.Deviation,
			CreatedAt:     time.Now(),
		}
		d.threats[projectID] = upsertThreat(d.threats[projectID], sig, d.config.MaxThreats)
		persistSnapshot = d.threats[projectID]
		persistStore = d.storeForLocked(projectID)
	}
	if !warnOnly {
		d.suspending[pid] = true
	}
	d.mu.Unlock()

	// Persist threat to disk (synchronous, per 22.1 lesson) — outside d.mu so
	// the hot syscall path never blocks on file I/O.
	if persistStore != nil {
		_ = persistStore.RewriteThreats(persistSnapshot)
	}
	d.flushMu.Unlock()

	if warnOnly {
		log.Printf("[immune] warn-only: anomaly detected for PID %d agent %q syscall %q (deviation %.2f)", pid, agentTpl, event.Syscall, alert.Deviation)
		return
	}

	// Suspending waits for the process's reasoning goroutine to exit, and that is
	// the goroutine we are on: it must not wait for itself.
	go func() {
		if suspendFn != nil {
			if err := suspendFn(pid); err != nil {
				log.Printf("[immune] suspend pid=%d failed: %v", pid, err)
			}
		}
		d.mu.Lock()
		delete(d.suspending, pid)
		d.mu.Unlock()
	}()
}

// OnProcessExit finalizes the behavior sample and updates the NormalProfile.
// The process's anomaly alert (if any) is cleared (IN-3 F4): alerts describe a
// live process needing action (resume/kill); a dead PID has nothing to act on,
// and letting it linger until manual ClearAlert kept dashboards permanently
// red. Suspended processes never reach finishProcess, so enforce-mode alerts
// survive until resume/kill as before.
func (d *ImmuneDaemon) OnProcessExit(pid types.PID, tokensUsed int, exitNormal bool) {
	if d == nil {
		return
	}

	d.mu.Lock()
	delete(d.alerts, pid)
	collector, ok := d.collectors[pid]
	if ok {
		delete(d.collectors, pid)
	}
	var store *ImmuneStore
	if ok {
		store = d.storeForLocked(collector.projectID)
	}
	d.mu.Unlock()

	if !ok || collector.partial {
		return
	}

	sample := collector.Finalize(tokensUsed, exitNormal)

	_ = store.RecordSample(sample)
	d.updateProfile(collector.projectID, sample.AgentTemplate)
}

// updateProfile recomputes and saves the NormalProfile for an agent template
// within one project bucket.
func (d *ImmuneDaemon) updateProfile(projectID, agentTemplate string) {
	store := d.storeFor(projectID)
	samples, err := store.GetSamples(agentTemplate)
	if err != nil {
		return
	}

	profile := ComputeProfile(agentTemplate, baselineSamples(samples), d.config.MinSamples)
	if profile == nil {
		return
	}

	if err := store.SaveProfile(profile); err != nil {
		return
	}

	d.mu.Lock()
	d.profiles[immuneScopedKey(projectID, agentTemplate)] = profile
	d.mu.Unlock()
}

// GetProfile returns the NormalProfile for the given agent template in the
// given project bucket, or nil if none exists.
func (d *ImmuneDaemon) GetProfile(projectID, agentTemplate string) *NormalProfile {
	if d == nil {
		return nil
	}

	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.profiles[immuneScopedKey(projectID, agentTemplate)]
}

// GetAllProfiles returns a copy of all established NormalProfiles.
func (d *ImmuneDaemon) GetAllProfiles() map[string]*NormalProfile {
	if d == nil {
		return nil
	}

	d.mu.RLock()
	defer d.mu.RUnlock()

	result := make(map[string]*NormalProfile, len(d.profiles))
	maps.Copy(result, d.profiles)
	return result
}

// ActivePIDs returns the PIDs of all processes currently being monitored.
func (d *ImmuneDaemon) ActivePIDs() []types.PID {
	if d == nil {
		return nil
	}

	d.mu.RLock()
	defer d.mu.RUnlock()

	pids := make([]types.PID, 0, len(d.collectors))
	for pid := range d.collectors {
		pids = append(pids, pid)
	}
	return pids
}

// GetConfig returns a copy of the ImmuneConfig used by this daemon.
func (d *ImmuneDaemon) GetConfig() ImmuneConfig {
	if d == nil {
		return DefaultImmuneConfig()
	}
	return d.config
}

// IsRunning reports whether the ImmuneDaemon is currently running.
func (d *ImmuneDaemon) IsRunning() bool {
	if d == nil {
		return false
	}

	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.running
}

// Uptime returns the duration since the daemon was started.
// Returns 0 if the daemon is nil or not running.
func (d *ImmuneDaemon) Uptime() time.Duration {
	if d == nil {
		return 0
	}

	d.mu.RLock()
	defer d.mu.RUnlock()
	if !d.running {
		return 0
	}
	return time.Since(d.startedAt)
}

// GetAlerts returns a copy of all active anomaly alerts (keyed by PID).
func (d *ImmuneDaemon) GetAlerts() map[types.PID]*AnomalyAlert {
	if d == nil {
		return nil
	}

	d.mu.RLock()
	defer d.mu.RUnlock()

	result := make(map[types.PID]*AnomalyAlert, len(d.alerts))
	maps.Copy(result, d.alerts)
	return result
}

// SuspendedPIDs returns the PIDs of all processes that have active anomaly alerts.
// In warn-only mode, no processes are actually suspended, so returns nil.
func (d *ImmuneDaemon) SuspendedPIDs() []types.PID {
	if d == nil {
		return nil
	}

	d.mu.RLock()
	defer d.mu.RUnlock()

	if d.config.WarnOnly {
		return []types.PID{}
	}

	pids := make([]types.PID, 0, len(d.alerts))
	for pid := range d.alerts {
		pids = append(pids, pid)
	}
	return pids
}

// ClearAlert removes the anomaly alert for the given PID.
// The actual SIGRESUME is sent by the caller (CLI/IPC handler).
func (d *ImmuneDaemon) ClearAlert(pid types.PID) {
	if d == nil {
		return
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.alerts, pid)
}

// GetThreats returns a copy of all known threat signatures across all project
// buckets (flattened; used for threat-count display).
func (d *ImmuneDaemon) GetThreats() []ThreatSignature {
	if d == nil {
		return nil
	}

	d.mu.RLock()
	defer d.mu.RUnlock()

	result := make([]ThreatSignature, 0)
	for _, list := range d.threats {
		result = append(result, list...)
	}
	return result
}

// ForgetThreats removes threat signatures from memory and disk across all
// project buckets (IN-3 F3 correction port). When all is true every signature
// is removed; otherwise signatures matching agentTemplate (and metric, when
// non-empty) are removed. Returns the number of signatures removed.
func (d *ImmuneDaemon) ForgetThreats(agentTemplate, metric string, all bool) int {
	if d == nil {
		return 0
	}

	type flush struct {
		store *ImmuneStore
		list  []ThreatSignature
	}

	// Same snapshot+write serialization as OnSyscallEvent (see flushMu field):
	// without it a concurrent detection's flush could resurrect signatures this
	// call just forgot. Lock order: flushMu → d.mu.
	d.flushMu.Lock()
	defer d.flushMu.Unlock()

	d.mu.Lock()
	removed := 0
	var flushes []flush
	for projectID, list := range d.threats {
		kept := make([]ThreatSignature, 0, len(list))
		for _, t := range list {
			match := all || (t.AgentTemplate == agentTemplate && (metric == "" || t.Metric == metric))
			if match {
				removed++
				continue
			}
			kept = append(kept, t)
		}
		if len(kept) != len(list) {
			d.threats[projectID] = kept
			flushes = append(flushes, flush{d.storeForLocked(projectID), kept})
		}
	}
	d.mu.Unlock()

	for _, f := range flushes {
		if err := f.store.RewriteThreats(f.list); err != nil {
			log.Printf("[immune] warn: forget threats rewrite failed: %v", err)
		}
	}
	return removed
}

// --- Story 22.5: Collaboration Topology & Reinforcement Paths ---

// DefaultReinforcementThreshold is the minimum cooperation count for a path to be considered reinforced.
const DefaultReinforcementThreshold = 5

// CooperationEdge represents a directed cooperation relationship between two agents.
type CooperationEdge struct {
	From       string `json:"from"`
	To         string `json:"to"`
	SpawnCount int    `json:"spawn_count"` // parent spawned child count
	MsgCount   int    `json:"msg_count"`   // IPC message send count
	Total      int    `json:"total"`       // SpawnCount + MsgCount
	Reinforced bool   `json:"reinforced"`  // true if Total >= threshold
}

// TopologyNode represents an agent in the collaboration topology.
type TopologyNode struct {
	Agent           string  `json:"agent"`
	ReputationScore float64 `json:"reputation_score"`
	Connections     int     `json:"connections"` // number of edges involving this node
}

// CollaborationTopology holds the complete collaboration graph.
type CollaborationTopology struct {
	Nodes           []TopologyNode    `json:"nodes"`
	Edges           []CooperationEdge `json:"edges"`
	ReinforcedPaths []CooperationEdge `json:"reinforced_paths"`
}

// CoopRecord stores typed cooperation counts between two agents.
type CoopRecord struct {
	SpawnCount int
	MsgCount   int
}

// --- Story 22.4: Capability Migration & Similarity Matrix ---

// MinMigrationSimilarity is the minimum similarity score required for capability migration.
const MinMigrationSimilarity = 0.3

// CapabilitySimilarity records the similarity between two agents.
type CapabilitySimilarity struct {
	AgentA     string  `json:"agent_a"`
	AgentB     string  `json:"agent_b"`
	SkillScore float64 `json:"skill_score"` // Skill overlap 0.0~1.0 (Jaccard coefficient)
	CoopScore  float64 `json:"coop_score"`  // Cooperation history score 0.0~1.0
	Score      float64 `json:"score"`       // Combined = 0.7 * SkillScore + 0.3 * CoopScore
}

// SimilarityMatrix stores pairwise agent similarity scores.
type SimilarityMatrix struct {
	mu      sync.RWMutex
	entries map[string]map[string]*CapabilitySimilarity // agentA -> agentB -> similarity
}

// NewSimilarityMatrix creates a new empty SimilarityMatrix.
func NewSimilarityMatrix() *SimilarityMatrix {
	return &SimilarityMatrix{
		entries: make(map[string]map[string]*CapabilitySimilarity),
	}
}

// Compute calculates the similarity matrix from agent skill mappings and cooperation history.
// agents maps agentName -> skillNames list.
// coopHistory maps agentA -> agentB -> cooperation count.
func (m *SimilarityMatrix) Compute(agents map[string][]string, coopHistory map[string]map[string]int) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.entries = make(map[string]map[string]*CapabilitySimilarity)

	// Convert skill lists to sets for efficient lookup
	skillSets := make(map[string]map[string]struct{}, len(agents))
	names := make([]string, 0, len(agents))
	for name, skills := range agents {
		names = append(names, name)
		set := make(map[string]struct{}, len(skills))
		for _, s := range skills {
			set[s] = struct{}{}
		}
		skillSets[name] = set
	}
	sort.Strings(names) // deterministic AgentA/AgentB assignment

	// Find max cooperation count for normalization
	maxCoop := 0
	for _, peers := range coopHistory {
		for _, count := range peers {
			if count > maxCoop {
				maxCoop = count
			}
		}
	}

	// Compute pairwise similarity
	for i := 0; i < len(names); i++ {
		for j := i + 1; j < len(names); j++ {
			a, b := names[i], names[j]

			// Jaccard coefficient: |A ∩ B| / |A ∪ B|
			setA, setB := skillSets[a], skillSets[b]
			intersection := 0
			for s := range setA {
				if _, ok := setB[s]; ok {
					intersection++
				}
			}
			union := len(setA) + len(setB) - intersection
			var skillScore float64
			if union > 0 {
				skillScore = float64(intersection) / float64(union)
			}

			// Cooperation score: normalized by max cooperation count
			var coopScore float64
			if maxCoop > 0 {
				coopCount := 0
				if peers, ok := coopHistory[a]; ok {
					coopCount += peers[b]
				}
				if peers, ok := coopHistory[b]; ok {
					coopCount += peers[a]
				}
				// Average the bidirectional count
				if coopCount > 0 {
					avgCount := float64(coopCount) / 2.0
					coopScore = math.Min(avgCount/float64(maxCoop), 1.0)
				}
			}

			// Combined score
			score := 0.7*skillScore + 0.3*coopScore

			sim := &CapabilitySimilarity{
				AgentA:     a,
				AgentB:     b,
				SkillScore: skillScore,
				CoopScore:  coopScore,
				Score:      score,
			}

			// Store in both directions
			if m.entries[a] == nil {
				m.entries[a] = make(map[string]*CapabilitySimilarity)
			}
			m.entries[a][b] = sim

			if m.entries[b] == nil {
				m.entries[b] = make(map[string]*CapabilitySimilarity)
			}
			m.entries[b][a] = sim
		}
	}
}

// Get returns the similarity between two agents, or nil if not found.
func (m *SimilarityMatrix) Get(agentA, agentB string) *CapabilitySimilarity {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if agentA == agentB {
		return nil
	}
	if peers, ok := m.entries[agentA]; ok {
		return peers[agentB]
	}
	return nil
}

// GetSimilar returns agents similar to agentName with Score >= minScore, sorted by Score descending.
func (m *SimilarityMatrix) GetSimilar(agentName string, minScore float64) []CapabilitySimilarity {
	m.mu.RLock()
	defer m.mu.RUnlock()

	peers, ok := m.entries[agentName]
	if !ok {
		return []CapabilitySimilarity{}
	}

	var result []CapabilitySimilarity
	for _, sim := range peers {
		if sim.Score >= minScore {
			result = append(result, *sim)
		}
	}

	sort.Slice(result, func(i, j int) bool {
		return result[i].Score > result[j].Score
	})

	if result == nil {
		result = []CapabilitySimilarity{}
	}
	return result
}

// MigrationResult records the outcome of a capability migration attempt.
type MigrationResult struct {
	OriginalPID   types.PID `json:"original_pid"`
	OriginalAgent string    `json:"original_agent"`
	TargetAgent   string    `json:"target_agent"`
	NewPID        types.PID `json:"new_pid"`
	Similarity    float64   `json:"similarity"`
	DurationMs    int64     `json:"duration_ms"`
	Success       bool      `json:"success"`
	Reason        string    `json:"reason"` // failure reason (empty on success)
}

// MigrateFunc is the function signature for spawning a migration target process.
type MigrateFunc func(intent string, agentName string, contextMessages []string) (types.PID, error)

// --- ImmuneDaemon integration methods for Story 22.4 / 51.3 ---

// RecordAgentSkills records an agent template's skill set into the internal
// accumulator and triggers a full similarity matrix recomputation. Nil receiver,
// empty template, or empty skills are no-ops. Multiple calls with the same
// template overwrite the entry (template-level deduplication).
func (d *ImmuneDaemon) RecordAgentSkills(template string, skills []string) {
	if d == nil || template == "" || len(skills) == 0 {
		return
	}

	// Two agents starting together must not compute out of order: the older
	// snapshot would replace the matrix that knows both.
	d.skillsMu.Lock()
	defer d.skillsMu.Unlock()

	d.mu.Lock()
	if d.agentSkills == nil {
		d.agentSkills = make(map[string][]string)
	}
	cp := make([]string, len(skills))
	copy(cp, skills)
	d.agentSkills[template] = cp

	snapshot := make(map[string][]string, len(d.agentSkills))
	maps.Copy(snapshot, d.agentSkills)
	d.mu.Unlock()

	d.UpdateSimilarityMatrix(snapshot)
}

// UpdateSimilarityMatrix recomputes the similarity matrix with the given agent-skill mapping.
func (d *ImmuneDaemon) UpdateSimilarityMatrix(agents map[string][]string) {
	if d == nil {
		return
	}

	d.mu.Lock()
	// Copied under the lock: RecordCooperation writes these maps at any time, and
	// a concurrent map read and write ends the whole daemon.
	coopHistory := make(map[string]map[string]int, len(d.coopHistory))
	for agent, peers := range d.coopHistory {
		coopHistory[agent] = maps.Clone(peers)
	}
	if d.similarity == nil {
		d.similarity = NewSimilarityMatrix()
	}
	sim := d.similarity
	d.mu.Unlock()

	sim.Compute(agents, coopHistory)
}

// RecordCooperation records a cooperation event between two agents (bidirectional).
func (d *ImmuneDaemon) RecordCooperation(agentA, agentB string) {
	if d == nil {
		return
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if d.coopHistory == nil {
		d.coopHistory = make(map[string]map[string]int)
	}

	if d.coopHistory[agentA] == nil {
		d.coopHistory[agentA] = make(map[string]int)
	}
	d.coopHistory[agentA][agentB]++

	if d.coopHistory[agentB] == nil {
		d.coopHistory[agentB] = make(map[string]int)
	}
	d.coopHistory[agentB][agentA]++
}

// RecordCooperationTyped records a typed cooperation event between two agents.
// coopType must be "spawn" or "msg". Also calls RecordCooperation for backward compatibility.
func (d *ImmuneDaemon) RecordCooperationTyped(agentA, agentB string, coopType string) {
	if d == nil {
		return
	}

	d.mu.Lock()
	if d.coopRecords == nil {
		d.coopRecords = make(map[string]map[string]*CoopRecord)
	}

	// Normalize direction: always store as sorted pair (lower < higher)
	a, b := agentA, agentB
	if a > b {
		a, b = b, a
	}

	if d.coopRecords[a] == nil {
		d.coopRecords[a] = make(map[string]*CoopRecord)
	}
	rec := d.coopRecords[a][b]
	if rec == nil {
		rec = &CoopRecord{}
		d.coopRecords[a][b] = rec
	}

	switch coopType {
	case "spawn":
		rec.SpawnCount++
	case "msg":
		rec.MsgCount++
	}
	d.mu.Unlock()

	// Backward compatibility: also update coopHistory for similarity matrix
	d.RecordCooperation(agentA, agentB)
}

// GetTopology builds and returns the complete collaboration topology.
// Returns nil if d is nil. Returns an empty topology if no cooperation data exists.
func (d *ImmuneDaemon) GetTopology() *CollaborationTopology {
	if d == nil {
		return nil
	}

	d.mu.RLock()
	records := make(map[string]map[string]CoopRecord, len(d.coopRecords)) // copied for the same reason as in UpdateSimilarityMatrix
	for a, peers := range d.coopRecords {
		cp := make(map[string]CoopRecord, len(peers))
		for b, rec := range peers {
			cp[b] = *rec
		}
		records[a] = cp
	}
	repStore := d.repStore
	d.mu.RUnlock()

	topo := &CollaborationTopology{
		Nodes:           []TopologyNode{},
		Edges:           []CooperationEdge{},
		ReinforcedPaths: []CooperationEdge{},
	}

	if len(records) == 0 {
		return topo
	}

	// Build edges from coopRecords
	agentSet := make(map[string]int) // agent -> connection count
	for a, peers := range records {
		for b, rec := range peers {
			total := rec.SpawnCount + rec.MsgCount
			reinforced := total >= d.config.ReinforcementThreshold

			edge := CooperationEdge{
				From:       a,
				To:         b,
				SpawnCount: rec.SpawnCount,
				MsgCount:   rec.MsgCount,
				Total:      total,
				Reinforced: reinforced,
			}
			topo.Edges = append(topo.Edges, edge)

			agentSet[a]++
			agentSet[b]++

			if reinforced {
				topo.ReinforcedPaths = append(topo.ReinforcedPaths, edge)
			}
		}
	}

	// Sort edges by Total descending for consistent output
	sort.Slice(topo.Edges, func(i, j int) bool {
		return topo.Edges[i].Total > topo.Edges[j].Total
	})

	// Sort reinforced paths by Total descending
	sort.Slice(topo.ReinforcedPaths, func(i, j int) bool {
		return topo.ReinforcedPaths[i].Total > topo.ReinforcedPaths[j].Total
	})

	// Build nodes sorted alphabetically
	agentNames := make([]string, 0, len(agentSet))
	for name := range agentSet {
		agentNames = append(agentNames, name)
	}
	sort.Strings(agentNames)

	for _, name := range agentNames {
		repScore := 0.0
		if repStore != nil {
			if summary, err := repStore.GetSummary(name); err == nil {
				repScore = summary.Score
			}
		}
		topo.Nodes = append(topo.Nodes, TopologyNode{
			Agent:           name,
			ReputationScore: repScore,
			Connections:     agentSet[name],
		})
	}

	return topo
}

// GetReinforcedPaths returns cooperation edges with Total >= DefaultReinforcementThreshold,
// sorted by Total descending. Returns nil if d is nil.
func (d *ImmuneDaemon) GetReinforcedPaths() []CooperationEdge {
	if d == nil {
		return nil
	}

	topo := d.GetTopology()
	if topo == nil || len(topo.ReinforcedPaths) == 0 {
		return nil
	}
	return topo.ReinforcedPaths
}

// GetSimilarity returns the similarity between two agents, or nil if not found.
func (d *ImmuneDaemon) GetSimilarity(agentA, agentB string) *CapabilitySimilarity {
	if d == nil {
		return nil
	}

	d.mu.RLock()
	sim := d.similarity
	d.mu.RUnlock()

	if sim == nil {
		return nil
	}
	return sim.Get(agentA, agentB)
}

// GetSimilarAgents returns agents similar to agentName with Score >= minScore.
func (d *ImmuneDaemon) GetSimilarAgents(agentName string, minScore float64) []CapabilitySimilarity {
	if d == nil {
		return nil
	}

	d.mu.RLock()
	sim := d.similarity
	d.mu.RUnlock()

	if sim == nil {
		return nil
	}
	return sim.GetSimilar(agentName, minScore)
}

// SetReputationStore sets the reputation store for migration candidate scoring.
func (d *ImmuneDaemon) SetReputationStore(rs *ReputationStore) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.repStore = rs
}

// SetMigrateFunc sets the function used to spawn migration target processes.
func (d *ImmuneDaemon) SetMigrateFunc(fn MigrateFunc) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.migrateFunc = fn
}

// AttemptMigration tries to migrate a failed process to the best alternative agent.
// Returns nil if d is nil. Returns a MigrationResult with Success=false if no suitable candidate.
func (d *ImmuneDaemon) AttemptMigration(pid types.PID, agentTemplate string, intent string, contextMsgs []string) *MigrationResult {
	if d == nil {
		return nil
	}

	startTime := time.Now()

	result := &MigrationResult{
		OriginalPID:   pid,
		OriginalAgent: agentTemplate,
	}

	// Get similar agents above threshold
	candidates := d.GetSimilarAgents(agentTemplate, d.config.MinMigrationSimilarity)
	if len(candidates) == 0 {
		result.DurationMs = time.Since(startTime).Milliseconds()
		result.Reason = "no candidate above similarity threshold"
		return result
	}

	// Score candidates: similarity * 0.6 + reputation * 0.4
	type scoredCandidate struct {
		name       string
		similarity float64
		finalScore float64
	}

	d.mu.RLock()
	repStore := d.repStore
	migrateFn := d.migrateFunc
	d.mu.RUnlock()

	scored := make([]scoredCandidate, 0, len(candidates))
	for _, c := range candidates {
		// Determine the other agent name
		other := c.AgentB
		if other == agentTemplate {
			other = c.AgentA
		}

		repScore := 0.5 // default neutral
		if repStore != nil {
			if summary, err := repStore.GetSummary(other); err == nil {
				repScore = summary.Score
			}
		}

		finalScore := c.Score*0.6 + repScore*0.4
		scored = append(scored, scoredCandidate{
			name:       other,
			similarity: c.Score,
			finalScore: finalScore,
		})
	}

	// Sort by final score descending
	sort.Slice(scored, func(i, j int) bool {
		return scored[i].finalScore > scored[j].finalScore
	})

	// Try candidates in order
	if migrateFn == nil {
		result.DurationMs = time.Since(startTime).Milliseconds()
		result.Reason = "no migrate function configured"
		return result
	}

	for _, candidate := range scored {
		newPID, err := migrateFn(intent, candidate.name, contextMsgs)
		if err != nil {
			continue
		}
		result.TargetAgent = candidate.name
		result.NewPID = newPID
		result.Similarity = candidate.similarity
		result.Success = true
		result.DurationMs = time.Since(startTime).Milliseconds()
		return result
	}

	result.DurationMs = time.Since(startTime).Milliseconds()
	result.Reason = "all candidates failed migration"
	return result
}
