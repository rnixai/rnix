package main

import (
	"fmt"
	"time"

	"github.com/rnixai/rnix/kernel"
)

// intentLimits bounds each sub-task of an intent and the number of finished
// intents that are kept (config.yaml, section intent).
type intentLimits struct {
	Timeout     time.Duration
	MaxSteps    int   // 0 = the agent's or the kernel's default
	MaxTokens   int64 // 0 = unlimited
	MaxAttempts int
	HistoryMax  int // finished intents to keep; 0 = all
}

// defaultIntentLimits allow in one attempt what used to be spread over three:
// a sub-task that reaches a limit is no longer started again from scratch.
func defaultIntentLimits() intentLimits {
	return intentLimits{Timeout: 30 * time.Minute, MaxSteps: 90, MaxTokens: 1_500_000, MaxAttempts: 3, HistoryMax: 200}
}

// parseIntentLimits applies the intent section of config.yaml to the defaults and
// returns a warning for every value it cannot use.
func parseIntentLimits(raw map[string]any) (intentLimits, []string) {
	limits := defaultIntentLimits()
	var warnings []string
	bad := func(key string, v, def any) {
		warnings = append(warnings, fmt.Sprintf("intent.%s invalid (%T %v), using default %v", key, v, v, def))
	}
	if v, ok := raw["timeout"]; ok {
		s, _ := v.(string)
		if d, err := time.ParseDuration(s); err == nil && d > 0 {
			limits.Timeout = d
		} else {
			bad("timeout", v, limits.Timeout)
		}
	}
	if v, ok := raw["max_steps"]; ok {
		if n, ok := toInt(v); ok && n >= 0 {
			limits.MaxSteps = n
		} else {
			bad("max_steps", v, limits.MaxSteps)
		}
	}
	if v, ok := raw["max_tokens"]; ok {
		if n, ok := toInt(v); ok && n >= 0 {
			limits.MaxTokens = int64(n)
		} else {
			bad("max_tokens", v, limits.MaxTokens)
		}
	}
	if v, ok := raw["max_attempts"]; ok {
		if n, ok := toInt(v); ok && n > 0 {
			limits.MaxAttempts = n
		} else {
			bad("max_attempts", v, limits.MaxAttempts)
		}
	}
	if v, ok := raw["history_max"]; ok {
		if n, ok := toInt(v); ok && n >= 0 {
			limits.HistoryMax = n
		} else {
			bad("history_max", v, limits.HistoryMax)
		}
	}
	return limits, warnings
}

// exitIsPermanent reports whether a new attempt at the same task would only end
// the same way: the process reached a limit or suspended itself.
func exitIsPermanent(es kernel.ExitStatus) bool {
	return es.Code == kernel.ExitSuspended || es.Code == kernel.ExitContextFull || es.Reason == "max steps exceeded"
}
