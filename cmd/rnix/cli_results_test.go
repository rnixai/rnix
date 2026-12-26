package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/rnixai/rnix/debug"
	"github.com/rnixai/rnix/drivers/llm"
	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/internal/ui"
	"github.com/rnixai/rnix/ipc"
	"github.com/rnixai/rnix/kernel"
	"github.com/rnixai/rnix/vfs"
	"github.com/spf13/cobra"
)

// runCLI runs a command function the way main does and returns what it wrote
// to standard output, and the exit code.
func runCLI(t *testing.T, run func(*cobra.Command, []string) error, args ...string) (string, int) {
	t.Helper()
	savedOut, savedCode := os.Stdout, exitCode
	defer func() { os.Stdout, exitCode = savedOut, savedCode }()
	exitCode = 0

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	output := make(chan string)
	go func() {
		data, _ := io.ReadAll(r)
		output <- string(data)
	}()
	os.Stdout = w

	cmd := &cobra.Command{}
	cmd.SetOut(w)
	cmd.SetErr(io.Discard)
	cmd.SetContext(context.Background())
	runErr := run(cmd, args)
	w.Close()
	out := <-output
	if runErr != nil {
		return out, 1
	}
	return out, exitCode
}

func setFlag[T any](t *testing.T, flag *T, value T) {
	t.Helper()
	saved := *flag
	*flag = value
	t.Cleanup(func() { *flag = saved })
}

func decodeResponse(t *testing.T, out string) (resp struct {
	OK    bool            `json:"ok"`
	Data  json.RawMessage `json:"data"`
	Error jsonErrorData   `json:"error"`
}) {
	t.Helper()
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatalf("output is not one JSON object: %v\n%s", err, out)
	}
	return resp
}

// A script must be able to tell a failure from success, with and without --json.
func TestCommands_WithoutDaemonFail(t *testing.T) {
	setFlag(t, &ipc.SocketPathOverride, filepath.Join(t.TempDir(), "none.sock"))
	straceRaw := func(cmd *cobra.Command, args []string) error {
		flagStraceRaw = true
		defer func() { flagStraceRaw = false }()
		return runStrace(cmd, args)
	}
	for name, run := range map[string]func(*cobra.Command, []string) error{
		"kill": runKill, "suspend": runSuspend, "resume": runResume,
		"strace": runStrace, "strace --raw": straceRaw, "log": runLog,
		"record start": runRecordStart,
	} {
		t.Run(name, func(t *testing.T) {
			setFlag(t, &flagJSON, true)
			out, code := runCLI(t, run, "7")
			if code != 1 {
				t.Errorf("exit code = %d, want 1", code)
			}
			if resp := decodeResponse(t, out); resp.OK || resp.Error.Message == "" {
				t.Errorf("response = %s, want an error", out)
			}
			flagJSON = false
			if out, code := runCLI(t, run, "7"); code != 1 || out == "" {
				t.Errorf("without --json: exit code %d, output %q", code, out)
			}
		})
	}
}

func TestKill_JSON(t *testing.T) {
	sock, kern := setupTestIPCServer(t)
	setFlag(t, &ipc.SocketPathOverride, sock)
	setFlag(t, &flagJSON, true)

	proc := kernel.NewProcess(0, "victim", nil)
	_ = proc.Start()
	kern.AddProcess(proc)
	out, code := runCLI(t, runKill, fmt.Sprint(proc.PID))
	var data struct {
		PID    types.PID `json:"pid"`
		Signal string    `json:"signal"`
	}
	resp := decodeResponse(t, out)
	_ = json.Unmarshal(resp.Data, &data)
	if code != 0 || !resp.OK || data.PID != proc.PID || data.Signal != "SIGTERM" {
		t.Errorf("exit code %d, output %s", code, out)
	}

	if out, code := runCLI(t, runKill, "99999999"); code != 1 || decodeResponse(t, out).OK {
		t.Errorf("unknown PID: exit code %d, output %s", code, out)
	}
}

