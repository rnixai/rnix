package kernel

import (
	"testing"
	"time"

	"github.com/rnixai/rnix/internal/types"
)

func immuneSample(exitNormal bool, durationMs int64, counts map[string]int) BehaviorSample {
	return BehaviorSample{
		AgentTemplate: "stem", SyscallCounts: counts,
		DurationMs: durationMs, ExitNormal: exitNormal, Timestamp: time.Now(),
	}
}

// startImmune starts a warn-only daemon on a store whose "global" bucket was
// prepared by seed.
func startImmune(t *testing.T, seed func(*ImmuneStore)) (*ImmuneDaemon, *ImmuneStore) {
	t.Helper()
	root := NewImmuneStore(t.TempDir())
	bucket := NewImmuneStore(root.baseDir + "/" + immuneGlobalBucket)
	seed(bucket)
	d := NewImmuneDaemon(root, DefaultImmuneConfig())
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Stop)
	return d, bucket
}

func steadyProfile() *NormalProfile {
	stats := func(v float64) map[string]float64 {
		return map[string]float64{"Read": v, "DriverThinking": v, "HeartbeatMonitor": v}
	}
	return &NormalProfile{
		AgentTemplate: "stem", SampleCount: 10,
		SyscallMean: stats(2), SyscallStdDev: stats(0), SyscallMax: stats(2),
	}
}

func TestImmune_OnlySyscallsRaiseAlerts(t *testing.T) {
	d, _ := startImmune(t, func(s *ImmuneStore) {
		if err := s.SaveProfile(steadyProfile()); err != nil {
			t.Fatal(err)
		}
	})
	d.OnProcessStart(1, "stem", "")
	for range 500 {
		d.OnSyscallEvent(1, types.SyscallEvent{Syscall: "DriverThinking"})
		d.OnSyscallEvent(1, types.SyscallEvent{Syscall: "HeartbeatMonitor"})
	}
	if a := d.alerts[1]; a != nil {
		t.Errorf("driver and kernel events raised %q", a.Detail)
	}
	if n := len(d.threats[immuneGlobalBucket]); n != 0 {
		t.Errorf("driver and kernel events recorded %d threats", n)
	}

	// Positive control: the same number of real calls is an anomaly.
	for range 500 {
		d.OnSyscallEvent(1, types.SyscallEvent{Syscall: "Read"})
	}
	if d.alerts[1] == nil {
		t.Error("500 reads against a baseline of 2 raised no alert")
	}
}

func TestImmune_RepeatedAnomalyIsReportedOnDoubling(t *testing.T) {
	d, _ := startImmune(t, func(s *ImmuneStore) {
		if err := s.SaveProfile(steadyProfile()); err != nil {
			t.Fatal(err)
		}
	})
	d.OnProcessStart(1, "stem", "")
	var reports int
	var last *AnomalyAlert
	for range 100 {
		d.OnSyscallEvent(1, types.SyscallEvent{Syscall: "Read"})
		if a := d.alerts[1]; a != last {
			reports++
			last = a
		}
	}
	// First above the floor of 5, then at 12, 24, 48 and 96.
	if reports != 5 {
		t.Errorf("100 reads were reported %d times, want 5", reports)
	}
}

func TestImmune_BaselineIgnoresFailedAndInstantRuns(t *testing.T) {
	d, _ := startImmune(t, func(s *ImmuneStore) {
		for range 6 {
			for _, sample := range []BehaviorSample{
				immuneSample(true, 1000, map[string]int{"Read": 10, "DriverThinking": 900}),
				immuneSample(false, 1000, map[string]int{"Read": 1000}),
				immuneSample(true, 0, map[string]int{"Read": 0}),
			} {
				if err := s.RecordSample(sample); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
	d.updateProfile(immuneGlobalBucket, "stem")
	p := d.GetProfile(immuneGlobalBucket, "stem")
	if p == nil {
		t.Fatal("no profile from 6 good samples")
	}
	if p.SampleCount != 6 || p.SyscallMean["Read"] != 10 {
		t.Errorf("profile = %d samples, Read mean %v; want 6 and 10", p.SampleCount, p.SyscallMean["Read"])
	}
	if _, ok := p.SyscallMean["DriverThinking"]; ok {
		t.Error("driver events are part of the baseline")
	}
}

func TestImmune_StartCleansDataOfEarlierVersions(t *testing.T) {
	threat := func(metric string) ThreatSignature {
		return ThreatSignature{ID: metric, Type: AnomalySyscallFreq, AgentTemplate: "stem", Metric: metric, CreatedAt: time.Now()}
	}
	d, bucket := startImmune(t, func(s *ImmuneStore) {
		if err := s.SaveProfile(steadyProfile()); err != nil {
			t.Fatal(err)
		}
		if err := s.RewriteThreats([]ThreatSignature{threat("DriverThinking"), threat("Read")}); err != nil {
			t.Fatal(err)
		}
	})
	p := d.GetProfile(immuneGlobalBucket, "stem")
	if len(p.SyscallMean) != 1 || p.SyscallMean["Read"] != 2 {
		t.Errorf("SyscallMean = %v, want only Read", p.SyscallMean)
	}
	onDisk, err := bucket.LoadThreats()
	if err != nil {
		t.Fatal(err)
	}
	if len(onDisk) != 1 || onDisk[0].Metric != "Read" {
		t.Errorf("threats on disk = %v, want only Read", onDisk)
	}
}
