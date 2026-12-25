package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/rnixai/rnix/internal/ui"
	"github.com/rnixai/rnix/ipc"
	"github.com/spf13/cobra"
)

var intentCmd = &cobra.Command{
	Use:   "intent",
	Short: "Manage declarative intents",
	Long:  "Commands for managing declarative intent trees: status, list, resume.",
}

var intentStatusCmd = &cobra.Command{
	Use:   "status [intent-id]",
	Short: "Show intent tree status",
	Long:  "Display the current state of an intent tree: overall progress, per-node completion, and active agents.",
	Example: `  rnix intent status                # Show all active intents
  rnix intent status intent-1       # Show specific intent
  rnix intent status --json         # JSON output`,
	Args: cobra.MaximumNArgs(1),
	RunE: runIntentStatus,
}

var intentListCmd = &cobra.Command{
	Use:   "list",
	Short: "List all intents",
	Long:  "Display a table of all intents (active + completed).",
	Example: `  rnix intent list
  rnix intent list --json`,
	RunE: runIntentList,
}

var intentResumeCmd = &cobra.Command{
	Use:   "resume <intent-id>",
	Short: "Continue an interrupted intent",
	Long: "Resume the process that asked for the intent, so that it goes on with it. " +
		"Finished sub-tasks are not run again.",
	Example: `  rnix intent resume intent-1`,
	Args:    cobra.ExactArgs(1),
	RunE:    runIntentResume,
}

func init() {
	intentCmd.AddCommand(intentResumeCmd)
	intentCmd.AddCommand(intentStatusCmd)
	intentCmd.AddCommand(intentListCmd)
}

func runIntentStatus(cmd *cobra.Command, args []string) error {
	mode := resolveOutputMode()
	r := ui.NewRenderer(os.Stdout, mode)

	client, err := ipc.EnsureDaemon()
	if err != nil {
		return fmt.Errorf("intent status: cannot connect to daemon: %w", err)
	}
	defer client.Close()

	intentID := ""
	if len(args) > 0 {
		intentID = args[0]
	}

	resp, err := client.IntentStatus(intentID)
	if err != nil {
		return fmt.Errorf("intent status: %w", err)
	}

	if mode == ui.ModeJSON {
		data, _ := json.Marshal(resp)
		fmt.Fprintln(os.Stdout, string(data))
		return nil
	}

	if len(resp.Intents) == 0 {
		fmt.Fprintln(os.Stdout, "No active intents.")
		return nil
	}

	for _, tree := range resp.Intents {
		if intentID != "" {
			// Show detailed view for specific intent
			ui.RenderIntentStatusDetail(r, tree, mode)
		} else {
			ui.RenderIntentTree(r, tree, mode)
		}
		if len(tree.Drifts) > 0 {
			ui.RenderDriftList(r, tree.Drifts, mode)
		}
		fmt.Fprintln(os.Stdout)
	}

	return nil
}

func runIntentResume(cmd *cobra.Command, args []string) error {
	id := args[0]
	renderer := ui.NewRenderer(os.Stdout, resolveOutputMode())
	fail := func(reason, hint string) error {
		ui.RenderError(renderer, id, reason, fmt.Sprintf("intent resume %s failed: %s", id, reason), hint)
		exitCode = 1
		return nil
	}

	client, err := ipc.EnsureDaemon()
	if err != nil {
		return fmt.Errorf("intent resume: cannot connect to daemon: %w", err)
	}
	defer client.Close()

	resp, err := client.IntentStatus(id)
	if err != nil {
		return fail(err.Error(), "rnix intent list  to see all intents")
	}
	if len(resp.Intents) == 0 {
		return fail("not found", "rnix intent list  to see all intents")
	}
	tree := resp.Intents[0]
	if tree.State != "interrupted" {
		return fail(fmt.Sprintf("it is %s, not interrupted", tree.State), fmt.Sprintf("rnix intent status %s  to see its sub-tasks", id))
	}
	if tree.OwnerUUID == "" {
		return fail("it was not started by a process that could be resumed", "rnix apply  to start it again")
	}

	req := ipc.ResumeRequest{UUID: tree.OwnerUUID, RnixEnv: os.Getenv("RNIX_ENV")}
	owner, err := client.GetProcDetail(0, tree.OwnerUUID)
	if err != nil {
		return fail(fmt.Sprintf("the data of process %s, which started it, is gone", tree.OwnerUUID), "rnix apply  to start it again")
	}
	switch owner.State {
	case "running", "created":
		return fail(fmt.Sprintf("process %s, which started it, is running", tree.OwnerUUID), "rnix ps  to see running processes")
	case "suspended": // goes on where it stopped
	default:
		// A process that ended decides anew what to do.
		req.NewInput = fmt.Sprintf("The execution of %s was interrupted. Continue it now: call IntentExecute with intent_id %q, then report the outcome.", id, id)
	}
	resumed, err := client.ResumeWithRequest(req)
	if err != nil {
		return fail(err.Error(), "rnix ps --uuid  to see process states")
	}
	fmt.Fprintf(os.Stdout, "Intent %s: resumed by PID %d (UUID %s)\n", id, resumed.PID, resumed.UUID)
	if resumed.Warning != "" {
		fmt.Fprintf(os.Stderr, "warning: %s\n", resumed.Warning)
	}
	return nil
}

func runIntentList(cmd *cobra.Command, args []string) error {
	mode := resolveOutputMode()
	r := ui.NewRenderer(os.Stdout, mode)

	client, err := ipc.EnsureDaemon()
	if err != nil {
		return fmt.Errorf("intent list: cannot connect to daemon: %w", err)
	}
	defer client.Close()

	resp, err := client.IntentList()
	if err != nil {
		return fmt.Errorf("intent list: %w", err)
	}

	if mode == ui.ModeJSON {
		data, _ := json.Marshal(resp)
		fmt.Fprintln(os.Stdout, string(data))
		return nil
	}

	ui.RenderIntentList(r, resp.Intents, mode)

	return nil
}
