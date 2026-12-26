package shell

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

// TestHelperProcess is a mock process used by tests to simulate shell commands.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_TEST_PROCESS") != "1" {
		return
	}
	switch os.Getenv("GO_TEST_CASE") {
	case "echo_hello":
		fmt.Fprint(os.Stdout, "hello world")
	case "echo_long":
		fmt.Fprint(os.Stdout, "abcdefghijklmnopqrstuvwxyz")
	case "exit1":
		fmt.Fprint(os.Stdout, "some output")
		os.Exit(1)
	case "timeout":
		time.Sleep(5 * time.Second)
	case "partial_then_hang":
		// Emit output, flush, then block past the test's short timeout so the
		// driver's deadline fires while captured output is already buffered
		// (Story 57.1 AC4).
		fmt.Fprint(os.Stdout, "building package foo\n")
		fmt.Fprint(os.Stdout, "building package bar\n")
		os.Stdout.Sync()
		time.Sleep(10 * time.Second)
	case "env_home":
		fmt.Fprint(os.Stdout, os.Getenv("HOME"))
	case "env_spawn_depth":
		fmt.Fprint(os.Stdout, os.Getenv("RNIX_SPAWN_DEPTH"))
	case "env_parent_pid":
		fmt.Fprint(os.Stdout, os.Getenv("RNIX_PARENT_PID"))
	case "env_parent_and_depth":
		fmt.Fprintf(os.Stdout, "%s/%s", os.Getenv("RNIX_PARENT_PID"), os.Getenv("RNIX_SPAWN_DEPTH"))
	}
	os.Exit(0)
}

func mockCmdBuilder(testCase string) CommandBuilder {
	return func(ctx context.Context, name string, args ...string) *exec.Cmd {
		cs := []string{"-test.run=TestHelperProcess", "--"}
		cs = append(cs, args...)
		cmd := exec.CommandContext(ctx, os.Args[0], cs...)
		cmd.Env = append(os.Environ(), "GO_TEST_PROCESS=1", "GO_TEST_CASE="+testCase)
		return cmd
	}
}

// Task 2.3: TestShellFile_WriteAndRead_Success
func TestShellFile_WriteAndRead_Success(t *testing.T) {
	driver := NewDriverWithOptions(DriverOpts{
		CmdBuilder: mockCmdBuilder("echo_hello"),
	})
	f := &ShellFile{driver: driver, devicePath: "/dev/shell"}

	err := f.Write(context.Background(), []byte("echo hello"))
	if err != nil {
		t.Fatalf("unexpected Write error: %v", err)
	}

	data, err := f.Read(0)
	if err != nil {
		t.Fatalf("unexpected Read error: %v", err)
	}
	if string(data) != "hello world" {
		t.Errorf("expected 'hello world', got %q", string(data))
	}
}

// Task 2.4: TestShellFile_Write_EmptyCommand
func TestShellFile_Write_EmptyCommand(t *testing.T) {
	driver := NewDriver()
	f := &ShellFile{driver: driver, devicePath: "/dev/shell"}

	err := f.Write(context.Background(), []byte(""))
	if err == nil {
		t.Fatal("expected error for empty command, got nil")
	}

	var drvErr *types.DriverError
	if !errors.As(err, &drvErr) {
		t.Fatalf("expected *types.DriverError, got %T: %v", err, err)
	}
	if drvErr.Code != types.ErrDriver {
		t.Errorf("expected ErrDriver code, got %q", drvErr.Code)
	}
}

// Task 2.5: TestShellFile_Write_Timeout
func TestShellFile_Write_Timeout(t *testing.T) {
	driver := NewDriverWithOptions(DriverOpts{
		Timeout:    200 * time.Millisecond,
		CmdBuilder: mockCmdBuilder("timeout"),
	})
	f := &ShellFile{driver: driver, devicePath: "/dev/shell"}

	err := f.Write(context.Background(), []byte("sleep 10"))
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}

	var drvErr *types.DriverError
	if !errors.As(err, &drvErr) {
		t.Fatalf("expected *types.DriverError, got %T: %v", err, err)
	}
	if drvErr.Code != types.ErrTimeout {
		t.Errorf("expected ErrTimeout code, got %q", drvErr.Code)
	}
}

// Story 57.1 AC2: the default timeout is raised from 30s to a value realistic
// for compile-class commands. Guards against a silent revert.
func TestDefaultTimeout_RaisedForCompileCommands(t *testing.T) {
	if DefaultTimeout < 120*time.Second {
		t.Errorf("DefaultTimeout = %v, expected >= 120s (Story 57.1 AC2)", DefaultTimeout)
	}
	// NewDriver and a zero-Timeout NewDriverWithOptions both fall back to it.
	if got := NewDriver().defaultTimeout; got != DefaultTimeout {
		t.Errorf("NewDriver default = %v, want %v", got, DefaultTimeout)
	}
	if got := NewDriverWithOptions(DriverOpts{}).defaultTimeout; got != DefaultTimeout {
		t.Errorf("zero-Timeout opts default = %v, want %v", got, DefaultTimeout)
	}
}

