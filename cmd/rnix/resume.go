package main

import (
	"fmt"
	"os"
	"strconv"

	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/internal/ui"
	"github.com/rnixai/rnix/ipc"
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
	mode := resolveOutputMode()
	renderer := ui.NewRenderer(os.Stdout, mode)
	ui.InitStyles(renderer.Profile)

	client, err := ipc.Dial(ipc.SocketPath())
	if err != nil {
		ui.RenderError(renderer,
			"resume",
			"no active daemon",
			"resume failed: no active daemon",
			"rnix daemon status  to check daemon")
		exitCode = 1
		return nil
	}
	defer client.Close()

	arg := args[0]

	// Determine if argument is PID (all digits) or UUID
	var uuid string
	if _, parseErr := strconv.ParseUint(arg, 10, 64); parseErr == nil {
		// Argument looks like a PID — resolve to UUID
		pid, _ := strconv.ParseUint(arg, 10, 64)
		if pid == 0 {
			ui.RenderError(renderer,
				"PID 0",
				"reserved for init",
				"resume PID 0 failed: PID 0 is reserved for init and cannot be resumed",
				"rnix ps  to see active processes")
			exitCode = 1
			return nil
		}
		procs, listErr := client.ListAllProcs()
		if listErr != nil {
			ui.RenderError(renderer,
				fmt.Sprintf("PID %s", arg),
				"failed to list processes",
				fmt.Sprintf("resume PID %s failed: %v", arg, listErr),
				"rnix ps  to see active processes")
			exitCode = 1
			return nil
		}
		found := false
		for _, p := range procs {
			if uint64(p.PID) == pid {
				uuid = p.UUID
				found = true
				break
			}
		}
		if !found {
			ui.RenderError(renderer,
				fmt.Sprintf("PID %s", arg),
				"process not found",
				fmt.Sprintf("PID %s: no process found with this PID", arg),
				"rnix ps --uuid  to see processes with UUIDs")
			exitCode = 1
			return nil
		}
	} else {
		// Argument is a UUID
		uuid = arg
	}

	// Epic 42 fix: pass ProjectDir + RNIX_ENV so daemon rebuilds ProjectConfig
	// (project .env / providers.yaml / LLMFileOpener). Without this, resumed
	// processes fall back to the global VFS driver and lose project-level API
	// keys (Dashboard `r` 401 root cause).
	cwd, _ := os.Getwd()
	projectDir, _ := config.ProjectDir(cwd)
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
		ui.RenderError(renderer,
			fmt.Sprintf("UUID %s", uuid),
			err.Error(),
			fmt.Sprintf("resume UUID %s failed: %v", uuid, err),
			"rnix ps --uuid  to see process states")
		exitCode = 1
		return nil
	}

	modeLabel := "resumed"
	if resumeFork {
		modeLabel = "forked"
	}
	fmt.Fprintf(os.Stdout, "Process %s: PID %d (UUID %s), continuing from step %d\n",
		modeLabel, resp.PID, resp.UUID, resp.ResumedFromStep)
	if resp.Warning != "" {
		fmt.Fprintf(os.Stderr, "warning: %s\n", resp.Warning)
	}
	return nil
}
