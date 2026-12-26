package debug

import (
	"fmt"

	"github.com/rnixai/rnix/internal/types"
)

// ForkPoint is where a fork leaves a recorded run: after Step of the process UUID.
type ForkPoint struct {
	UUID   string    `json:"uuid"`
	PID    types.PID `json:"pid"`
	Intent string    `json:"intent"`
	SeqNum uint64    `json:"seq_num"`
	Step   int       `json:"step"`
}

// finishingActions are the ReasonStep actions that end a step and let the
// process go on to the next one.
var finishingActions = map[string]bool{
	"native_tool_call": true,
	"text":             true,
	"complete":         true,
	"spawn":            true,
	"replan":           true,
	"specialize":       true,
	"discover_skill":   true,
	"plan":             true,
	"plan_as_text":     true,
}

// Fork returns the fork point at the cursor: the last step that had finished by
// then. The cursor does not move.
func (s *ReplaySession) Fork() (*ForkPoint, error) {
	if s.cursor < 0 {
		return nil, fmt.Errorf("replay: no current event (not started)")
	}
	meta := s.reader.Metadata()
	if meta.UUID == "" {
		return nil, fmt.Errorf("replay: this recording was made by an older version and does not name its process; use 'rnix resume --fork <uuid> --from-step <n>'")
	}

	events := s.reader.Events()[:s.cursor+1]
	step := 0
	for _, ev := range events {
		if ev.Syscall == nil || ev.Syscall.Syscall != "ReasonStep" {
			continue
		}
		n, _ := ev.Syscall.Args["step"].(float64)
		action, _ := ev.Syscall.Args["action"].(string)
		if !finishingActions[action] {
			n-- // step n was still going on, or failed
		}
		step = max(step, int(n))
	}
	if step == 0 {
		return nil, fmt.Errorf("replay: no recorded step has finished at this event, move further ahead")
	}
	return &ForkPoint{
		UUID:   meta.UUID,
		PID:    meta.PID,
		Intent: meta.Intent,
		SeqNum: events[s.cursor].SeqNum,
		Step:   step,
	}, nil
}