// Story 57.1 AC3: a per-call timeout in the command JSON overrides the driver
// default. Here the driver default is large (would not fire), but a tiny
// per-call timeout kills the slow command.
func TestShellFile_Write_PerCallTimeoutOverride(t *testing.T) {
	driver := NewDriverWithOptions(DriverOpts{
		Timeout:    1 * time.Hour, // driver default would never fire
		CmdBuilder: mockCmdBuilder("timeout"),
	})
	f := &ShellFile{driver: driver, devicePath: "/dev/shell"}

	start := time.Now()
	err := f.Write(context.Background(), []byte(`{"command": "sleep 10", "timeout": 1}`))
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected per-call timeout to fire, got nil")
	}
	var drvErr *types.DriverError
	if !errors.As(err, &drvErr) || drvErr.Code != types.ErrTimeout {
		t.Fatalf("expected ErrTimeout DriverError, got %T: %v", err, err)
	}
	// Should fire around the 1s per-call timeout, well under the 1h default.
	if elapsed > 30*time.Second {
		t.Errorf("per-call timeout did not override driver default: elapsed %v", elapsed)
	}
}

// Story 57.1 AC3: a per-call timeout above maxCommandTimeout is clamped down,
// not rejected. We assert the clamp by inspecting the resolved deadline through
// a context-aware builder.
func TestShellFile_Write_PerCallTimeoutClamped(t *testing.T) {
	var gotDeadline time.Duration
	builder := func(ctx context.Context, name string, args ...string) *exec.Cmd {
		if dl, ok := ctx.Deadline(); ok {
			gotDeadline = time.Until(dl)
		}
		// Return a fast no-op command so Write completes immediately.
		cs := []string{"-test.run=TestHelperProcess", "--"}
		cmd := exec.CommandContext(ctx, os.Args[0], cs...)
		cmd.Env = append(os.Environ(), "GO_TEST_PROCESS=1", "GO_TEST_CASE=echo_hello")
		return cmd
	}
	driver := NewDriverWithOptions(DriverOpts{CmdBuilder: builder})
	f := &ShellFile{driver: driver, devicePath: "/dev/shell"}

	// 9999s requested, far above the 600s ceiling.
	err := f.Write(context.Background(), []byte(`{"command": "echo hi", "timeout": 9999}`))
	if err != nil {
		t.Fatalf("unexpected Write error: %v", err)
	}
	// Resolved deadline should be ~maxCommandTimeout (600s), not 9999s.
	if gotDeadline > maxCommandTimeout+5*time.Second || gotDeadline < maxCommandTimeout-30*time.Second {
		t.Errorf("expected deadline clamped to ~%v, got %v", maxCommandTimeout, gotDeadline)
	}
}

// Story 57.1 AC4: on a true deadline timeout, output captured before the kill
// is preserved — buffered for Read AND embedded in the DriverError message
// (the kernel never calls Read after a Write error).
func TestShellFile_Write_TimeoutPreservesPartialOutput(t *testing.T) {
	driver := NewDriverWithOptions(DriverOpts{
		Timeout:    400 * time.Millisecond,
		CmdBuilder: mockCmdBuilder("partial_then_hang"),
	})
	f := &ShellFile{driver: driver, devicePath: "/dev/shell"}

	err := f.Write(context.Background(), []byte("go build ./..."))
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	var drvErr *types.DriverError
	if !errors.As(err, &drvErr) || drvErr.Code != types.ErrTimeout {
		t.Fatalf("expected ErrTimeout DriverError, got %T: %v", err, err)
	}

	// Partial output is readable via Read (AC4: f.response backfilled).
	data, readErr := f.Read(0)
	if readErr != nil {
		t.Fatalf("unexpected Read error: %v", readErr)
	}
	out := string(data)
	if !strings.Contains(out, "building package foo") {
		t.Errorf("expected partial output in Read result, got %q", out)
	}
	if !strings.Contains(out, "timed out after") {
		t.Errorf("expected timeout marker in Read result, got %q", out)
	}

	// And the same partial output is embedded in the error message, since the
	// kernel surfaces the Write error without ever calling Read.
	if !strings.Contains(drvErr.Err.Error(), "building package foo") {
		t.Errorf("expected partial output embedded in error, got %q", drvErr.Err.Error())
	}
}

