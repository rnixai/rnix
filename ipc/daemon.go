package ipc

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const daemonPollInterval = 100 * time.Millisecond

// DaemonStartTimeout bounds how long EnsureDaemon waits for a freshly started
// daemon to become ready. A var (not const) and exported so tests can shrink
// it — same pattern as DaemonExe / SocketPathOverride. Production keeps 3s.
var DaemonStartTimeout = 3 * time.Second

// DaemonExe is the executable path used to re-exec the daemon process.
// Defaults to os.Args[0]; overridable for testing.
var DaemonExe = ""

func daemonExe() string {
	if DaemonExe != "" {
		return DaemonExe
	}
	return os.Args[0]
}

// DaemonLockWait is how long a starting daemon waits for another one that is
// starting up or shutting down. A client gives the daemon it started equally
// long before reporting failure.
const DaemonLockWait = 60 * time.Second

// EnsureDaemon ensures a rnix daemon is running and returns a connected Client.
// If the daemon is already running, connects to it. Otherwise, starts a new daemon
// and waits for it to become ready.
//
// The socket file is left alone: a daemon that is merely slow to answer still
// owns it. A new daemon removes a stale one after locking the data directory.
func EnsureDaemon() (*Client, error) {
	sockPath := SocketPath()

	client, err := tryConnect(sockPath)
	if err == nil {
		return client, nil
	}

	exited, err := startDaemon()
	if err != nil {
		return nil, fmt.Errorf("ipc: start daemon: %w", err)
	}

	return waitForStartedDaemon(sockPath, exited)
}

// pingTimeout bounds the wait for a daemon to answer. One that accepts connections
// but hangs must not hang every command with it.
var pingTimeout = 5 * time.Second

// tryConnect attempts to connect and ping the daemon.
func tryConnect(sockPath string) (*Client, error) {
	client, err := DialTimeout(sockPath, time.Second)
	if err != nil {
		return nil, err
	}

	_ = client.SetReadDeadline(time.Now().Add(pingTimeout))
	if _, err := client.Ping(); err != nil {
		client.Close()
		return nil, err
	}
	_ = client.SetReadDeadline(time.Time{})
	return client, nil
}

// cleanStaleSocket removes a leftover socket file if present.
func cleanStaleSocket(sockPath string) {
	os.Remove(sockPath)
}

// stderrLogPath returns the path for the daemon stderr log file.
func stderrLogPath() string {
	return filepath.Join(filepath.Dir(SocketPath()), "daemon-stderr.log")
}

// sessionEnv names the variables that tie a process to the rnix process it runs
// under. A daemon belongs to none: with RNIX_PROC_UUID in its environment it
// takes itself for an orphaned CLI process and kills itself.
var sessionEnv = []string{"RNIX_PROC_UUID", "RNIX_PARENT_PID", "RNIX_SPAWN_DEPTH"}

// ClearSessionEnv removes the session variables from this process, so that the
// daemon's own children do not inherit them.
func ClearSessionEnv() {
	for _, name := range sessionEnv {
		_ = os.Unsetenv(name)
	}
}

func daemonEnv() []string {
	return slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains(sessionEnv, name)
	})
}

// maxStderrLog is the size from which the daemon log is moved aside when a daemon
// starts, so that it does not grow forever.
const maxStderrLog = 10 << 20

// rotateLog renames a log file of at least limit bytes to <path>.1, replacing the
// one before.
func rotateLog(path string, limit int64) {
	if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && info.Size() >= limit {
		_ = os.Rename(path, path+".1")
	}
}

// startDaemon launches a new daemon process in the background. The returned
// channel closes when that process exits.
func startDaemon() (<-chan struct{}, error) {
	sockPath := SocketPath()
	sockDir := filepath.Dir(sockPath)
	if err := makeSocketDir(sockDir); err != nil {
		return nil, err
	}

	logPath := stderrLogPath()
	rotateLog(logPath, maxStderrLog)
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		logFile = nil
	}

	cmd := exec.Command(daemonExe(), "daemon", "--internal")
	setDaemonSysProcAttr(cmd)
	cmd.Stdout = nil
	cmd.Stderr = logFile
	cmd.Stdin = nil
	cmd.Env = daemonEnv()

	if err := cmd.Start(); err != nil {
		if logFile != nil {
			logFile.Close()
		}
		return nil, fmt.Errorf("exec daemon: %w", err)
	}

	if logFile != nil {
		logFile.Close()
	}

	exited := make(chan struct{})
	go func() {
		defer close(exited)
		_ = cmd.Wait()
	}()
	return exited, nil
}

