package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rnixai/rnix/agtest"
	"github.com/rnixai/rnix/ipc"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/kernel"
	"github.com/spf13/cobra"
)

var (
	flagAgtestDryRun  bool
	flagAgtestTimeout int64
	flagAgtestTier1   bool
)

var agtestCmd = &cobra.Command{
	Use:   "agtest [file-or-dir]",
	Short: "Run agent behavior regression tests",
	Long: `Run declarative agent behavior tests defined in YAML files.

Use --dry-run to parse and validate test files without executing them.
Accepts a single YAML file or a directory containing *.yaml or *.yml files.`,
	Example: `  rnix agtest test.yaml                Parse and run a single test file
  rnix agtest tests/                   Run all tests in a directory
  rnix agtest test.yaml --dry-run      Validate without executing
  rnix agtest tests/ --dry-run --json  Validate with JSON output`,
	Args: cobra.ExactArgs(1),
	RunE: runAgtest,
}

func init() {
	agtestCmd.Flags().BoolVar(&flagAgtestDryRun, "dry-run", false, "Parse and validate only, do not execute tests")
	agtestCmd.Flags().Int64Var(&flagAgtestTimeout, "timeout", 60000, "Global timeout per test case in milliseconds")
	agtestCmd.Flags().BoolVar(&flagAgtestTier1, "tier1", false, "Enforce Tier1 deterministic assertion discipline (agtest.ValidateTier1) before parsing/running")
	rootCmd.AddCommand(agtestCmd)
}

func runAgtest(cmd *cobra.Command, args []string) error {
	w := cmd.OutOrStdout()
	path := args[0]

	info, err := os.Stat(path)
	if err != nil {
		return agtestError(w, fmt.Sprintf("cannot access %s: %v", path, err))
	}

	var suite *agtest.TestSuiteSpec
	if info.IsDir() {
		suite, err = agtest.ParseDir(path)
	} else {
		suite, err = agtest.ParseFile(path)
	}

	if err != nil {
		return agtestError(w, err.Error())
	}

	// Tier1 discipline is opt-in (Story 68.3 裁决 2): a plain `rnix agtest` call
	// never sees this check, so ordinary Tier2/adhoc suites are unaffected.
	// Checked in both dry-run and execute mode so `--dry-run --tier1` can be
	// used as a pure CI-style lint step without spawning anything.
	if flagAgtestTier1 {
		if err := agtest.ValidateTier1(suite); err != nil {
			return agtestError(w, err.Error())
		}
	}

	if flagAgtestDryRun {
		return agtestDryRunOutput(w, suite)
	}

	return runAgtestSuite(w, suite)
}