// Story 57.1 AC5 (deferred-work #128 / ECH-M2): ErrWaitDelay fires because a
// forked background process holds the pipe past the WaitDelay grace window, but
// the command itself exited 0 and the context was never cancelled. This must
// NOT be treated as a hard timeout: output is kept and Write returns nil with a
// soft warning appended.
//
// Uses a real command (the bug is specific to stdlib pipe handling). Driver
// timeout is large (30s) so ctx is not cancelled; the WaitDelay fires first.
func TestShellFile_Write_ErrWaitDelayKeepsOutputNotTimeout(t *testing.T) {
	// This path sleeps through the ENTIRE grace window (the background child
	// holds the pipe until WaitDelay force-closes it), so inject a short
	// window instead of the production 5s. 1s keeps ample margin for the
	// stdout copier to drain "done-ok" before the force-close on a loaded
	// -race runner. Not t.Parallel: the injection would race with concurrent
	// Writes reading waitDelay — t.Setenv (panics under t.Parallel) enforces
	// that mechanically.
	t.Setenv("RNIX_TEST_TIMEOUT_INJECTION", "1")
	origWaitDelay := waitDelay
	waitDelay = 1 * time.Second
	t.Cleanup(func() { waitDelay = origWaitDelay })

	driver := NewDriverWithOptions(DriverOpts{
		Timeout: 30 * time.Second,
	})
	f := &ShellFile{driver: driver, devicePath: "/dev/shell"}

	start := time.Now()
	// Main sh prints, then forks a background sleep that inherits the pipe and
	// exits 0. Pipe stays open → ErrWaitDelay after waitDelay (1s injected);
	// ctx (30s) is never cancelled.
	err := f.Write(context.Background(), []byte("echo done-ok; (sleep 30 &); exit 0"))
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("ErrWaitDelay with clean exit must NOT be an error, got: %v", err)
	}
	// Fires around waitDelay, well before the 30s driver timeout.
	if elapsed > 20*time.Second {
		t.Fatalf("expected ErrWaitDelay path (~waitDelay), elapsed %v (ctx cancelled instead?)", elapsed)
	}

	data, readErr := f.Read(0)
	if readErr != nil {
		t.Fatalf("unexpected Read error: %v", readErr)
	}
	out := string(data)
	if !strings.Contains(out, "done-ok") {
		t.Errorf("expected captured output 'done-ok', got %q", out)
	}
	if !strings.Contains(out, "warning") {
		t.Errorf("expected soft-warning in output, got %q", out)
	}
}
func TestShellFile_Read_BeforeWrite(t *testing.T) {
	driver := NewDriver()
	f := &ShellFile{driver: driver, devicePath: "/dev/shell"}

	_, err := f.Read(0)
	if err == nil {
		t.Fatal("expected error for read before write, got nil")
	}

	var drvErr *types.DriverError
	if !errors.As(err, &drvErr) {
		t.Fatalf("expected *types.DriverError, got %T: %v", err, err)
	}
	if !strings.Contains(drvErr.Err.Error(), "no output available") {
		t.Errorf("expected 'no output available' message, got: %v", drvErr.Err)
	}
}

// Task 2.7: TestShellFile_Read_PartialLength
func TestShellFile_Read_PartialLength(t *testing.T) {
	driver := NewDriverWithOptions(DriverOpts{
		CmdBuilder: mockCmdBuilder("echo_long"),
	})
	f := &ShellFile{driver: driver, devicePath: "/dev/shell"}

	err := f.Write(context.Background(), []byte("echo"))
	if err != nil {
		t.Fatalf("unexpected Write error: %v", err)
	}

	// Read first 5 bytes
	data, err := f.Read(5)
	if err != nil {
		t.Fatalf("unexpected Read error: %v", err)
	}
	if string(data) != "abcde" {
		t.Errorf("expected 'abcde', got %q", string(data))
	}

	// Read next 5 bytes
	data, err = f.Read(5)
	if err != nil {
		t.Fatalf("unexpected Read error: %v", err)
	}
	if string(data) != "fghij" {
		t.Errorf("expected 'fghij', got %q", string(data))
	}

	// Read remaining
	data, err = f.Read(0)
	if err != nil {
		t.Fatalf("unexpected Read error: %v", err)
	}
	if string(data) != "klmnopqrstuvwxyz" {
		t.Errorf("expected 'klmnopqrstuvwxyz', got %q", string(data))
	}
}

// Task 2.8: TestShellFile_Close_DoubleClose
func TestShellFile_Close_DoubleClose(t *testing.T) {
	driver := NewDriver()
	f := &ShellFile{driver: driver, devicePath: "/dev/shell"}

	err := f.Close()
	if err != nil {
		t.Fatalf("unexpected first Close error: %v", err)
	}

	err = f.Close()
	if err == nil {
		t.Fatal("expected error for double close, got nil")
	}

	if _, ok := errors.AsType[*types.DriverError](err); !ok {
		t.Fatalf("expected *types.DriverError, got %T: %v", err, err)
	}
}

// Review D1: when the PARENT context is cancelled (process kill / SIGTERM /
// daemon shutdown) rather than the driver deadline expiring, the captured
// partial output must be preserved (like AC4) and tagged as canceled — NOT
// discarded by the generic "command execution failed" path, and NOT mislabeled
// as a timeout. Driver timeout is large so only the cancellation fires.
func TestShellFile_Write_ParentCancelPreservesPartialOutput(t *testing.T) {
	driver := NewDriverWithOptions(DriverOpts{
		Timeout:    30 * time.Second, // large — the deadline must not fire
		CmdBuilder: mockCmdBuilder("partial_then_hang"),
	})
	f := &ShellFile{driver: driver, devicePath: "/dev/shell"}

	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		errc <- f.Write(ctx, []byte("go build ./..."))
	}()
	// Let the command emit its partial output, then cancel the parent context.
	time.Sleep(300 * time.Millisecond)
	cancel()

	err := <-errc // happens-after the Write returns: f.response is safe to read
	if err == nil {
		t.Fatal("expected error on parent cancel, got nil")
	}
	var drvErr *types.DriverError
	if !errors.As(err, &drvErr) {
		t.Fatalf("expected *types.DriverError, got %T: %v", err, err)
	}
	if drvErr.Code == types.ErrTimeout {
		t.Errorf("parent cancel must NOT be tagged as ErrTimeout")
	}

	out := string(f.response)
	if !strings.Contains(out, "building package foo") {
		t.Errorf("expected partial output preserved, got %q", out)
	}
	if !strings.Contains(out, "canceled") {
		t.Errorf("expected cancel marker in output, got %q", out)
	}
	if !strings.Contains(drvErr.Err.Error(), "canceled") {
		t.Errorf("expected cancel marker in error, got %q", drvErr.Err.Error())
	}
}

