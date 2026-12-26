package main

import (
	"fmt"
	"os"
	"strconv"

	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/ipc"
	"github.com/spf13/cobra"
)

var suspendCmd = &cobra.Command{
	Use:   "suspend <pid>",
	Short: "Suspend a running agent process",
	Args:  cobra.ExactArgs(1),
	RunE:  runSuspend,
}

func runSuspend(cmd *cobra.Command, args []string) error {
	pidNum, err := strconv.ParseUint(args[0], 10, 64)
	if err != nil {
		return fail(os.Stdout, "PID "+args[0], "invalid PID (expected number)",
			fmt.Sprintf("PID %s: not a valid process ID", args[0]), "rnix ps  to see active processes")
	}
	pid := types.PID(pidNum)
	subject := fmt.Sprintf("PID %d", pid)

	client, err := ipc.Dial(ipc.SocketPath())
	if err != nil {
		return fail(os.Stdout, subject, "no active daemon (process not found)",
			fmt.Sprintf("PID %d: no active process", pid), "rnix ps  to see active processes")
	}
	defer client.Close()

	resp, err := client.Suspend(pid)
	if err != nil {
		return fail(os.Stdout, subject, err.Error(),
			fmt.Sprintf("suspend PID %d failed: %v", pid, err), "rnix ps  to see process states")
	}
	return succeed(os.Stdout, resp,
		fmt.Sprintf("Process %d suspended (checkpoint at step %d)", resp.PID, resp.CheckpointStep))
}