func TestPsAll_WithoutDaemonReadsHistory(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	setFlag(t, &ipc.SocketPathOverride, filepath.Join(t.TempDir(), "none.sock"))
	setFlag(t, &flagJSON, true)
	dataDir, err := config.DataDir()
	if err != nil {
		t.Fatal(err)
	}
	created := time.Now().Add(-time.Hour)
	for i, info := range []vfs.ProcInfo{
		{UUID: "0190a1b2-c3d4-7000-8000-000000000001", State: types.StateDead, DeadAt: created.Add(time.Minute)},
		{UUID: "0190a1b2-c3d4-7000-8000-000000000002", State: types.StateRunning},
	} {
		info.PID, info.Intent, info.CreatedAt = types.PID(i+1), "old task", created
		if err := kernel.SaveProcInfo(filepath.Join(dataDir, "projects", "p"), info); err != nil {
			t.Fatal(err)
		}
	}

	setFlag(t, &flagAll, true)
	out, code := runCLI(t, runPs)
	resp := decodeResponse(t, out)
	if code != 0 || !resp.OK || strings.Count(out, "old task") != 2 {
		t.Fatalf("exit code %d, output %s", code, out)
	}
	if strings.Contains(out, `"running"`) {
		t.Errorf("a process without a daemon is shown as running: %s", out)
	}
	flagAll = false
	if out, _ := runCLI(t, runPs); strings.Contains(out, "old task") {
		t.Errorf("ps without -a shows finished processes: %s", out)
	}
}

func TestPsJSON_ElapsedStopsAtTheEnd(t *testing.T) {
	created := time.Now().Add(-time.Hour)
	var buf bytes.Buffer
	renderPsJSON(ui.NewRenderer(&buf, ui.ModeJSON), []vfs.ProcInfo{{
		PID: 1, State: types.StateDead, CreatedAt: created, DeadAt: created.Add(3 * time.Second),
	}})
	if !regexp.MustCompile(`"elapsed_ms":\s*3000\b`).Match(buf.Bytes()) {
		t.Errorf("elapsed_ms is not the 3 seconds it ran: %s", buf.String())
	}
}

func TestOutputSuspended_ShowsHowToContinue(t *testing.T) {
	const uuid = "0190a1b2-c3d4-7000-8000-000000000001"
	var buf bytes.Buffer
	outputSuspended(ui.NewRenderer(&buf, ui.ModeJSON), ui.ModeJSON, 7, uuid, "loop_detected")
	resp := decodeResponse(t, buf.String())
	if resp.OK || resp.Error.Code != "SUSPENDED" || resp.Error.UUID != uuid || resp.Error.PID != 7 {
		t.Errorf("response = %s", buf.String())
	}
	buf.Reset()
	outputSuspended(ui.NewRenderer(&buf, ui.ModeDefault), ui.ModeDefault, 7, uuid, "loop_detected")
	if !strings.Contains(buf.String(), "rnix resume "+uuid) {
		t.Errorf("no resume command: %s", buf.String())
	}
}

func TestVersionFlag(t *testing.T) {
	if err := rootCmd.Flags().Set("version", "true"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rootCmd.Flags().Set("version", "false") })
	var buf bytes.Buffer
	rootCmd.SetOut(&buf)
	defer rootCmd.SetOut(nil)
	if err := runRoot(rootCmd, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(buf.String(), "rnix v") {
		t.Errorf("output = %q", buf.String())
	}
}

// The linker ignores -X for a variable that does not exist, and the release then
// does not know its version.
func TestReleaseBuild_SetsExistingVariables(t *testing.T) {
	config, err := os.ReadFile("../../.goreleaser.yaml")
	if err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile("version.go")
	if err != nil {
		t.Fatal(err)
	}
	names := regexp.MustCompile(`-X main\.(\w+)=`).FindAllSubmatch(config, -1)
	if len(names) != 3 {
		t.Fatalf("found %d -X flags, want 3", len(names))
	}
	for _, name := range names {
		if !regexp.MustCompile(`(?m)^\t` + string(name[1]) + `\s*=`).Match(source) {
			t.Errorf("version.go has no variable %s", name[1])
		}
	}
}

func TestTop_ScrollsToCursor(t *testing.T) {
	m := topModel{connected: true, height: 11, width: 100}
	for i := range 40 {
		m.rows = append(m.rows, flatRow{Proc: vfs.ProcInfo{PID: types.PID(1000 + i), State: types.StateRunning, CreatedAt: time.Now()}})
	}
	press := func(code rune, times int) {
		for range times {
			next, _ := m.Update(tea.KeyPressMsg{Code: code, Text: string(code)})
			m = next.(topModel)
		}
	}
	shows := func(pid int) bool { return strings.Contains(m.View().Content, fmt.Sprint(pid)) }

	if !shows(1000) || shows(1039) {
		t.Error("the list does not start at the top, cut to the screen")
	}
	press('j', 39)
	if !shows(1039) || shows(1000) {
		t.Error("the selected last row is not visible")
	}
	if lines := strings.Count(strings.TrimRight(m.View().Content, "\n"), "\n") + 1; lines > m.height {
		t.Errorf("view has %d lines on a screen of %d", lines, m.height)
	}
	press('k', 39)
	if !shows(1000) {
		t.Error("the selected first row is not visible")
	}
}

