package debug

import (
	"strings"
	"testing"

	"github.com/rnixai/rnix/internal/types"
)

func reasonStep(step int, action string) RecordEvent {
	return RecordEvent{PID: 42, Type: RecordSyscall, Syscall: &SyscallEventData{
		Syscall: "ReasonStep", Args: map[string]any{"step": step, "action": action},
	}}
}

func forkTestSession(t *testing.T, uuid string) *ReplaySession {
	t.Helper()
	rec, err := NewRecorder(t.TempDir(), types.PID(42), uuid, "the task")
	if err != nil {
		t.Fatal(err)
	}
	syscall := func(name string) RecordEvent {
		return RecordEvent{PID: 42, Type: RecordSyscall, Syscall: &SyscallEventData{Syscall: name}}
	}
	for _, ev := range []RecordEvent{
		syscall("Spawn"),                  // 1
		reasonStep(1, "transient_retry"),  // 2
		reasonStep(1, "native_tool_call"), // 3
		syscall("Write"),                  // 4
		reasonStep(2, "spawn_error"),      // 5
		reasonStep(3, "paused"),           // 6
		reasonStep(3, "native_tool_call"), // 7
	} {
		if err := rec.WriteEvent(ev); err != nil {
			t.Fatal(err)
		}
	}
	if err := rec.Stop(); err != nil {
		t.Fatal(err)
	}
	reader, err := NewRecordReader(rec.dir)
	if err != nil {
		t.Fatal(err)
	}
	return NewReplaySession(reader)
}

func TestReplaySession_Fork(t *testing.T) {
	s := forkTestSession(t, "some-uuid")
	if _, err := s.Fork(); err == nil {
		t.Error("fork before the first event succeeded")
	}
	for seq, want := range map[uint64]int{1: 0, 2: 0, 3: 1, 4: 1, 5: 1, 6: 2, 7: 3} {
		if _, err := s.Goto(seq); err != nil {
			t.Fatal(err)
		}
		point, err := s.Fork()
		if want == 0 {
			if err == nil {
				t.Errorf("event %d: fork at %+v, want an error", seq, point)
			}
			continue
		}
		if err != nil {
			t.Errorf("event %d: %v", seq, err)
			continue
		}
		if *point != (ForkPoint{UUID: "some-uuid", PID: 42, Intent: "the task", SeqNum: seq, Step: want}) {
			t.Errorf("event %d: %+v, want step %d", seq, *point, want)
		}
		if current, _ := s.Position(); uint64(current)+1 != seq {
			t.Errorf("event %d: the fork moved the cursor to %d", seq, current)
		}
	}
}

func TestReplaySession_Fork_RecordingWithoutUUID(t *testing.T) {
	s := forkTestSession(t, "")
	if _, err := s.Goto(7); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Fork(); err == nil || !strings.Contains(err.Error(), "resume --fork") {
		t.Errorf("err = %v, want the resume command", err)
	}
}