// waitForDaemon polls until the daemon is ready, up to DaemonStartTimeout.
func waitForDaemon(sockPath string) (*Client, error) {
	return waitForStartedDaemon(sockPath, nil)
}

// waitForStartedDaemon is waitForDaemon with more patience while the started
// process is alive: it may be loading a long history or waiting for the previous
// daemon to finish saving. A nil channel means no process to watch.
func waitForStartedDaemon(sockPath string, exited <-chan struct{}) (*Client, error) {
	start := time.Now()
	alive := func() bool {
		if exited == nil {
			return false
		}
		select {
		case <-exited:
			return false
		default:
			return true
		}
	}
	for time.Since(start) < DaemonStartTimeout || (alive() && time.Since(start) < DaemonLockWait) {
		client, err := tryConnect(sockPath)
		if err == nil {
			return client, nil
		}
		time.Sleep(daemonPollInterval)
	}

	detail := readDaemonStderr()
	if detail != "" {
		return nil, fmt.Errorf("ipc: daemon did not start within %s: %s", time.Since(start).Round(time.Second), detail)
	}
	return nil, fmt.Errorf("ipc: daemon did not start within %s", time.Since(start).Round(time.Second))
}

// readDaemonStderr reads the daemon stderr log for startup failure diagnostics.
func readDaemonStderr() string {
	data, err := os.ReadFile(stderrLogPath())
	if err != nil || len(data) == 0 {
		return ""
	}
	s := string(data)
	const maxLen = 512
	if len(s) > maxLen {
		s = s[len(s)-maxLen:]
	}
	return strings.TrimSpace(s)
}

// writePIDFile writes the daemon's PID to rnix.pid for diagnostics.
func writePIDFile(dir string, pid int) {
	pidPath := filepath.Join(dir, "rnix.pid")
	_ = os.WriteFile(pidPath, []byte(strconv.Itoa(pid)+"\n"), 0600)
}

// PrepareSocket removes the socket file a dead daemon left behind and records
// this process as the daemon. The caller must hold the data directory lock.
func PrepareSocket(sockPath string) error {
	if err := makeSocketDir(filepath.Dir(sockPath)); err != nil {
		return err
	}
	if client, err := tryConnect(sockPath); err == nil {
		client.Close()
		return fmt.Errorf("another daemon is already serving %s", sockPath)
	}
	cleanStaleSocket(sockPath)
	writePIDFile(filepath.Dir(sockPath), os.Getpid())
	return nil
}

// WaitForDaemonExit blocks until the daemon process has exited and reports
// whether it did within timeout. A daemon that this process runs under is not
// waited for, because it waits for its own processes before exiting.
func WaitForDaemonExit(pid int, timeout time.Duration) bool {
	if pid <= 0 || pid == os.Getpid() || isAncestor(pid) {
		return true
	}
	deadline := time.Now().Add(timeout)
	for processAlive(pid) {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(daemonPollInterval)
	}
	return true
}

// WaitForDaemonReady polls until a daemon is reachable at the default socket
// path, without starting a new daemon. Use this when an external process
// (e.g. an agent via /dev/shell) is restarting the daemon and the caller
// just needs to reconnect.
func WaitForDaemonReady(timeout time.Duration) (*Client, error) {
	sockPath := SocketPath()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		client, err := tryConnect(sockPath)
		if err == nil {
			return client, nil
		}
		time.Sleep(daemonPollInterval)
	}
	return nil, fmt.Errorf("ipc: daemon not reachable within %s", timeout)
}

// IsDaemonRunning checks if a daemon is reachable at the default socket path.
func IsDaemonRunning() bool {
	client, err := tryConnect(SocketPath())
	if err != nil {
		return false
	}
	client.Close()
	return true
}
