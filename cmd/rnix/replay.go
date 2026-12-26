package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/rnixai/rnix/debug"
	"github.com/rnixai/rnix/internal/jsonl"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/ipc"
	"github.com/rnixai/rnix/kernel"
	"github.com/spf13/cobra"
)

var replayCmd = &cobra.Command{
	Use:   "replay <record-id>",
	Short: "Replay a recorded execution trace",
	Long: `Load a recorded execution trace and enter an interactive replay session.

Navigate through recorded events with next/prev/goto commands.
The replay reads local recording files and does not require a running daemon.`,
	Example: `  rnix replay 42-1709856000              Replay recording
  rnix replay 42-1709856000 --json       JSON output mode`,
	Args: cobra.ExactArgs(1),
	RunE: runReplay,
}

func init() {
	replayCmd.Flags().Bool("json", false, "Output events in JSON format")
	rootCmd.AddCommand(replayCmd)
}

func runReplay(cmd *cobra.Command, args []string) error {
	recordID := args[0]
	w := cmd.OutOrStdout()
	jsonMode, _ := cmd.Flags().GetBool("json")

	// Find the recording directory locally
	// Replay is a local file operation and does not require a running daemon
	mgr := debug.NewRecordManager(findRecordBaseDir())
	recordDir, findErr := mgr.FindRecord(recordID)
	if findErr != nil {
		// Try UUID prefix match against step sessions
		stepsPath := findStepsByUUIDPrefix(recordID)
		if stepsPath != "" {
			return runStepReplay(w, recordID, stepsPath, jsonMode)
		}
		if jsonMode {
			resp := JSONResponse{OK: false, Error: map[string]string{"message": fmt.Sprintf("recording %q not found", recordID)}}
			data, _ := json.Marshal(resp)
			fmt.Fprintln(w, string(data))
		} else {
			fmt.Fprintf(w, "[replay] error: recording %q not found\n", recordID)
		}
		exitCode = 1
		return nil
	}

	// Load the recording
	reader, err := debug.NewRecordReader(recordDir)
	if err != nil {
		if jsonMode {
			resp := JSONResponse{OK: false, Error: map[string]string{"message": err.Error()}}
			data, _ := json.Marshal(resp)
			fmt.Fprintln(w, string(data))
		} else {
			fmt.Fprintf(w, "[replay] error: %v\n", err)
		}
		exitCode = 1
		return nil
	}

	meta := reader.Metadata()
	session := debug.NewReplaySession(reader)

	if !jsonMode {
		fmt.Fprintf(w, "[replay] Loading record %s...\n", recordID)
		fmt.Fprintf(w, "[replay] PID: %d | Intent: %q | Events: %d | Status: %s\n",
			meta.PID, meta.Intent, reader.EventCount(), meta.Status)
		if !meta.EndTime.IsZero() && !meta.StartTime.IsZero() {
			duration := meta.EndTime.Sub(meta.StartTime)
			fmt.Fprintf(w, "[replay] Duration: %.0fs\n", duration.Seconds())
		}
		fmt.Fprintf(w, "[replay] Type 'help' for commands, 'quit' to exit\n\n")
	}

	// Interactive command loop
	scanner := bufio.NewScanner(os.Stdin)
	if !jsonMode {
		fmt.Fprint(w, "replay> ")
	}

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		parts := strings.Fields(line)
		if len(parts) == 0 {
			if !jsonMode {
				fmt.Fprint(w, "replay> ")
			}
			continue
		}

		switch parts[0] {
		case "next", "n":
			ev, navErr := session.Next()
			if navErr != nil {
				if jsonMode {
					resp := JSONResponse{OK: false, Error: map[string]string{"message": navErr.Error()}}
					data, _ := json.Marshal(resp)
					fmt.Fprintln(w, string(data))
				} else {
					fmt.Fprintf(w, "[replay] %v\n", navErr)
				}
			} else {
				printReplayEvent(w, ev, session, jsonMode)
			}

		case "prev", "p":
			ev, navErr := session.Prev()
			if navErr != nil {
				if jsonMode {
					resp := JSONResponse{OK: false, Error: map[string]string{"message": navErr.Error()}}
					data, _ := json.Marshal(resp)
					fmt.Fprintln(w, string(data))
				} else {
					fmt.Fprintf(w, "[replay] %v\n", navErr)
				}
			} else {
				printReplayEvent(w, ev, session, jsonMode)
			}

		case "goto":
			if len(parts) < 2 {
				if !jsonMode {
					fmt.Fprintln(w, "[replay] usage: goto <seq_num>")
				}
			} else {
				seqNum, parseErr := strconv.ParseUint(parts[1], 10, 64)
				if parseErr != nil {
					if !jsonMode {
						fmt.Fprintf(w, "[replay] invalid seq_num: %s\n", parts[1])
					}
				} else {
					ev, navErr := session.Goto(seqNum)
					if navErr != nil {
						if jsonMode {
							resp := JSONResponse{OK: false, Error: map[string]string{"message": navErr.Error()}}
							data, _ := json.Marshal(resp)
							fmt.Fprintln(w, string(data))
						} else {
							fmt.Fprintf(w, "[replay] %v\n", navErr)
						}
					} else {
						printReplayEvent(w, ev, session, jsonMode)
					}
				}
			}

		case "list", "l":
			items := session.List(5)
			if jsonMode {
				data, _ := json.Marshal(items)
				fmt.Fprintln(w, string(data))
			} else {
				if len(items) == 0 {
					fmt.Fprintln(w, "[replay] no events to display (use 'next' to start)")
				} else {
					fmt.Fprintln(w, debug.FormatReplayList(items))
				}
			}

		case "info", "i":
			if jsonMode {
				data, _ := json.Marshal(meta)
				fmt.Fprintln(w, string(data))
			} else {
				current, total := session.Position()
				summary := debug.FormatReplaySummary(meta, reader.EventCount())
				if current >= 0 {
					summary += fmt.Sprintf("\nPosition:   %d/%d", current+1, total)
				}
				fmt.Fprintln(w, summary)
			}

		case "help", "h":
			printReplayHelp(w)

		case "diff":
			if len(parts) < 2 {
				if jsonMode {
					resp := JSONResponse{OK: false, Error: map[string]string{"message": "usage: diff <seq1> <seq2> or diff <seq>"}}
					data, _ := json.Marshal(resp)
					fmt.Fprintln(w, string(data))
				} else {
					fmt.Fprintln(w, "[replay] usage: diff <seq1> <seq2> or diff <seq>")
				}
			} else if len(parts) == 2 {
				// diff <seq> — diff from cursor
				seq, parseErr := strconv.ParseUint(parts[1], 10, 64)
				if parseErr != nil {
					if jsonMode {
						resp := JSONResponse{OK: false, Error: map[string]string{"message": fmt.Sprintf("invalid seq_num: %s", parts[1])}}
						data, _ := json.Marshal(resp)
						fmt.Fprintln(w, string(data))
					} else {
						fmt.Fprintf(w, "[replay] invalid seq_num: %s\n", parts[1])
					}
				} else {
					d, diffErr := session.DiffFromCursor(seq)
					if diffErr != nil {
						if jsonMode {
							resp := JSONResponse{OK: false, Error: map[string]string{"message": diffErr.Error()}}
							data, _ := json.Marshal(resp)
							fmt.Fprintln(w, string(data))
						} else {
							fmt.Fprintf(w, "[replay] %v\n", diffErr)
						}
					} else {
						printDiffResult(w, d, jsonMode)
					}
				}
			} else {
				// diff <seq1> <seq2>
				seq1, parseErr1 := strconv.ParseUint(parts[1], 10, 64)
				seq2, parseErr2 := strconv.ParseUint(parts[2], 10, 64)
				if parseErr1 != nil || parseErr2 != nil {
					if jsonMode {
						resp := JSONResponse{OK: false, Error: map[string]string{"message": "usage: diff <seq1> <seq2>"}}
						data, _ := json.Marshal(resp)
						fmt.Fprintln(w, string(data))
					} else {
						fmt.Fprintln(w, "[replay] usage: diff <seq1> <seq2>")
					}
				} else {
					d, diffErr := session.Diff(seq1, seq2)
					if diffErr != nil {
						if jsonMode {
							resp := JSONResponse{OK: false, Error: map[string]string{"message": diffErr.Error()}}
							data, _ := json.Marshal(resp)
							fmt.Fprintln(w, string(data))
						} else {
							fmt.Fprintf(w, "[replay] %v\n", diffErr)
						}
					} else {
						printDiffResult(w, d, jsonMode)
					}
				}
			}

		case "fork":
			point, forkErr := session.Fork()
			if forkErr != nil {
				if jsonMode {
					resp := JSONResponse{OK: false, Error: map[string]string{"message": forkErr.Error()}}
					data, _ := json.Marshal(resp)
					fmt.Fprintln(w, string(data))
				} else {
					fmt.Fprintf(w, "[fork] error: %v\n", forkErr)
				}
			} else {
				runForkSubMode(w, scanner, point, jsonMode)
			}

		case "quit", "q":
			if !jsonMode {
				fmt.Fprintln(w, "[replay] session ended.")
			}
			return nil

		default:
			if !jsonMode {
				fmt.Fprintf(w, "[replay] unknown command: %s (type 'help' for commands)\n", line)
			}
		}

		if !jsonMode {
			fmt.Fprint(w, "replay> ")
		}
	}

	if err := scanner.Err(); err != nil {
		fmt.Fprintf(w, "[replay] input error: %v\n", err)
	}

	if !jsonMode {
		fmt.Fprintln(w, "\n[replay] session ended.")
	}

	return nil
}