func runAgtestSuite(w interface{ Write([]byte) (int, error) }, suite *agtest.TestSuiteSpec) error {
	dialFunc := func() (*ipc.Client, error) {
		return ipc.Dial(ipc.SocketPath())
	}

	executor := &ipcExecutor{dialFunc: dialFunc}
	var judge agtest.QualityJudge

	hasQuality := false
	for _, tc := range suite.Tests {
		if tc.Assert != nil && tc.Assert.Quality != nil {
			hasQuality = true
			break
		}
	}
	if hasQuality {
		judge = &ipcQualityJudge{dialFunc: dialFunc}
	}

	runner := &agtest.Runner{
		Executor: executor,
		Judge:    judge,
		Timeout:  time.Duration(flagAgtestTimeout) * time.Millisecond,
	}

	if !flagJSON {
		fmt.Fprintf(w, "[agtest] running %d test case(s)...\n\n", len(suite.Tests))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer watchInterrupts(cancel, nil)()
	result := runner.RunSuite(ctx, suite)

	if flagJSON {
		return agtestJSONReport(w, result)
	}
	return agtestTextReport(w, result)
}

func agtestTextReport(w interface{ Write([]byte) (int, error) }, sr *agtest.SuiteResult) error {
	for _, c := range sr.Cases {
		durationStr := fmt.Sprintf("%.1fs", c.Duration.Seconds())
		switch c.Status {
		case agtest.StatusPassed:
			fmt.Fprintf(w, "  \u2713 %s (%s)\n", c.Name, durationStr)
		case agtest.StatusFailed:
			fmt.Fprintf(w, "  \u2717 %s (%s)\n", c.Name, durationStr)
			for _, a := range c.Assertions {
				if !a.Passed {
					fmt.Fprintf(w, "    %s: %s\n", a.Type, a.Message)
					fmt.Fprintf(w, "      expected: %v\n", a.Expected)
					fmt.Fprintf(w, "      actual: %v\n", a.Actual)
				}
			}
		case agtest.StatusSkipped:
			fmt.Fprintf(w, "  - %s (skipped)\n", c.Name)
		case agtest.StatusError:
			fmt.Fprintf(w, "  \u2717 %s (%s) ERROR: %s\n", c.Name, durationStr, c.Error)
		}
	}

	fmt.Fprintf(w, "\n[agtest] %d total, %d passed, %d failed, %d skipped, %d errors (%.1fs)\n",
		sr.Total, sr.Passed, sr.Failed, sr.Skipped, sr.Errors, sr.Duration.Seconds())

	if sr.Failed > 0 || sr.Errors > 0 {
		exitCode = 1
	}
	return nil
}

type agtestCaseJSON struct {
	Name       string                  `json:"name"`
	Status     agtest.CaseStatus       `json:"status"`
	DurationMs int64                   `json:"duration_ms"`
	Error      string                  `json:"error,omitempty"`
	Assertions []agtestAssertionJSON   `json:"assertions,omitempty"`
}

type agtestAssertionJSON struct {
	Type     string `json:"type"`
	Passed   bool   `json:"passed"`
	Message  string `json:"message"`
	Expected any    `json:"expected,omitempty"`
	Actual   any    `json:"actual,omitempty"`
}

func agtestJSONReport(w interface{ Write([]byte) (int, error) }, sr *agtest.SuiteResult) error {
	cases := make([]agtestCaseJSON, len(sr.Cases))
	for i, c := range sr.Cases {
		cj := agtestCaseJSON{
			Name:       c.Name,
			Status:     c.Status,
			DurationMs: c.Duration.Milliseconds(),
			Error:      c.Error,
		}
		if len(c.Assertions) > 0 {
			cj.Assertions = make([]agtestAssertionJSON, len(c.Assertions))
			for j, a := range c.Assertions {
				cj.Assertions[j] = agtestAssertionJSON{
					Type:     a.Type,
					Passed:   a.Passed,
					Message:  a.Message,
					Expected: a.Expected,
					Actual:   a.Actual,
				}
			}
		}
		cases[i] = cj
	}

	ok := sr.Failed == 0 && sr.Errors == 0
	resp := JSONResponse{
		OK: ok,
		Data: map[string]any{
			"total":       sr.Total,
			"passed":      sr.Passed,
			"failed":      sr.Failed,
			"skipped":     sr.Skipped,
			"errors":      sr.Errors,
			"duration_ms": sr.Duration.Milliseconds(),
			"cases":       cases,
		},
	}
	data, err := json.Marshal(resp)
	if err != nil {
		fmt.Fprintf(w, `{"ok":false,"error":{"message":"marshal error: %s"}}`, err)
		fmt.Fprintln(w)
		exitCode = 1
		return nil
	}
	fmt.Fprintln(w, string(data))

	if !ok {
		exitCode = 1
	}
	return nil
}

// spawnForTest runs one process and waits for its end. A process that has not
// ended by itself is stopped: when ctx expires first, or when it suspended itself
// and would stay around waiting for a resume nobody will ask for.
func spawnForTest(ctx context.Context, dial func() (*ipc.Client, error), req ipc.SpawnRequest) (string, *ipc.ProgressPayload, error) {
	client, err := dial()
	if err != nil {
		return "", nil, fmt.Errorf("daemon not available: %w", err)
	}
	defer client.Close()

	type ended struct {
		pid   types.PID
		final *ipc.ProgressPayload
		err   error
	}
	started := make(chan ipc.ProgressPayload, 1)
	endedCh := make(chan ended, 1)
	go func() {
		pid, final, err := client.SpawnAndWatch(req, func(ev ipc.StreamEvent) {
			var pp ipc.ProgressPayload
			if ev.Type != ipc.StreamProgress || json.Unmarshal(ev.Payload, &pp) != nil || pp.Event != "spawn" || pp.UUID == "" {
				return
			}
			// First-wins: the FIRST "spawn" progress is the top-level process. A
			// child would emit its own "spawn" progress later; taking that would
			// point ListEvents at the child's events.jsonl instead of the process
			// under test.
			select {
			case started <- pp:
			default:
			}
		})
		endedCh <- ended{pid, final, err}
	}()

	select {
	case e := <-endedCh:
		if e.final != nil && e.final.ExitCode == kernel.ExitSuspended && strings.HasPrefix(e.final.ExitReason, "suspended") {
			stopTestProcess(dial, e.pid)
		}
		select {
		case pp := <-started:
			return pp.UUID, e.final, e.err
		default:
			return "", e.final, e.err
		}
	case <-ctx.Done():
		// The daemon may still be starting it.
		select {
		case pp := <-started:
			stopTestProcess(dial, pp.PID)
		case <-endedCh:
		case <-time.After(5 * time.Second):
		}
		return "", nil, ctx.Err()
	}
}

func stopTestProcess(dial func() (*ipc.Client, error), pid types.PID) {
	client, err := dial()
	if err == nil {
		defer client.Close()
		err = client.Kill(pid, types.SIGTERM, types.KillOriginCLI)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "[agtest] warning: could not stop PID %d: %v\n", pid, err)
	}
}

