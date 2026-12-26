package ipc

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/rnixai/rnix/internal/jsonl"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/kernel"
	"github.com/rnixai/rnix/vfs"
)

func TestListEventsSince(t *testing.T) {
	srv, sockPath, _ := setupTestServer(t)
	proc := kernel.NewProcess(0, "x", nil)
	_ = proc.Start()
	_, base := kernel.TestSetupDataDir(t, srv.kern)
	kernel.TestSetProjectConfig(proc)
	writeTestEventsUUID(t, base, proc.UUID, []kernel.SyscallEventDisk{{TimestampMs: 1, Syscall: "Open"}, {TimestampMs: 2, Syscall: "Compact"}})
	srv.kern.AddProcess(proc)
	path := filepath.Join(base, "steps", proc.UUID, "events.jsonl")

	client, err := Dial(sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	var next int64
	read := func(syscalls ...string) (names []string) {
		t.Helper()
		events, n, err := client.ListEventsSince(proc.PID, proc.UUID, next, syscalls)
		if err != nil {
			t.Fatal(err)
		}
		next = n
		for _, ev := range events {
			names = append(names, ev.Syscall)
		}
		return names
	}
	expect := func(got []string, want ...string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("events = %v, want %v", got, want)
		}
	}
	appendLog := func(s string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(s); err != nil {
			t.Fatal(err)
		}
	}

	expect(read("Compact"), "Compact")
	if size, _, _ := jsonl.Stat(path); next != size {
		t.Errorf("next = %d, want the end of the file %d", next, size)
	}
	expect(read("Compact"))
	// A line that is still being written is delivered once it is complete.
	appendLog(`{"ts_ms":3,"syscall":"Open"}` + "\n" + `{"ts_ms":4,"sys`)
	expect(read(), "Open")
	expect(read())
	appendLog(`call":"Compact"}` + "\n")
	expect(read("Compact"), "Compact")
	// An offset that is not in the file starts over.
	next = 1 << 40
	expect(read("Compact"), "Compact", "Compact")

	// The other forms of the request are not affected.
	if all, total, err := client.ListEventsPaged(proc.PID, proc.UUID, 1, 2); err != nil || len(all) != 2 || total != 4 {
		t.Errorf("paged: %d of %d events, %v", len(all), total, err)
	}
}

// Providers defined by a project are not in the global config of the daemon.
func TestGetStepDetail_DriverTypeOfProjectProvider(t *testing.T) {
	srv, sockPath, _ := setupTestServer(t)
	setProviderConfigForTest(srv)
	_, base := kernel.TestSetupDataDir(t, srv.kern)

	live := kernel.NewProcess(0, "x", nil)
	_ = live.Start()
	live.Provider, live.DriverType = "project-only", "claude-cli"
	kernel.TestSetProjectConfig(live)
	writeTestStepsUUID(t, base, live.UUID, []types.StepRecord{testStepRecord(1)})
	srv.kern.AddProcess(live)

	const reaped = "00000000-0000-7000-0000-deadbeef0043"
	writeTestStepsUUID(t, base, reaped, []types.StepRecord{testStepRecord(1)})
	if err := kernel.SaveProcInfo(base, vfs.ProcInfo{PID: 54322, UUID: reaped, State: types.StateDead, Provider: "project-only",
		DriverType: "claude-cli", CreatedAt: time.Now().Add(-time.Minute), DeadAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := srv.kern.LoadHistory(); err != nil {
		t.Fatal(err)
	}
	client, err := Dial(sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	for _, uuid := range []string{live.UUID, reaped} {
		detail, err := client.GetStepDetailByUUID(uuid, 1)
		if err != nil {
			t.Fatal(err)
		}
		if detail.DriverType != "claude-cli" {
			t.Errorf("%s: driver type = %q", uuid, detail.DriverType)
		}
	}
	if info, err := srv.kern.GetProcInfo(live.PID); err != nil || info.DriverType != "claude-cli" {
		t.Errorf("GetProcInfo: %+v, %v", info, err)
	}
}