func printReplayEvent(w io.Writer, ev *debug.RecordEvent, session *debug.ReplaySession, jsonMode bool) {
	if jsonMode {
		data, _ := json.Marshal(ev)
		fmt.Fprintln(w, string(data))
		return
	}
	fmt.Fprintln(w, debug.FormatReplayEvent(ev, flagVerbose))
	current, total := session.Position()
	fmt.Fprintf(w, "[%d/%d]\n", current+1, total)
}

func printReplayHelp(w io.Writer) {
	fmt.Fprintln(w, "  next / n            - Forward one event")
	fmt.Fprintln(w, "  prev / p            - Backward one event")
	fmt.Fprintln(w, "  goto <seq_num>      - Jump to event by sequence number")
	fmt.Fprintln(w, "  list / l            - Show events around current position")
	fmt.Fprintln(w, "  diff <seq1> <seq2>  - Compare context at two time points")
	fmt.Fprintln(w, "  diff <seq>          - Compare context at cursor vs time point")
	fmt.Fprintln(w, "  fork                - Fork from current position (use continue/go to execute)")
	fmt.Fprintln(w, "  info / i            - Show recording summary")
	fmt.Fprintln(w, "  help / h            - Show this help")
	fmt.Fprintln(w, "  quit / q            - Exit replay")
}

