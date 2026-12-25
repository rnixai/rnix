package ipc

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"
)

// errLockHeld is returned by tryLockFile when another process holds the lock.
var errLockHeld = errors.New("lock held by another process")

const dataLockName = "daemon.lock"

// lockOwner is written into the lock file so that others can find the holder.
type lockOwner struct {
	PID    int    `json:"pid"`
	Socket string `json:"socket"`
}

// DaemonRunningError reports that a live daemon already owns the data directory.
type DaemonRunningError struct {
	DataDir string
	PID     int
	Socket  string
}

func (e *DaemonRunningError) Error() string {
	return fmt.Sprintf("data directory %s is in use by daemon pid %d (socket %s)", e.DataDir, e.PID, e.Socket)
}

// DataDirLock is the exclusive right to read and write a data directory. The
// operating system drops it when the process exits, however it exits.
type DataDirLock struct{ f *os.File }

// Release gives up the lock. The file stays: removing it would let two daemons
// lock two different files under the same name.
func (l *DataDirLock) Release() {
	if l != nil && l.f != nil {
		_ = l.f.Close()
		l.f = nil
	}
}

// LockDataDir makes this process the only daemon using dataDir. If the holder
// answers on its socket it returns DaemonRunningError; otherwise the holder is
// starting up or shutting down, and LockDataDir waits up to wait for it.
func LockDataDir(dataDir, socketPath string, wait time.Duration) (*DataDirLock, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}
	// Conversations and tool output are stored here. Older versions created the
	// directory readable for everyone on the machine.
	if info, err := os.Stat(dataDir); err == nil && info.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(dataDir, 0o700); err != nil {
			log.Printf("[daemon] warn: %s is accessible to other users and cannot be restricted: %v", dataDir, err)
		}
	}
	path := filepath.Join(dataDir, dataLockName)
	deadline := time.Now().Add(wait)
	for {
		f, err := tryLockFile(path)
		if err == nil {
			if data, merr := json.Marshal(lockOwner{PID: os.Getpid(), Socket: socketPath}); merr == nil {
				_ = f.Truncate(0)
				_, _ = f.WriteAt(data, 0)
			}
			return &DataDirLock{f: f}, nil
		}
		if !errors.Is(err, errLockHeld) {
			// Some network filesystems have no locks. Running unprotected, as
			// before, beats not running at all.
			log.Printf("[daemon] warn: cannot lock %s, continuing without protection against a second daemon: %v", path, err)
			return &DataDirLock{}, nil
		}

		var owner lockOwner
		if data, rerr := os.ReadFile(path); rerr == nil {
			_ = json.Unmarshal(data, &owner)
		}
		if owner.Socket != "" {
			if c, cerr := tryConnect(owner.Socket); cerr == nil {
				c.Close()
				return nil, &DaemonRunningError{DataDir: dataDir, PID: owner.PID, Socket: owner.Socket}
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("data directory %s is still locked by pid %d after %s", dataDir, owner.PID, wait)
		}
		time.Sleep(daemonPollInterval)
	}
}