// Task 2.9: TestShellFile_Write_AfterClose
func TestShellFile_Write_AfterClose(t *testing.T) {
	driver := NewDriver()
	f := &ShellFile{driver: driver, devicePath: "/dev/shell"}
	_ = f.Close()

	err := f.Write(context.Background(), []byte("echo test"))
	if err == nil {
		t.Fatal("expected error for write after close, got nil")
	}

	var drvErr *types.DriverError
	if !errors.As(err, &drvErr) {
		t.Fatalf("expected *types.DriverError, got %T: %v", err, err)
	}
	if drvErr.Code != types.ErrDriver {
		t.Errorf("expected ErrDriver code, got %q", drvErr.Code)
	}
}

// Task 2.10: TestShellFile_Read_AfterClose
func TestShellFile_Read_AfterClose(t *testing.T) {
	driver := NewDriver()
	f := &ShellFile{driver: driver, devicePath: "/dev/shell"}
	_ = f.Close()

	_, err := f.Read(0)
	if err == nil {
		t.Fatal("expected error for read after close, got nil")
	}

	var drvErr *types.DriverError
	if !errors.As(err, &drvErr) {
		t.Fatalf("expected *types.DriverError, got %T: %v", err, err)
	}
	if drvErr.Code != types.ErrDriver {
		t.Errorf("expected ErrDriver code, got %q", drvErr.Code)
	}
}

// Task 2.11: TestShellFile_Stat
func TestShellFile_Stat(t *testing.T) {
	driver := NewDriverWithOptions(DriverOpts{
		CmdBuilder: mockCmdBuilder("echo_hello"),
	})
	f := &ShellFile{driver: driver, devicePath: "/dev/shell"}

	// Stat before write — size should be 0
	stat, err := f.Stat()
	if err != nil {
		t.Fatalf("unexpected Stat error: %v", err)
	}
	if stat.Name != "/dev/shell" {
		t.Errorf("expected Name '/dev/shell', got %q", stat.Name)
	}
	if stat.Size != 0 {
		t.Errorf("expected Size 0 before write, got %d", stat.Size)
	}
	if !stat.IsDevice {
		t.Error("expected IsDevice true")
	}
	if stat.DevicePath != "/dev/shell" {
		t.Errorf("expected DevicePath '/dev/shell', got %q", stat.DevicePath)
	}

	// Write and check size
	_ = f.Write(context.Background(), []byte("echo hello"))
	stat, err = f.Stat()
	if err != nil {
		t.Fatalf("unexpected Stat error after write: %v", err)
	}
	if stat.Size != int64(len("hello world")) {
		t.Errorf("expected Size %d after write, got %d", len("hello world"), stat.Size)
	}
}

// Task 2.12: TestShellFile_Stat_AfterClose
func TestShellFile_Stat_AfterClose(t *testing.T) {
	driver := NewDriver()
	f := &ShellFile{driver: driver, devicePath: "/dev/shell"}
	_ = f.Close()

	_, err := f.Stat()
	if err == nil {
		t.Fatal("expected error for stat after close, got nil")
	}

	var drvErr *types.DriverError
	if !errors.As(err, &drvErr) {
		t.Fatalf("expected *types.DriverError, got %T: %v", err, err)
	}
	if drvErr.Code != types.ErrDriver {
		t.Errorf("expected ErrDriver code, got %q", drvErr.Code)
	}
}

// Task 2.13: TestShellFile_Write_NonZeroExitCode
func TestShellFile_Write_NonZeroExitCode(t *testing.T) {
	driver := NewDriverWithOptions(DriverOpts{
		CmdBuilder: mockCmdBuilder("exit1"),
	})
	f := &ShellFile{driver: driver, devicePath: "/dev/shell"}

	err := f.Write(context.Background(), []byte("false"))
	if err != nil {
		t.Fatalf("non-zero exit code should NOT be a driver error, got: %v", err)
	}

	data, err := f.Read(0)
	if err != nil {
		t.Fatalf("unexpected Read error: %v", err)
	}
	output := string(data)
	if !strings.Contains(output, "some output") {
		t.Errorf("expected output to contain 'some output', got %q", output)
	}
	if !strings.Contains(output, "exit_code: 1") {
		t.Errorf("expected output to contain exit code info, got %q", output)
	}
}

// Task 2.14: TestShellDriver_InheritsEnv
func TestShellDriver_InheritsEnv(t *testing.T) {
	driver := NewDriverWithOptions(DriverOpts{
		CmdBuilder: mockCmdBuilder("env_home"),
	})
	f := &ShellFile{driver: driver, devicePath: "/dev/shell"}

	err := f.Write(context.Background(), []byte("echo $HOME"))
	if err != nil {
		t.Fatalf("unexpected Write error: %v", err)
	}

	data, err := f.Read(0)
	if err != nil {
		t.Fatalf("unexpected Read error: %v", err)
	}
	// The mock echoes os.Getenv("HOME"), which should be non-empty
	home := os.Getenv("HOME")
	if string(data) != home {
		t.Errorf("expected HOME=%q, got %q", home, string(data))
	}
}