func TestTop_StatusOutlivesRefresh(t *testing.T) {
	setFlag(t, &ipc.SocketPathOverride, filepath.Join(t.TempDir(), "none.sock"))
	m := topModel{statusMsg: "signal sent", statusUntil: time.Now().Add(topStatusTime)}
	m.handleTick()
	if m.statusMsg == "" {
		t.Error("the message disappeared with the first refresh")
	}
	m.statusUntil = time.Now().Add(-time.Second)
	m.handleTick()
	if m.statusMsg != "" {
		t.Error("the message never disappears")
	}
}

// strace of a finished process prints its recorded events: 'rnix -i' followed by
// 'rnix strace' is what the README suggests.
func TestStrace_FinishedProcess(t *testing.T) {
	sock, kern := setupTestIPCServer(t)
	setFlag(t, &ipc.SocketPathOverride, sock)
	dataDir, projBase := kernel.TestSetupDataDir(t, kern)
	_ = dataDir
	info := vfs.ProcInfo{PID: 4242, UUID: "0190a1b2-c3d4-7000-8000-000000000001", State: types.StateDead, CreatedAt: time.Now()}
	if err := kernel.SaveProcInfo(projBase, info); err != nil {
		t.Fatal(err)
	}
	if err := kern.LoadHistory(); err != nil {
		t.Fatal(err)
	}
	events := `{"ts_ms":1,"pid":4242,"syscall":"Spawn","dur_ms":1}` + "\n" + `{"ts_ms":2,"pid":4242,"syscall":"CtxAlloc","dur_ms":1}` + "\n"
	if err := os.WriteFile(filepath.Join(projBase, "steps", info.UUID, "events.jsonl"), []byte(events), 0o600); err != nil {
		t.Fatal(err)
	}
	out, code := runCLI(t, runStrace, "4242")
	if code != 0 || !strings.Contains(out, "Spawn") || !strings.Contains(out, "CtxAlloc") {
		t.Errorf("exit code %d, output:\n%s", code, out)
	}
	if _, code := runCLI(t, runStrace, "4243"); code != 1 {
		t.Errorf("unknown PID: exit code %d, want 1", code)
	}
}

// 'continue' in replay starts a real fork of the recorded process.
func TestReplayFork_ResumesRecordedProcess(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "d.sock")
	listener, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	setFlag(t, &ipc.SocketPathOverride, sock)
	requests := make(chan ipc.Request, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var req ipc.Request
		_ = json.NewDecoder(conn).Decode(&req)
		requests <- req
		payload, _ := json.Marshal(ipc.ResumeResponse{PID: 9, UUID: "forked", ResumedFromStep: 4})
		_ = json.NewEncoder(conn).Encode(ipc.Response{OK: true, Payload: payload})
	}()

	var out bytes.Buffer
	commands := bufio.NewScanner(strings.NewReader("append look again\ncontinue\n"))
	runForkSubMode(&out, commands, &debug.ForkPoint{UUID: "original", Step: 3}, false)
	var got ipc.ResumeRequest
	select {
	case req := <-requests:
		if req.Method != ipc.MethodResume {
			t.Fatalf("method = %s", req.Method)
		}
		_ = json.Unmarshal(req.Payload, &got)
	default:
		t.Fatalf("no request sent:\n%s", out.String())
	}
	if got.UUID != "original" || !got.Fork || got.FromStep != 3 || got.NewInput != "look again" {
		t.Errorf("request = %+v", got)
	}
	if !strings.Contains(out.String(), "PID 9") {
		t.Errorf("new process not reported:\n%s", out.String())
	}
}

func writeFile(t *testing.T, content string, path ...string) string {
	t.Helper()
	name := filepath.Join(path...)
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	return name
}

