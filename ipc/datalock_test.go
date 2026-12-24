package ipc

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	rnixctx "github.com/rnixai/rnix/context"
	"github.com/rnixai/rnix/kernel"
	"github.com/rnixai/rnix/vfs"
)

func TestLockDataDir_WaitsForHolderToExit(t *testing.T) {
	dir := t.TempDir()
	first, err := LockDataDir(dir, filepath.Join(dir, "none.sock"), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LockDataDir(dir, "", 50*time.Millisecond); err == nil {
		t.Fatal("two holders at once")
	}
	time.AfterFunc(200*time.Millisecond, first.Release)
	second, err := LockDataDir(dir, "", 5*time.Second)
	if err != nil {
		t.Fatalf("lock not taken over after release: %v", err)
	}
	second.Release()
}

func TestLockDataDir_ReportsLiveDaemon(t *testing.T) {
	kern := kernel.NewKernel(vfs.NewVFS(vfs.NewDeviceRegistry()), rnixctx.NewManager(), nil)
	defer kern.Shutdown()
	srv := NewServer(kern, nil, "test", "", "")
	dir := t.TempDir()
	sock := filepath.Join(dir, "d.sock")
	if err := srv.ListenAndServe(sock); err != nil {
		t.Fatal(err)
	}
	defer func() { srv.Shutdown(); srv.Wait() }()
	lock, err := LockDataDir(dir, sock, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()

	start := time.Now()
	_, err = LockDataDir(dir, "other.sock", time.Minute)
	var running *DaemonRunningError
	if !errors.As(err, &running) || running.Socket != sock {
		t.Fatalf("err = %v, want DaemonRunningError for %s", err, sock)
	}
	if time.Since(start) > 10*time.Second {
		t.Error("waited although the daemon is alive")
	}
	if err := PrepareSocket(sock); err == nil {
		t.Error("PrepareSocket took the socket away from a live daemon")
	}
	if c, err := tryConnect(sock); err != nil {
		t.Errorf("live daemon lost its socket: %v", err)
	} else {
		c.Close()
	}
}

func TestServer_KeepAliveFuncPreventsIdleExit(t *testing.T) {
	kern := kernel.NewKernel(vfs.NewVFS(vfs.NewDeviceRegistry()), rnixctx.NewManager(), nil)
	defer kern.Shutdown()
	srv := NewServer(kern, nil, "test", "", "")
	srv.IdleTimeout = 50 * time.Millisecond
	pending := make(chan struct{})
	srv.SetKeepAliveFunc(func() bool {
		select {
		case <-pending:
			return false
		default:
			return true
		}
	})
	if err := srv.ListenAndServe(filepath.Join(t.TempDir(), "k.sock")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-srv.Done():
		t.Fatal("server exited while scheduled work was pending")
	case <-time.After(400 * time.Millisecond):
	}
	close(pending)
	select {
	case <-srv.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("server stays up without any work")
	}
	srv.Wait()
}
