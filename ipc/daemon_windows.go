//go:build windows

package ipc

import (
	"os"
	"os/exec"
)

// setDaemonSysProcAttr is a no-op on Windows (Setsid is Unix-only).
func setDaemonSysProcAttr(cmd *exec.Cmd) {}

func processAlive(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	_ = p.Release()
	return true
}

func isAncestor(pid int) bool { return os.Getppid() == pid }
