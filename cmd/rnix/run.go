package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/internal/ui"
	"github.com/rnixai/rnix/ipc"
	agentshell "github.com/rnixai/rnix/shell"
	"github.com/spf13/cobra"
)

var runCmd = &cobra.Command{
	Use:   "run <script.ash> [args...]",
	Short: "Execute an AgentShell script file",
	Long:  "Read and execute an AgentShell script file.\n\nPut options meant for the script after --, so that rnix does not read them itself.\n\nSupports shebang (#!/usr/bin/env -S rnix run) for direct execution.",
	Example: `  rnix run deploy.ash
  rnix run deploy.ash staging
  rnix run deploy.ash -- --env staging
  ./deploy.ash  (with shebang and chmod +x)`,
	Args: cobra.MinimumNArgs(1),
	RunE: runRunCmd,
}

func init() {
	rootCmd.AddCommand(runCmd)
}

func runRunCmd(cmd *cobra.Command, args []string) error {
	scriptPath := args[0]

	data, err := os.ReadFile(scriptPath)
	if err != nil {
		mode := resolveOutputMode()
		renderer := ui.NewRenderer(os.Stdout, mode)
		ui.InitStyles(renderer.Profile)
		outputError(renderer, mode, "shell/script",
			fmt.Sprintf("cannot read %q: %v", scriptPath, err),
			"script file read failed", "check that the file path is correct")
		exitCode = 1
		return nil
	}

	content := agentshell.StripShebang(string(data))

	absPath, err := filepath.Abs(scriptPath)
	if err != nil {
		absPath = scriptPath
	}
	scriptDir := filepath.Dir(absPath)

	env := agentshell.NewEnvironmentFromOS().All()
	env["RNIX_SCRIPT_FILE"] = absPath
	env["RNIX_SCRIPT_DIR"] = scriptDir

	scriptArgs := args[1:]
	if len(scriptArgs) > 0 {
		env["RNIX_ARGS"] = strings.Join(scriptArgs, " ")
		for i, a := range scriptArgs {
			env[fmt.Sprintf("RNIX_ARG_%d", i)] = a
		}
	}

	mode := resolveOutputMode()
	renderer := ui.NewRenderer(os.Stdout, mode)
	ui.InitStyles(renderer.Profile)
	progress := ui.NewProgressReporter(renderer)

	start := time.Now()

	client, err := ipc.EnsureDaemon()
	if err != nil {
		outputError(renderer, mode, "daemon", err.Error(), "daemon failed to start", "check that rnix is installed correctly")
		exitCode = 1
		return nil
	}
	defer client.Close()

	// Discover project directory
	projectDir := spawnDir()

	req := ipc.ExecScriptRequest{
		Script:     content,
		Env:        env,
		ScriptDir:  scriptDir,
		ProjectDir: projectDir,
		RnixEnv:    os.Getenv("RNIX_ENV"),
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	var (
		interrupted atomic.Bool
		scriptPID   types.PID // set by the event callback, read after the stream ended
		scriptUUID  string
	)
	scriptDone := make(chan struct{})
	go func() {
		select {
		case <-sigCh:
			interrupted.Store(true)
			progress.KernelMessage("script interrupted (SIGINT)")
			client.Close()
			select {
			case <-sigCh:
				forceExitFunc(130)
			case <-time.After(2 * time.Second):
			}
		case <-scriptDone:
		}
	}()

	scriptResp, scriptErr := client.ExecScriptAndWatch(req, func(ev ipc.StreamEvent) {
		if ev.Type != ipc.StreamProgress {
			return
		}
		var pp ipc.ProgressPayload
		if err := json.Unmarshal(ev.Payload, &pp); err != nil {
			return
		}
		if pp.Event == "script_start" {
			scriptPID, scriptUUID = pp.PID, pp.UUID
		}
		if pp.Event == "script_step" {
			if pp.Total > 0 {
				if pp.Intent != "" {
					progress.KernelMessage("script step %d/%d: %s", pp.Step, pp.Total, pp.Intent)
				} else {
					progress.KernelMessage("script step %d/%d...", pp.Step, pp.Total)
				}
			} else {
				if pp.Intent != "" {
					progress.KernelMessage("script step %d: %s", pp.Step, pp.Intent)
				} else {
					progress.KernelMessage("script step %d...", pp.Step)
				}
			}
		}
	})
	close(scriptDone)

	if interrupted.Load() && scriptResp == nil && scriptUUID != "" {
		progress.KernelMessage("script paused; continue it with: rnix resume %s, or end it with: rnix kill %d", scriptUUID, scriptPID)
		exitCode = 130
		return nil
	}

	if scriptErr != nil {
		outputError(renderer, mode, "shell/script", scriptErr.Error(), "script execution failed", "check script syntax or retry")
		exitCode = 1
		return nil
	}

	elapsed := time.Since(start)

	if scriptResp == nil {
		outputError(renderer, mode, "shell/script", "no script result", "script returned empty result", "check script content")
		exitCode = 1
		return nil
	}

	if scriptResp.LastExitCode == 0 {
		outputSuccess(renderer, mode, 0, scriptResp.LastResult, scriptResp.TotalTokens, elapsed, "", "", "")
	} else {
		outputError(renderer, mode, "shell/script",
			fmt.Sprintf("script failed (exit %d)", scriptResp.LastExitCode),
			"script execution interrupted", "check spawn commands in script")
		ui.RenderSummary(renderer, 0, scriptResp.LastExitCode, scriptResp.TotalTokens, elapsed, "", "", "")
		exitCode = 1
	}

	return nil
}