// CR-M2: TestDefaultCommandBuilder_InheritsEnv verifies the production CommandBuilder
// creates a Cmd with nil Env, which is Go's contract for inheriting parent environment (NFR14).
func TestDefaultCommandBuilder_InheritsEnv(t *testing.T) {
	cmd := defaultCommandBuilder(context.Background(), "echo", "test")
	if cmd.Env != nil {
		t.Errorf("expected Cmd.Env to be nil (inherits parent env), got %v", cmd.Env)
	}
}

// CR-M3: TestShellFile_Read_EOF verifies Read returns nil,nil after all output is consumed.
func TestShellFile_Read_EOF(t *testing.T) {
	driver := NewDriverWithOptions(DriverOpts{
		CmdBuilder: mockCmdBuilder("echo_hello"),
	})
	f := &ShellFile{driver: driver, devicePath: "/dev/shell"}

	err := f.Write(context.Background(), []byte("echo hello"))
	if err != nil {
		t.Fatalf("unexpected Write error: %v", err)
	}

	// Consume all output
	_, err = f.Read(0)
	if err != nil {
		t.Fatalf("unexpected Read error: %v", err)
	}

	// Subsequent Read should return nil, nil (EOF)
	data, err := f.Read(0)
	if err != nil {
		t.Fatalf("expected nil error on EOF, got: %v", err)
	}
	if data != nil {
		t.Errorf("expected nil data on EOF, got %q", string(data))
	}
}

// CR-H1: TestShellFile_Write_CmdExecutionFailure verifies non-ExitError failures
// return *types.DriverError instead of being silently ignored.
func TestShellFile_Write_CmdExecutionFailure(t *testing.T) {
	// Create a CommandBuilder that returns a command for a non-existent binary
	failBuilder := func(ctx context.Context, name string, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "/nonexistent/binary/path")
	}
	driver := NewDriverWithOptions(DriverOpts{
		CmdBuilder: failBuilder,
	})
	f := &ShellFile{driver: driver, devicePath: "/dev/shell"}

	err := f.Write(context.Background(), []byte("anything"))
	if err == nil {
		t.Fatal("expected error for command execution failure, got nil")
	}

	var drvErr *types.DriverError
	if !errors.As(err, &drvErr) {
		t.Fatalf("expected *types.DriverError, got %T: %v", err, err)
	}
	if drvErr.Code != types.ErrDriver {
		t.Errorf("expected ErrDriver code, got %q", drvErr.Code)
	}
}

// TestShellFile_Write_JSONCommand verifies Write accepts JSON {"command": "..."} format
// from kernel ToolData (the format LLM tool calls produce).
func TestShellFile_Write_JSONCommand(t *testing.T) {
	driver := NewDriverWithOptions(DriverOpts{
		CmdBuilder: mockCmdBuilder("echo_hello"),
	})
	f := &ShellFile{driver: driver, devicePath: "/dev/shell"}

	// Write JSON format (as sent by kernel's reasonStep tool_call handler)
	err := f.Write(context.Background(), []byte(`{"command": "echo hello"}`))
	if err != nil {
		t.Fatalf("unexpected Write error: %v", err)
	}

	data, err := f.Read(0)
	if err != nil {
		t.Fatalf("unexpected Read error: %v", err)
	}
	if string(data) != "hello world" {
		t.Errorf("expected 'hello world', got %q", string(data))
	}
}

// TestExtractCommand verifies both JSON and plain string formats, plus the
// optional per-call timeout (Story 57.1 AC3).
func TestExtractCommand(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		want        string
		wantTimeout time.Duration
		wantErr     bool
	}{
		{"plain string", "echo hello", "echo hello", 0, false},
		{"JSON object", `{"command": "ls -la"}`, "ls -la", 0, false},
		{"JSON empty command", `{"command": ""}`, "", 0, true},
		{"empty string", "", "", 0, false},
		{"invalid JSON", `{bad json`, "{bad json", 0, false},
		{"JSON without command field", `{"foo": "bar"}`, "", 0, true},
		{"shell group", `{ echo a; echo b; }`, `{ echo a; echo b; }`, 0, false},
		{"timeout as string", `{"command": "ls", "timeout": "30"}`, "ls", 30 * time.Second, false},
		{"timeout as duration", `{"command": "ls", "timeout": "2m"}`, "ls", 2 * time.Minute, false},
		{"timeout as fraction", `{"command": "ls", "timeout": 1.5}`, "ls", 2 * time.Second, false},
		{"timeout NaN", `{"command": "ls", "timeout": "NaN"}`, "ls", 0, false},
		{"timeout is not a time", `{"command": "ls", "timeout": "soon"}`, "", 0, true},
		{"command is not a string", `{"command": ["ls"]}`, "", 0, true},
		{"JSON with timeout", `{"command": "go build", "timeout": 300}`, "go build", 300 * time.Second, false},
		{"JSON with zero timeout", `{"command": "ls", "timeout": 0}`, "ls", 0, false},
		{"JSON with negative timeout", `{"command": "ls", "timeout": -5}`, "ls", 0, false},
		// Review P1: clamp in seconds-space before the multiply. A value above
		// the 600s ceiling is clamped down; an int64-overflowing value (which
		// would wrap to a tiny/negative duration past the Write-side clamp) is
		// also caught here and clamped, never wrapped.
		{"JSON with above-ceiling timeout", `{"command": "go build", "timeout": 99999}`, "go build", maxCommandTimeout, false},
		{"JSON with overflow timeout", `{"command": "x", "timeout": 18446744074}`, "x", maxCommandTimeout, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, gotTimeout, err := extractCommand([]byte(tt.input))
			if (err != nil) != tt.wantErr {
				t.Errorf("extractCommand(%q) error = %v, want error: %v", tt.input, err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("extractCommand(%q) command = %q, want %q", tt.input, got, tt.want)
			}
			if gotTimeout != tt.wantTimeout {
				t.Errorf("extractCommand(%q) timeout = %v, want %v", tt.input, gotTimeout, tt.wantTimeout)
			}
		})
	}
}

