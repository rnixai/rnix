package kernel

// GcConfig configures the disk garbage collector for `.rnix/data/steps/<uuid>/`
// (Story 42.5).
//
//   - RetentionDays: time-window cleanup threshold. dead_at older than this many
//     days makes the entry a candidate. 0 disables the time-window rule.
//   - MaxEntries: count-window cleanup threshold. When total terminated entries
//     exceed this, the oldest are reaped until the count is at or below MaxEntries.
//     0 disables the count-window rule.
//   - IntervalSeconds: background daemon scan period. Floored to 60 by
//     normalizeGcConfig; 0 uses the default (3600 = 1 hour).
//
// Both retention rules are AND-relaxed: a candidate matching either rule is
// reaped. When both are zero, process data is kept forever (AC#8).
//
// raw.jsonl has rules of its own, on by default. It is by far the largest file
// of a process and only used to inspect old requests; resume does not need it.
//
//   - RawRetentionDays: raw.jsonl not written to for this many days is deleted.
//     0 disables the rule.
//   - RawMaxTotalBytes: when all raw.jsonl files together exceed this, the
//     oldest are deleted until they fit. 0 disables the rule.
//
// CompressAfterDays: steps.jsonl, events.jsonl and raw.jsonl of a finished
// process are compressed once they have not been written to for this many days.
// 0 disables it; files compressed earlier stay readable.
type GcConfig struct {
	RetentionDays    int
	MaxEntries       int
	IntervalSeconds  int
	RawRetentionDays int
	RawMaxTotalBytes int64

	CompressAfterDays int
}

// retainsProcesses reports whether a rule for whole process directories is on.
func (c GcConfig) retainsProcesses() bool { return c.RetentionDays > 0 || c.MaxEntries > 0 }

// prunesRaw reports whether a rule for raw.jsonl is on.
func (c GcConfig) prunesRaw() bool { return c.RawRetentionDays > 0 || c.RawMaxTotalBytes > 0 }

const (
	defaultGcIntervalSeconds = 3600
	minGcIntervalSeconds     = 60
	// maxGcRetentionDays caps RetentionDays to prevent `time.Duration * 24h`
	// from overflowing int64 (~106752 days = 292 years). 36500 ≈ 100 years is
	// well below the wrap point and any realistic retention horizon.
	maxGcRetentionDays = 36500

	defaultRawRetentionDays = 30
	defaultRawMaxTotalBytes = 10 << 30

	defaultCompressAfterDays = 1
)

// DefaultGcConfig returns the policy default: process data is kept, raw
// captures are limited, scan period 1 hour.
//
// Zero RetentionDays + zero MaxEntries means process directories are not
// collected until the user opts in via ~/.config/rnix/config.yaml (AC#8).
func DefaultGcConfig() GcConfig {
	return GcConfig{
		RetentionDays:    0,
		MaxEntries:       0,
		IntervalSeconds:  defaultGcIntervalSeconds,
		RawRetentionDays: defaultRawRetentionDays,
		RawMaxTotalBytes: defaultRawMaxTotalBytes,

		CompressAfterDays: defaultCompressAfterDays,
	}
}

// normalizeGcConfig clamps user-supplied values to safe defaults.
//
//   - Negative RetentionDays / MaxEntries → 0 (disable that rule, do not abort).
//   - RetentionDays > maxGcRetentionDays → maxGcRetentionDays (avoid Duration overflow).
//   - IntervalSeconds == 0 → defaultGcIntervalSeconds.
//   - IntervalSeconds in (0, minGcIntervalSeconds) → minGcIntervalSeconds
//     (防止过频扫描)
func normalizeGcConfig(cfg GcConfig) GcConfig {
	if cfg.RetentionDays < 0 {
		cfg.RetentionDays = 0
	} else if cfg.RetentionDays > maxGcRetentionDays {
		cfg.RetentionDays = maxGcRetentionDays
	}
	if cfg.MaxEntries < 0 {
		cfg.MaxEntries = 0
	}
	cfg.RawRetentionDays = min(max(cfg.RawRetentionDays, 0), maxGcRetentionDays)
	cfg.RawMaxTotalBytes = max(cfg.RawMaxTotalBytes, 0)
	cfg.CompressAfterDays = min(max(cfg.CompressAfterDays, 0), maxGcRetentionDays)
	if cfg.IntervalSeconds == 0 {
		cfg.IntervalSeconds = defaultGcIntervalSeconds
	} else if cfg.IntervalSeconds < minGcIntervalSeconds {
		cfg.IntervalSeconds = minGcIntervalSeconds
	}
	return cfg
}

// SetGcConfig updates the kernel-wide gc policy (Story 42.5 AC#7).
// Zero or negative values are normalized; the returned GcCfg() reflects the
// post-normalization values.
func (k *KernelImpl) SetGcConfig(cfg GcConfig) {
	k.gcCfg = normalizeGcConfig(cfg)
}

// GcCfg returns the active gc policy. If never set (zero-value KernelImpl), no
// rule is active: a kernel nobody configured must not delete anything.
func (k *KernelImpl) GcCfg() GcConfig {
	if k.gcCfg.IntervalSeconds == 0 {
		return normalizeGcConfig(GcConfig{})
	}
	return k.gcCfg
}