func printDiffResult(w io.Writer, d *debug.ContextDiff, jsonMode bool) {
	if jsonMode {
		data, err := debug.FormatContextDiffJSON(d)
		if err != nil {
			resp := JSONResponse{OK: false, Error: map[string]string{"message": err.Error()}}
			errData, _ := json.Marshal(resp)
			fmt.Fprintln(w, string(errData))
			return
		}
		fmt.Fprintln(w, string(data))
		return
	}
	fmt.Fprint(w, debug.FormatContextDiff(d))
}

func findRecordBaseDir() string {
	return dataSubdir("records")
}

func printForkHelp(w io.Writer) {
	fmt.Fprintln(w, "[fork] Available commands:")
	fmt.Fprintln(w, "[fork]   append <msg>  - Add a user message for the new process")
	fmt.Fprintln(w, "[fork]   show          - Show what will be forked")
	fmt.Fprintln(w, "[fork]   continue / go - Start the new process (requires daemon)")
	fmt.Fprintln(w, "[fork]   cancel        - Cancel and return to replay")
}

// runForkSubMode asks what to do with a fork point. 'continue' starts a new
// process there, the same way as 'rnix resume --fork --from-step'.
func runForkSubMode(w io.Writer, scanner *bufio.Scanner, point *debug.ForkPoint, jsonMode bool) {
	var input []string
	say := func(format string, args ...any) {
		if !jsonMode {
			fmt.Fprintf(w, "[fork] "+format+"\n", args...)
		}
	}
	show := func() {
		if jsonMode {
			data, _ := json.Marshal(struct {
				*debug.ForkPoint
				NewInput string `json:"new_input,omitempty"`
			}{point, strings.Join(input, "\n")})
			fmt.Fprintln(w, string(data))
			return
		}
		say("Original: PID %d (UUID %s)", point.PID, point.UUID)
		say("Intent: %q", point.Intent)
		say("Continues after step %d", point.Step)
		for _, msg := range input {
			say("New message: %s", msg)
		}
	}
	if !jsonMode {
		show()
		printForkHelp(w)
		fmt.Fprint(w, "fork> ")
	}

	for scanner.Scan() {
		command, rest, _ := strings.Cut(strings.TrimSpace(scanner.Text()), " ")
		rest = strings.TrimSpace(rest)
		switch command {
		case "":
		case "append":
			if rest == "" {
				say("usage: append <msg>")
				break
			}
			input = append(input, rest)
			say("Message added: %s", rest)
		case "show":
			show()
		case "continue", "go":
			startFork(w, point, strings.Join(input, "\n"), jsonMode)
			return
		case "cancel":
			say("Fork cancelled. Returning to replay mode.")
			return
		case "help", "h":
			printForkHelp(w)
		default:
			say("unknown command: %s (type 'help' for commands)", command)
		}
		if !jsonMode {
			fmt.Fprint(w, "fork> ")
		}
	}
}