// TestShellFile_Write_BackgroundProcessPipeLeak guards against the EchoMatrix
// PID 9 STALL regression: shell command forks a background process that
// inherits cmd.Stdout/cmd.Stderr pipes; main sh exits but grandchild keeps
// pipes open, io.Copy hangs on os.File.Read, Cmd.Wait → awaitGoroutines
// deadlocks the reasonStep goroutine.
//
// Without WaitDelay + Setpgid + Cancel(kill -pgid), Write would hang for the
// duration of the background sleep (here 30s). With the fix, ctx cancellation
// kills the whole process group and Write returns within seconds.
//
// Uses a real exec.Command (not mockCmdBuilder) because the bug is specific
// to how stdlib os/exec handles inherited pipe fds.
func TestShellFile_Write_BackgroundProcessPipeLeak(t *testing.T) {
	// The exit path is ctx cancel (500ms) + the waitDelay backstop before
	// stdlib force-closes the inherited pipes — inject a shorter window so the
	// backstop costs ~2s, not the production 5s. The injected value MUST stay
	// comfortably above the 500ms driver timeout: WaitDelay arms when the main
	// sh exits (≈t0), so if it fires before the ctx path finishes (cancel →
	// SIGKILL pgrp → pipe EOF → Wait) the run takes the ErrWaitDelay soft path
	// (nil error) instead of the ErrTimeout path under test. 2s leaves ~1.5s
	// of completion margin for loaded -race runners. Not t.Parallel — enforced
	// by t.Setenv (panics under t.Parallel).
	t.Setenv("RNIX_TEST_TIMEOUT_INJECTION", "1")
	origWaitDelay := waitDelay
	waitDelay = 2 * time.Second
	t.Cleanup(func() { waitDelay = origWaitDelay })

	driver := NewDriverWithOptions(DriverOpts{
		Timeout: 500 * time.Millisecond,
	})
	f := &ShellFile{driver: driver, devicePath: "/dev/shell"}

	// Background sleep 30s holds stdout/stderr; main sh exits immediately.
	// Pre-fix: Write hangs ≥30s waiting for sleep to release the pipes.
	// Post-fix: ctx timeout (500ms) triggers cmd.Cancel which SIGKILLs the
	// whole pgrp, freeing pipes; Write returns ErrTimeout well under the
	// ceiling. Ceiling 10s = driver timeout (500ms) + injected waitDelay +
	// generous headroom for race detector / virtualized CI overhead — a
	// pre-fix regression still blows past it (≥30s).
	start := time.Now()
	err := f.Write(context.Background(), []byte("(sleep 30 &); exit 0"))
	elapsed := time.Since(start)

	if elapsed > 10*time.Second {
		t.Fatalf("Write took %v, expected ≤10s (regression: WaitDelay/Setpgid/Cancel missing?)", elapsed)
	}
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}

	var drvErr *types.DriverError
	if !errors.As(err, &drvErr) {
		t.Fatalf("expected *types.DriverError, got %T: %v", err, err)
	}
	if drvErr.Code != types.ErrTimeout {
		t.Errorf("expected ErrTimeout code, got %q (err=%v)", drvErr.Code, drvErr.Err)
	}
}