// --- IPC TestExecutor ---

type ipcExecutor struct {
	dialFunc func() (*ipc.Client, error)
}

func (e *ipcExecutor) Execute(ctx context.Context, tc *agtest.TestCaseSpec) (*agtest.ExecutionResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	req := ipc.SpawnRequest{
		Intent:        tc.Intent,
		Agent:         tc.Agent.Name,
		Provider:      tc.Agent.Provider,
		Model:         resolveScriptModel(tc),
		ContextBudget: tc.Agent.ContextBudget,
		Skills:        tc.Agent.Skills,
		RnixEnv:       os.Getenv("RNIX_ENV"),
	}
	// Project-level providers.yaml (e.g. a replay provider) is only merged when
	// req.ProjectDir is set (ipc/server_spawn.go per-spawn merge). The spawn CLI
	// path fills this from config.ProjectDir(cwd) — mirror it here (Story 68.2
	// 裁决 5) or the replay provider declaration never takes effect.
	req.ProjectDir = spawnDir()
	if tc.Timeout > 0 {
		req.TimeoutMs = int64(tc.Timeout)
	} else if deadline, ok := ctx.Deadline(); ok {
		req.TimeoutMs = time.Until(deadline).Milliseconds()
	}

	hasSyscallAssert := tc.Assert != nil && tc.Assert.Syscalls != nil

	uuid, final, spawnErr := spawnForTest(ctx, e.dialFunc, req)
	if ctxErr := ctx.Err(); ctxErr != nil && final == nil {
		return nil, ctxErr
	}

	result := &agtest.ExecutionResult{}

	if spawnErr != nil {
		result.Error = spawnErr.Error()
		return result, nil
	}

	if final != nil {
		result.Output = final.Result
		result.ExitCode = final.ExitCode
		result.TokensUsed = final.TokensUsed
		if final.ErrorMessage != "" && result.Error == "" {
			result.Error = final.ErrorMessage
		}
	}

	// Syscall collection is a post-completion, full read from disk — NOT a live
	// AttachDebug stream (Story 68.2 裁决 4). The replay driver returns
	// instantly, so the process is usually already Dead before a freshly-dialed
	// debug attach lands, dropping an unpredictable prefix of events — the exact
	// nondeterminism that breaks the Tier1 red line. ListEvents(uuid) reads the
	// complete persisted events.jsonl (valid even after reap) and includes the
	// early ConfigResolve/Mount/Spawn events an attach would miss. Failure is
	// fail-loud (result.Error): a silent empty syscall list would make an
	// `excludes` assertion pass vacuously.
	if hasSyscallAssert {
		// Fail-loud: every real process emits at least ConfigResolve/Spawn/
		// ReasonStep, so a missing UUID or an empty event set is ALWAYS a
		// collection failure, never a legitimate state. Surfacing it as
		// result.Error (StatusError) is the 裁决 4 / 关键防错 #2 red line — a
		// silent empty syscall list would let an `excludes` assertion pass
		// vacuously. Since Story 72.1 AC3, handleListEvents reports read
		// failures as OK=false + ErrInternal (no longer swallows them into
		// OK+empty), so listErr catches I/O failures; the empty-length check
		// below remains as a belt-and-suspenders guard for the absent-file
		// path (which legitimately returns OK=true + empty list).
		if uuid == "" {
			if result.Error == "" {
				result.Error = "syscall collection failed: no process UUID captured from spawn progress"
			}
			return result, nil
		}
		// A fresh connection: SpawnAndWatch's streaming connection is spent once
		// the final event arrives (the server closes it), so reusing `client`
		// here gets "connection reset by peer" ([[ipc-e2e-test-traps]]).
		evClient, dialErr := e.dialFunc()
		if dialErr != nil {
			if result.Error == "" {
				result.Error = fmt.Sprintf("list_events dial failed: %v", dialErr)
			}
			return result, nil
		}
		defer evClient.Close()
		// Bounded retry for the events.jsonl flush window (裁决 4): the final
		// progress event can land a beat before the last disk flush. Retry a
		// few times on an empty read before treating empty as a hard failure.
		var syscalls []string
		for attempt := range 3 {
			if attempt > 0 {
				time.Sleep(100 * time.Millisecond)
			}
			events, listErr := evClient.ListEvents(0, uuid)
			if listErr != nil {
				if result.Error == "" {
					result.Error = fmt.Sprintf("list_events(%s) failed: %v", uuid, listErr)
				}
				return result, nil
			}
			if len(events) > 0 {
				syscalls = make([]string, 0, len(events))
				for _, sew := range events {
					syscalls = append(syscalls, sew.Syscall)
				}
				break
			}
		}
		if len(syscalls) == 0 {
			if result.Error == "" {
				result.Error = fmt.Sprintf("list_events(%s) returned no events after retries — collection/flush failure (every process emits at least ReasonStep+Spawn)", uuid)
			}
			return result, nil
		}
		result.Syscalls = syscalls
	}

	return result, nil
}

