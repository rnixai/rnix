//go:build unix

package ipc

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

// setDaemonSysProcAttr sets process attributes so the daemon runs in its own session (Unix).
func setDaemonSysProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// ownedByUser reports whether the file belongs to the current user.
func ownedByUser(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}

// processAlive reports whether pid is still running. A zombie has already
// released everything it held, so it counts as gone.
func processAlive(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	state, _ := procStat(pid)
	return state != 'Z' && state != 'X'
}

// isAncestor reports whether pid is an ancestor of this process. Without /proc
// only the direct parent is checked.
func isAncestor(pid int) bool {
	for cur, depth := os.Getppid(), 0; cur > 1 && depth < 64; depth++ {
		if cur == pid {
			return true
		}
		_, cur = procStat(cur)
	}
	return false
}

// procStat returns the state letter and parent of pid from /proc, or zeros.
func procStat(pid int) (state byte, ppid int) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, 0
	}
	// "pid (comm) state ppid ..." and comm may itself contain ") ".
	_, rest, ok := bytes.Cut(data[max(bytes.LastIndexByte(data, ')'), 0):], []byte(" "))
	fields := bytes.Fields(rest)
	if !ok || len(fields) < 2 {
		return 0, 0
	}
	ppid, _ = strconv.Atoi(string(fields[1]))
	return fields[0][0], ppid
}