// Task 2.15: TestFileFactory_ReturnsShellFile
func TestFileFactory_ReturnsShellFile(t *testing.T) {
	driver := NewDriver()
	factory := FileFactory(driver, "/dev/shell")

	// O_RDWR should work
	file, err := factory("", vfs.O_RDWR, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sf, ok := file.(*ShellFile)
	if !ok {
		t.Fatalf("expected *ShellFile, got %T", file)
	}
	if sf.devicePath != "/dev/shell" {
		t.Errorf("expected devicePath '/dev/shell', got %q", sf.devicePath)
	}
	if sf.driver != driver {
		t.Error("expected driver to match")
	}

	// O_RDONLY should also work
	file, err = factory("", vfs.O_RDONLY, "")
	if err != nil {
		t.Fatalf("unexpected error for O_RDONLY: %v", err)
	}
	if file == nil {
		t.Fatal("expected non-nil file for O_RDONLY")
	}

	// O_WRONLY should also work
	file, err = factory("", vfs.O_WRONLY, "")
	if err != nil {
		t.Fatalf("unexpected error for O_WRONLY: %v", err)
	}
	if file == nil {
		t.Fatal("expected non-nil file for O_WRONLY")
	}
}

func TestShellFile_Write_UsesWorkDir(t *testing.T) {
	// Use a real command to verify cmd.Dir is set correctly
	driver := NewDriver()
	factory := FileFactory(driver, "/dev/shell")

	// Create a temp directory to use as workDir
	tmpDir := t.TempDir()

	file, err := factory("", vfs.O_RDWR, tmpDir)
	if err != nil {
		t.Fatalf("FileFactory failed: %v", err)
	}
	defer file.Close()

	// pwd should return the workDir
	ctx := context.Background()
	err = file.Write(ctx, []byte("pwd"))
	if err != nil {
		t.Fatalf("Write failed: %v", err)
	}

	data, err := file.Read(0)
	if err != nil {
		t.Fatalf("Read failed: %v", err)
	}

	output := strings.TrimSpace(string(data))
	if output != tmpDir {
		t.Errorf("pwd output = %q, want %q", output, tmpDir)
	}
}

func TestDangerousCommand_RnixApplyBlocked(t *testing.T) {
	blocked := []string{
		`rnix apply "build a blog"`,
		`rnix apply --yes "add auth"`,
		`rnix  apply "test"`,
		`echo x && rnix apply "nested"`,
	}
	for _, cmd := range blocked {
		if err := checkDangerousCommand(cmd); err == nil {
			t.Errorf("expected %q to be blocked, but it passed", cmd)
		}
	}

	allowed := []string{
		`rnix ps -a`,
		`rnix daemon status`,
		`rnix log 42`,
		`rnix intent status intent-1`,
		`rnix -i "intent text"`,
		`rnix -yi "with flags"`,
	}
	for _, cmd := range allowed {
		if err := checkDangerousCommand(cmd); err != nil {
			t.Errorf("expected %q to be allowed, got: %v", cmd, err)
		}
	}
}

func TestShellFile_CallerProcessInfoAware(t *testing.T) {
	driver := NewDriver()
	f := &ShellFile{driver: driver, devicePath: "/dev/shell"}

	var cpia vfs.CallerProcessInfoAware = f
	cpia.SetCallerProcessInfo(42, 3)

	if f.callerPID != 42 {
		t.Errorf("expected callerPID=42, got %d", f.callerPID)
	}
	if f.callerDepth != 3 {
		t.Errorf("expected callerDepth=3, got %d", f.callerDepth)
	}
}

func TestShellFile_Write_InjectsSpawnDepthEnv(t *testing.T) {
	builder := func(ctx context.Context, name string, args ...string) *exec.Cmd {
		cs := []string{"-test.run=TestHelperProcess", "--"}
		cs = append(cs, args...)
		cmd := exec.CommandContext(ctx, os.Args[0], cs...)
		cmd.Env = append(os.Environ(), "GO_TEST_PROCESS=1", "GO_TEST_CASE=echo_hello")
		return cmd
	}

	driver := NewDriverWithOptions(DriverOpts{CmdBuilder: builder})

	// callerDepth=2: Write should inject RNIX_SPAWN_DEPTH=2 (appended to existing cmd.Env)
	f := &ShellFile{driver: driver, devicePath: "/dev/shell", callerDepth: 2}
	err := f.Write(context.Background(), []byte("echo test"))
	if err != nil {
		t.Fatalf("unexpected Write error with depth=2: %v", err)
	}

	// callerDepth=0: Write should NOT modify cmd.Env
	f2 := &ShellFile{driver: driver, devicePath: "/dev/shell", callerDepth: 0}
	err = f2.Write(context.Background(), []byte("echo test"))
	if err != nil {
		t.Fatalf("unexpected Write error with depth=0: %v", err)
	}
}

func TestShellFile_Write_SpawnDepthEnvPropagation(t *testing.T) {
	// Use a helper process that echoes RNIX_SPAWN_DEPTH
	// Coverage-instrumented test binaries flush coverage data at exit; when
	// re-exec'd as a helper without a writable GOCOVERDIR, the runtime prints
	// "GOCOVERDIR not set" to stderr. The driver merges stdout+stderr, so under
	// `go test -cover` that warning would corrupt the RNIX_SPAWN_DEPTH output.
	// Point the helper at a throwaway GOCOVERDIR to silence it — without
	// inheriting the parent env, which would defeat this test's isolation.
	gocovDir := t.TempDir()
	builder := func(ctx context.Context, name string, args ...string) *exec.Cmd {
		cs := []string{"-test.run=TestHelperProcess", "--"}
		cs = append(cs, args...)
		cmd := exec.CommandContext(ctx, os.Args[0], cs...)
		cmd.Env = []string{"GO_TEST_PROCESS=1", "GO_TEST_CASE=env_spawn_depth", "GOCOVERDIR=" + gocovDir}
		return cmd
	}

	driver := NewDriverWithOptions(DriverOpts{CmdBuilder: builder})
	f := &ShellFile{driver: driver, devicePath: "/dev/shell", callerDepth: 5}

	err := f.Write(context.Background(), []byte("echo $RNIX_SPAWN_DEPTH"))
	if err != nil {
		t.Fatalf("unexpected Write error: %v", err)
	}

	data, err := f.Read(0)
	if err != nil {
		t.Fatalf("unexpected Read error: %v", err)
	}
	if string(data) != "5" {
		t.Errorf("expected RNIX_SPAWN_DEPTH=5, got %q", string(data))
	}
}

func TestShellFile_Write_ParentPIDEnvPropagation(t *testing.T) {
	gocovDir := t.TempDir()
	builder := func(ctx context.Context, name string, args ...string) *exec.Cmd {
		cs := []string{"-test.run=TestHelperProcess", "--"}
		cs = append(cs, args...)
		cmd := exec.CommandContext(ctx, os.Args[0], cs...)
		cmd.Env = []string{"GO_TEST_PROCESS=1", "GO_TEST_CASE=env_parent_pid", "GOCOVERDIR=" + gocovDir}
		return cmd
	}

	driver := NewDriverWithOptions(DriverOpts{CmdBuilder: builder})
	f := &ShellFile{driver: driver, devicePath: "/dev/shell", callerPID: 42}

	err := f.Write(context.Background(), []byte("echo $RNIX_PARENT_PID"))
	if err != nil {
		t.Fatalf("unexpected Write error: %v", err)
	}

	data, err := f.Read(0)
	if err != nil {
		t.Fatalf("unexpected Read error: %v", err)
	}
	if string(data) != "42" {
		t.Errorf("expected RNIX_PARENT_PID=42, got %q", string(data))
	}
}

func TestShellFile_Write_ParentPIDZeroDoesNotInject(t *testing.T) {
	var cmdSeen *exec.Cmd
	builder := func(ctx context.Context, name string, args ...string) *exec.Cmd {
		cs := []string{"-test.run=TestHelperProcess", "--"}
		cs = append(cs, args...)
		cmd := exec.CommandContext(ctx, os.Args[0], cs...)
		cmd.Env = []string{"GO_TEST_PROCESS=1", "GO_TEST_CASE=echo_hello", "GOCOVERDIR=" + t.TempDir()}
		cmdSeen = cmd
		return cmd
	}

	driver := NewDriverWithOptions(DriverOpts{CmdBuilder: builder})
	f := &ShellFile{driver: driver, devicePath: "/dev/shell", callerPID: 0}

	if err := f.Write(context.Background(), []byte("echo test")); err != nil {
		t.Fatalf("unexpected Write error: %v", err)
	}
	if cmdSeen == nil {
		t.Fatal("command builder was not called")
	}
	if slices.ContainsFunc(cmdSeen.Env, func(v string) bool { return strings.HasPrefix(v, "RNIX_PARENT_PID=") }) {
		t.Fatalf("RNIX_PARENT_PID should not be injected when callerPID=0, env=%v", cmdSeen.Env)
	}
}

func TestShellFile_Write_ParentPIDAndSpawnDepthCoexist(t *testing.T) {
	gocovDir := t.TempDir()
	builder := func(ctx context.Context, name string, args ...string) *exec.Cmd {
		cs := []string{"-test.run=TestHelperProcess", "--"}
		cs = append(cs, args...)
		cmd := exec.CommandContext(ctx, os.Args[0], cs...)
		cmd.Env = []string{"GO_TEST_PROCESS=1", "GO_TEST_CASE=env_parent_and_depth", "GOCOVERDIR=" + gocovDir}
		return cmd
	}

	driver := NewDriverWithOptions(DriverOpts{CmdBuilder: builder})
	f := &ShellFile{driver: driver, devicePath: "/dev/shell", callerPID: 77, callerDepth: 3}

	err := f.Write(context.Background(), []byte("echo parent/depth"))
	if err != nil {
		t.Fatalf("unexpected Write error: %v", err)
	}

	data, err := f.Read(0)
	if err != nil {
		t.Fatalf("unexpected Read error: %v", err)
	}
	if string(data) != "77/3" {
		t.Errorf("expected RNIX_PARENT_PID/RNIX_SPAWN_DEPTH = 77/3, got %q", string(data))
	}
}

func TestShellDriver_ToolDefs(t *testing.T) {
	d := NewDriver()
	defs := d.ToolDefs()

	if len(defs) != 1 {
		t.Fatalf("expected 1 tool def, got %d", len(defs))
	}
	if defs[0].Name != "Bash" {
		t.Fatalf("expected tool name 'Bash', got %q", defs[0].Name)
	}
	if defs[0].Description == "" {
		t.Fatal("expected non-empty description")
	}

	params := defs[0].Parameters
	if params["type"] != "object" {
		t.Fatalf("expected parameters type 'object', got %v", params["type"])
	}
	props, ok := params["properties"].(map[string]any)
	if !ok {
		t.Fatal("expected properties map")
	}
	if _, ok := props["command"]; !ok {
		t.Fatal("expected 'command' property")
	}
	// Story 57.1 AC3: optional per-call timeout parameter.
	timeoutProp, ok := props["timeout"].(map[string]any)
	if !ok {
		t.Fatal("expected 'timeout' property (Story 57.1 AC3)")
	}
	if timeoutProp["type"] != "integer" {
		t.Errorf("expected timeout type 'integer', got %v", timeoutProp["type"])
	}
	if desc, _ := timeoutProp["description"].(string); desc == "" {
		t.Error("expected non-empty timeout description")
	}
	req, ok := params["required"].([]string)
	if !ok {
		t.Fatal("expected required to be []string")
	}
	// timeout stays optional — only command is required.
	if len(req) != 1 || req[0] != "command" {
		t.Fatalf("expected required=['command'], got %v", req)
	}
}

// TestTimeoutDefaultsUnchanged pins the production default of the injectable
// waitDelay var. Since it became test-injectable, nothing else asserts the 5s
// value — this guard catches both a silently changed default and an injecting
// test that forgot its t.Cleanup restore (which would poison every later
// sequential test in the package). Not t.Parallel: it must observe the
// un-injected value.
func TestTimeoutDefaultsUnchanged(t *testing.T) {
	if waitDelay != 5*time.Second {
		t.Errorf("waitDelay = %v, want 5s (production default; injected value leaked from another test?)", waitDelay)
	}
}