// resolveScriptModel absolutizes a relative replay script path against the case
// file's own directory (Story 68.2 裁决 3). The replacement fires ONLY on the
// three-condition intersection — provider set ∧ model not already absolute ∧
// the joined file exists — so ordinary model names ("haiku") and ParseBytes
// cases (empty SourceDir) pass through untouched.
func resolveScriptModel(tc *agtest.TestCaseSpec) string {
	model := tc.Agent.Model
	if tc.Agent.Provider == "" || model == "" || tc.SourceDir == "" {
		return model
	}
	if filepath.IsAbs(model) {
		return model
	}
	candidate := filepath.Join(tc.SourceDir, model)
	if _, err := os.Stat(candidate); err == nil {
		return candidate
	}
	return model
}

// --- IPC QualityJudge ---

type ipcQualityJudge struct {
	dialFunc func() (*ipc.Client, error)
}

func (j *ipcQualityJudge) Judge(ctx context.Context, output, criteria string) (*agtest.QualityResult, error) {
	intent := fmt.Sprintf(
		"Evaluate whether the following output meets the criteria.\n\nOutput:\n%s\n\nCriteria:\n%s\n\nRespond in JSON: {\"passed\": bool, \"score\": 0.0-1.0, \"reason\": \"...\"}",
		truncateForJudge(output, 4000),
		criteria,
	)

	// No model: which ones exist depends on the default provider.
	req := ipc.SpawnRequest{
		Intent:     intent,
		TimeoutMs:  30000,
		ProjectDir: spawnDir(),
		RnixEnv:    os.Getenv("RNIX_ENV"),
	}

	_, final, spawnErr := spawnForTest(ctx, j.dialFunc, req)
	if spawnErr != nil {
		return nil, fmt.Errorf("quality judge spawn failed: %w", spawnErr)
	}
	if final == nil {
		return nil, fmt.Errorf("quality judge returned no result")
	}

	return agtest.ParseQualityResponse(final.Result), nil
}

func truncateForJudge(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
}

// Ensure ipcExecutor and ipcQualityJudge implement their interfaces.
var (
	_ agtest.TestExecutor = (*ipcExecutor)(nil)
	_ agtest.QualityJudge = (*ipcQualityJudge)(nil)
)

func agtestDryRunOutput(w interface{ Write([]byte) (int, error) }, suite *agtest.TestSuiteSpec) error {
	if flagJSON {
		type testSummary struct {
			Name   string `json:"name,omitempty"`
			Intent string `json:"intent"`
			Agent  string `json:"agent"`
		}
		summaries := make([]testSummary, len(suite.Tests))
		for i, tc := range suite.Tests {
			summaries[i] = testSummary{Name: tc.Name, Intent: tc.Intent, Agent: tc.Agent.Name}
		}
		resp := JSONResponse{
			OK: true,
			Data: map[string]any{
				"test_count": len(suite.Tests),
				"tests":      summaries,
			},
		}
		data, _ := json.Marshal(resp)
		fmt.Fprintln(w, string(data))
		return nil
	}

	fmt.Fprintf(w, "[agtest] parsed %d test case(s)\n", len(suite.Tests))
	for i, tc := range suite.Tests {
		name := tc.Name
		if name == "" {
			name = fmt.Sprintf("test-%d", i+1)
		}
		fmt.Fprintf(w, "  %d. %s (agent: %s, intent: %q)\n", i+1, name, tc.Agent.Name, tc.Intent)
	}
	return nil
}

func agtestError(w interface{ Write([]byte) (int, error) }, msg string) error {
	if flagJSON {
		resp := JSONResponse{OK: false, Error: map[string]string{"message": msg}}
		data, _ := json.Marshal(resp)
		fmt.Fprintln(w, string(data))
	} else {
		fmt.Fprintf(w, "[agtest] error: %s\n", msg)
	}
	exitCode = 1
	return nil
}
