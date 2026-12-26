package main

import (
	"fmt"
	"os"
	"slices"
	"strconv"

	"github.com/rnixai/rnix/ipc"
	"github.com/rnixai/rnix/vfs"
	"github.com/spf13/cobra"
)

var resumeCmd = &cobra.Command{
	Use:   "resume [--fork] <pid|uuid>",
	Short: "Resume a suspended or exited agent process",
	Long:  "Continue a suspended or finished process from its saved state. Use --fork to create a new process with a new UUID that tracks its origin.",
	Args:  cobra.ExactArgs(1),
	RunE:  runResume,
}

var resumeFork bool
var resumeFromStep int
var resumeNewInput string

func init() {
	resumeCmd.Flags().BoolVar(&resumeFork, "fork", false, "Fork: create new UUID process instead of inheriting original UUID")
	// Story 42.3 stub — flag exposed; dev-story wires it through to ResumeWithOptsV2
	// once IPC handler propagates FromStep into ResumeOpts.
	resumeCmd.Flags().IntVar(&resumeFromStep, "from-step", 0,
		"Continue from this step instead of the last one (use with --fork; 0 = last step)")
	// apex 10-11 B-route continuation: carry the user's newest input into the
	// resumed conversation as the next user turn.
	resumeCmd.Flags().StringVar(&resumeNewInput, "new-input", "",
		"Append this user message after the historical context is restored, before reasoning continues")
}

func runResume(cmd *cobra.Command, args []string) error {
	client, err := ipc.Dial(ipc.SocketPath())
	if err != nil {
		return fail(os.Stdout, "resume", "no active daemon",
			"resume failed: no active daemon", "rnix daemon start  to start it")
	}
	defer client.Close()

	arg := args[0]

	// Determine if argument is PID (all digits) or UUID
	var uuid string
	if pid, parseErr := strconv.ParseUint(arg, 10, 64); parseErr == nil {
		// Argument looks like a PID — resolve to UUID
		if pid == 0 {
			return fail(os.Stdout, "PID 0", "reserved for init",
				"resume PID 0 failed: PID 0 is reserved for init and cannot be resumed",
				"rnix ps  to see active processes")
		}
		procs, listErr := client.ListAllProcs()
		if listErr != nil {
			return fail(os.Stdout, "PID "+arg, fmt.Sprintf("failed to list processes: %v", listErr),
				fmt.Sprintf("resume PID %s failed", arg), "rnix ps  to see active processes")
		}
		i := slices.IndexFunc(procs, func(p vfs.ProcInfo) bool { return uint64(p.PID) == pid })
		if i < 0 {
			return fail(os.Stdout, "PID "+arg, "process not found",
				fmt.Sprintf("PID %s: no process found with this PID", arg),
				"rnix ps --uuid  to see processes with UUIDs")
		}
		uuid = procs[i].UUID
	} else {
		// Argument is a UUID
		uuid = arg
	}

	// Epic 42 fix: pass ProjectDir + RNIX_ENV so daemon rebuilds ProjectConfig
	// (project .env / providers.yaml / LLMFileOpener). Without this, resumed
	// processes fall back to the global VFS driver and lose project-level API
	// keys (Dashboard `r` 401 root cause).
	projectDir := spawnDir()
	rnixEnv := os.Getenv("RNIX_ENV")

	resp, err := client.ResumeWithRequest(ipc.ResumeRequest{
		UUID:       uuid,
		Fork:       resumeFork,
		FromStep:   resumeFromStep,
		ProjectDir: projectDir,
		RnixEnv:    rnixEnv,
		NewInput:   resumeNewInput,
	})
	if err != nil {
		return fail(os.Stdout, "UUID "+uuid, err.Error(),
			fmt.Sprintf("resume UUID %s failed: %v", uuid, err), "rnix ps --uuid  to see process states")
	}

	modeLabel := "resumed"
	if resumeFork {
		modeLabel = "forked"
	}
	if resp.Warning != "" {
		fmt.Fprintf(os.Stderr, "warning: %s\n", resp.Warning)
	}
	return succeed(os.Stdout, resp, fmt.Sprintf("Process %s: PID %d (UUID %s), continuing from step %d",
		modeLabel, resp.PID, resp.UUID, resp.ResumedFromStep))
}