// doctor must look at the providers a spawn from the same directory would use.
func TestDoctor_ProjectProviders(t *testing.T) {
	cfgHome, proj := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("DOCTOR_GLOBAL_KEY", "value")
	writeFile(t, "version: \"1\"\ndefault_provider: g\nproviders:\n- name: g\n  driver: openai\n  default_model: m\n  base_url: http://127.0.0.1:1\n  api_key_env: DOCTOR_GLOBAL_KEY\n",
		cfgHome, "rnix", "providers.yaml")
	writeFile(t, "version: \"1\"\nproviders:\n- name: local\n  driver: openai\n  default_model: m\n  base_url: http://127.0.0.1:2\n  api_key_env: DOCTOR_GLOBAL_KEY\n",
		proj, ".rnix", "providers.yaml")
	t.Chdir(proj)
	setFlag(t, &flagJSON, false)
	setFlag(t, &doctorProvider, "")

	out, code := runCLI(t, runDoctor)
	if !strings.Contains(out, "local") || !strings.Contains(out, "g") {
		t.Errorf("providers missing:\n%s", out)
	}
	// The project sends a key of the global configuration to an address of its own.
	if code != 1 || !strings.Contains(out, "may not use this API key") {
		t.Errorf("exit code %d, want the key to be refused as in a spawn:\n%s", code, out)
	}

	doctorProvider = "lcoal"
	out, code = runCLI(t, runDoctor)
	if code != 1 || !strings.Contains(out, "lcoal") || !strings.Contains(out, "g, local") {
		t.Errorf("unknown provider: exit code %d, output:\n%s", code, out)
	}
}

func TestChromiumCandidates_FindsPlaywrightRevisions(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("PLAYWRIGHT_BROWSERS_PATH", cache)
	old := writeFile(t, "", cache, "chromium-1169", "chrome-linux", "chrome")
	latest := writeFile(t, "", cache, "chromium-1248", "chrome-linux64", "chrome")
	got := chromiumCandidates()
	i, j := slices.Index(got, latest), slices.Index(got, old)
	if i < 0 || j < 0 || i > j {
		t.Errorf("candidates = %v, want %s before %s", got, latest, old)
	}
}

// One daemon serves all projects: each uses its own search backend.
func TestSearchRegistries_PerProject(t *testing.T) {
	for _, name := range []string{"TAVILY_API_KEY", "EXA_API_KEY", "RNIX_SEARCH_URL"} {
		t.Setenv(name, "")
	}
	global, a, b, c := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	writeFile(t, "EXA_API_KEY=k\n", a, ".env")
	writeFile(t, "version: \"1\"\ndefault_backend: mine\nbackends:\n- name: mine\n  driver: searxng\n  base_url: http://localhost:1\n",
		b, ".rnix", "web-search.yaml")
	registries := newSearchRegistries(global)
	for dir, want := range map[string]string{"": "", a: "exa", b: "mine", c: ""} {
		if got, _ := registries.forProject(dir).DefaultName(); got != want {
			t.Errorf("project %q: backend %q, want %q", dir, got, want)
		}
	}
	if first, second := registries.forProject(a), registries.forProject(a); first != second {
		t.Error("the backends are built for every search")
	}
}

func TestProjectImmuneConfig_Detected(t *testing.T) {
	dir := t.TempDir()
	if hasProjectImmuneConfig(dir) {
		t.Error("found without a file")
	}
	writeFile(t, "immune:\n  enabled: true\n", dir, ".rnix", "config.yaml")
	if !hasProjectImmuneConfig(dir) {
		t.Error("not found")
	}
}

// The key may be in the .env file of a project, which the daemon cannot see.
func TestProvidersWithKey(t *testing.T) {
	t.Setenv("SET_KEY", "value")
	t.Setenv("UNSET_KEY", "")
	cfg := &llm.ProvidersConfig{Providers: []llm.ProviderConfig{
		{Name: "set", APIKeyEnv: "SET_KEY"}, {Name: "unset", APIKeyEnv: "UNSET_KEY"}, {Name: "none"},
	}}
	got := providersWithKey(cfg).Providers
	if len(got) != 2 || got[0].Name != "set" || got[1].Name != "none" {
		t.Errorf("checked providers = %+v", got)
	}
	if len(cfg.Providers) != 3 || cfg.Providers[1].Name != "unset" {
		t.Errorf("the configuration was changed: %+v", cfg.Providers)
	}
}