// startFork starts a new process at a fork point.
func startFork(w io.Writer, point *debug.ForkPoint, input string, jsonMode bool) {
	resp, err := func() (*ipc.ResumeResponse, error) {
		client, err := ipc.Dial(ipc.SocketPath())
		if err != nil {
			return nil, fmt.Errorf("daemon not running, start it with 'rnix daemon start': %w", err)
		}
		defer client.Close()
		return client.ResumeWithRequest(ipc.ResumeRequest{
			UUID:       point.UUID,
			Fork:       true,
			FromStep:   point.Step,
			ProjectDir: spawnDir(),
			RnixEnv:    os.Getenv("RNIX_ENV"),
			NewInput:   input,
		})
	}()
	switch {
	case jsonMode && err != nil:
		data, _ := json.Marshal(JSONResponse{OK: false, Error: map[string]string{"message": err.Error()}})
		fmt.Fprintln(w, string(data))
	case jsonMode:
		data, _ := json.Marshal(resp)
		fmt.Fprintln(w, string(data))
	case err != nil:
		fmt.Fprintf(w, "[fork] error: %v\n", err)
	default:
		if resp.Warning != "" {
			fmt.Fprintf(w, "[fork] warning: %s\n", resp.Warning)
		}
		fmt.Fprintf(w, "[fork] New process: PID %d (UUID %s), continuing from step %d\n", resp.PID, resp.UUID, resp.ResumedFromStep)
		fmt.Fprintf(w, "[fork] Use 'rnix ps' to check status, 'rnix strace %d' to trace.\n", resp.PID)
	}
}

func findStepsByUUIDPrefix(prefix string) string {
	var match string
	for _, stepsDir := range allStepsDirs() {
		entries, err := os.ReadDir(stepsDir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			if !isUUIDDir(e.Name()) {
				continue
			}
			if strings.HasPrefix(e.Name(), prefix) {
				if match != "" {
					return "" // ambiguous prefix (possibly across projects)
				}
				match = filepath.Join(stepsDir, e.Name(), "steps.jsonl")
			}
		}
	}
	if match == "" {
		return ""
	}
	if !jsonl.Exists(match) {
		return ""
	}
	return match
}

func runStepReplay(w io.Writer, recordID, stepsPath string, jsonMode bool) error {
	records, total, err := kernel.ReadAllSteps(stepsPath, 0)
	if err != nil {
		if jsonMode {
			resp := JSONResponse{OK: false, Error: map[string]string{"message": err.Error()}}
			data, _ := json.Marshal(resp)
			fmt.Fprintln(w, string(data))
		} else {
			fmt.Fprintf(w, "[replay] error reading steps: %v\n", err)
		}
		exitCode = 1
		return nil
	}

	dirName := filepath.Base(filepath.Dir(stepsPath))
	pid := readMetaPID(filepath.Join(filepath.Dir(stepsPath), "process-meta.json"))

	if !jsonMode {
		fmt.Fprintf(w, "[replay] Loading step session %s...\n", dirName)
		if pid > 0 {
			fmt.Fprintf(w, "[replay] PID: %d | Steps: %d\n", pid, total)
		} else {
			fmt.Fprintf(w, "[replay] Steps: %d\n", total)
		}
		fmt.Fprintf(w, "[replay] Type 'next' to step forward, 'quit' to exit\n\n")
	}

	cursor := -1
	scanner := bufio.NewScanner(os.Stdin)
	if !jsonMode {
		fmt.Fprint(w, "step-replay> ")
	}

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		parts := strings.Fields(line)
		if len(parts) == 0 {
			if !jsonMode {
				fmt.Fprint(w, "step-replay> ")
			}
			continue
		}

		switch parts[0] {
		case "next", "n":
			cursor++
			if cursor >= len(records) {
				if jsonMode {
					resp := JSONResponse{OK: false, Error: map[string]string{"message": "no more steps"}}
					data, _ := json.Marshal(resp)
					fmt.Fprintln(w, string(data))
				} else {
					fmt.Fprintln(w, "[replay] end of steps")
				}
				cursor = len(records) - 1
			} else {
				printStepRecord(w, records[cursor], cursor, total, jsonMode)
			}

		case "prev", "p":
			if cursor <= 0 {
				if !jsonMode {
					fmt.Fprintln(w, "[replay] at the beginning")
				}
				cursor = 0
			} else {
				cursor--
				printStepRecord(w, records[cursor], cursor, total, jsonMode)
			}

		case "goto":
			if len(parts) < 2 {
				if !jsonMode {
					fmt.Fprintln(w, "[replay] usage: goto <step_num>")
				}
			} else {
				stepNum, parseErr := strconv.Atoi(parts[1])
				if parseErr != nil {
					if !jsonMode {
						fmt.Fprintf(w, "[replay] invalid step: %s\n", parts[1])
					}
				} else {
					found := false
					for i, r := range records {
						if r.Step == stepNum {
							cursor = i
							printStepRecord(w, records[cursor], cursor, total, jsonMode)
							found = true
							break
						}
					}
					if !found && !jsonMode {
						fmt.Fprintf(w, "[replay] step %d not found\n", stepNum)
					}
				}
			}

		case "list", "l":
			if !jsonMode {
				start := max(cursor-2, 0)
				end := min(start+5, len(records))
				for i := start; i < end; i++ {
					marker := "  "
					if i == cursor {
						marker = "→ "
					}
					fmt.Fprintf(w, "%s#%03d [step %d] %s — %s\n",
						marker, i+1, records[i].Step, records[i].Action, records[i].Summary)
				}
			}

		case "info", "i":
			if !jsonMode {
				fmt.Fprintf(w, "[replay] Session: %s\n", dirName)
				if pid > 0 {
					fmt.Fprintf(w, "[replay] PID: %d\n", pid)
				}
				fmt.Fprintf(w, "[replay] Total steps: %d\n", total)
				if cursor >= 0 {
					fmt.Fprintf(w, "[replay] Position: %d/%d\n", cursor+1, total)
				}
			}

		case "help", "h":
			if !jsonMode {
				fmt.Fprintln(w, "  next / n            - Forward one step")
				fmt.Fprintln(w, "  prev / p            - Backward one step")
				fmt.Fprintln(w, "  goto <step_num>     - Jump to step by number")
				fmt.Fprintln(w, "  list / l            - Show steps around current position")
				fmt.Fprintln(w, "  fork                - Continue after this step in a new process")
				fmt.Fprintln(w, "  info / i            - Show session info")
				fmt.Fprintln(w, "  help / h            - Show this help")
				fmt.Fprintln(w, "  quit / q            - Exit replay")
			}

		case "fork":
			if cursor < 0 || cursor >= len(records) {
				if !jsonMode {
					fmt.Fprintln(w, "[fork] go to a step first, for example with 'next'")
				}
				break
			}
			runForkSubMode(w, scanner, &debug.ForkPoint{UUID: dirName, PID: pid, Step: records[cursor].Step}, jsonMode)

		case "quit", "q":
			if !jsonMode {
				fmt.Fprintln(w, "[replay] session ended.")
			}
			return nil

		default:
			if !jsonMode {
				fmt.Fprintf(w, "[replay] unknown command: %s (type 'help' for commands)\n", line)
			}
		}

		if !jsonMode {
			fmt.Fprint(w, "step-replay> ")
		}
	}
	return nil
}

func printStepRecord(w io.Writer, rec types.StepRecord, idx, total int, jsonMode bool) {
	if jsonMode {
		data, _ := json.Marshal(rec)
		fmt.Fprintln(w, string(data))
		return
	}
	fmt.Fprintf(w, "── Step %d (%s) ──\n", rec.Step, rec.Action)
	fmt.Fprintf(w, "Summary: %s\n", rec.Summary)
	if rec.ToolPath != "" {
		fmt.Fprintf(w, "Tool: %s\n", rec.ToolPath)
	}
	if rec.ToolError != "" {
		fmt.Fprintf(w, "Error: %s\n", rec.ToolError)
	}
	fmt.Fprintf(w, "Tokens: req=%d resp=%d total=%d\n",
		rec.RequestTokens, rec.ResponseTokens, rec.TokenCount)
	if rec.ToolDuration > 0 {
		fmt.Fprintf(w, "Duration: %s\n", rec.ToolDuration)
	}
	fmt.Fprintf(w, "[%d/%d]\n", idx+1, total)
}
