package ipc

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/rnixai/rnix/debug"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

// maxMessageBytes is the longest message a client accepts. A variable for tests.
var maxMessageBytes = 64 << 20

// Client connects to the rnix daemon over a Unix socket.
type Client struct {
	conn       net.Conn
	scanner    *bufio.Scanner
	socketPath string // saved for SendDetach (separate connection)
}

// Dial connects to the daemon at the given socket path.
func Dial(socketPath string) (*Client, error) {
	return DialTimeout(socketPath, 3*time.Second)
}

// DialTimeout connects to the daemon with a timeout.
func DialTimeout(socketPath string, timeout time.Duration) (*Client, error) {
	if err := checkSocketDir(filepath.Dir(socketPath)); err != nil {
		return nil, fmt.Errorf("ipc: %w", err)
	}
	conn, err := net.DialTimeout("unix", socketPath, timeout)
	if err != nil {
		return nil, fmt.Errorf("ipc: dial %s: %w", socketPath, err)
	}
	scanner := bufio.NewScanner(conn)
	// Story 34.8: the single shared scanner backs ~15 c.scanner.Scan() call
	// sites (readResponse + every *AndWatch streaming loop). The legacy 1 MB
	// cap (1<<20) truncated any single NDJSON frame larger than 1 MB with
	// "bufio.Scanner: token too long" — list_all_procs on a long-running daemon
	// crossed it at ~780 historical processes (measured 1.11 MB at 904), which
	// killed the dashboard tick. The dashboard now pages via ListAllProcsPaged,
	// but the 5 unbounded full-fetch callers (ps -a / resume / apply /
	// compose_resume) share this scanner too, so the cap must be high enough to
	// cover a large full response. 64 MB gives generous headroom (≈50k procs at
	// the measured ~1.28 KB/proc mean) while staying bounded. Truly unbounded
	// memory is out of scope here (directions B/D, separate stories).
	scanner.Buffer(make([]byte, 0, 64*1024), maxMessageBytes)
	return &Client{conn: conn, scanner: scanner, socketPath: socketPath}, nil
}

// Close closes the client connection.
func (c *Client) Close() error {
	return c.conn.Close()
}

// SetReadDeadline sets a deadline for future read operations on the connection.
// A zero time value clears the deadline.
func (c *Client) SetReadDeadline(t time.Time) error {
	return c.conn.SetReadDeadline(t)
}

// Ping checks if the daemon is alive and returns its version.
func (c *Client) Ping() (string, error) {
	resp, err := c.call(MethodPing, nil)
	if err != nil {
		return "", err
	}
	var pr PingResponse
	if err := json.Unmarshal(resp.Payload, &pr); err != nil {
		return "", fmt.Errorf("ipc: unmarshal ping: %w", err)
	}
	return pr.Version, nil
}

// DaemonStatus returns the daemon's version + commit + build_date metadata.
// Story 45.1: used by `rnix daemon status` CLI and downstream consumers
// verifying which rnix build the running daemon was produced from. Distinct
// from Ping (which only returns Version) so Ping remains the lightweight
// alive probe used by EnsureDaemon.
func (c *Client) DaemonStatus() (*DaemonStatusResponse, error) {
	resp, err := c.call(MethodDaemonStatus, nil)
	if err != nil {
		return nil, err
	}
	var dr DaemonStatusResponse
	if err := json.Unmarshal(resp.Payload, &dr); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal daemon_status: %w", err)
	}
	return &dr, nil
}

// ListProcs returns all processes visible to the daemon.
func (c *Client) ListProcs() ([]vfs.ProcInfo, error) {
	resp, err := c.call(MethodListProcs, nil)
	if err != nil {
		return nil, err
	}
	var lr ListProcsResponse
	if err := json.Unmarshal(resp.Payload, &lr); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal list_procs: %w", err)
	}
	result := make([]vfs.ProcInfo, len(lr.Processes))
	for i, w := range lr.Processes {
		result[i] = WireToProcInfo(w)
	}
	return result, nil
}

// ListAllProcs returns all processes (active + historical) from the daemon.
func (c *Client) ListAllProcs() ([]vfs.ProcInfo, error) {
	resp, err := c.call(MethodListAllProcs, nil)
	if err != nil {
		return nil, err
	}
	var lr ListProcsResponse
	if err := json.Unmarshal(resp.Payload, &lr); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal list_all_procs: %w", err)
	}
	result := make([]vfs.ProcInfo, len(lr.Processes))
	for i, w := range lr.Processes {
		result[i] = WireToProcInfo(w)
	}
	return result, nil
}

// ListAllProcsPaged returns one page of processes (active + historical) from
// the daemon, plus pagination metadata (total deduped count + whether more
// pages remain). Story 34.8: dashboard tick uses this instead of the unbounded
// ListAllProcs() so a single wire response stays well under the IPC scanner
// buffer; offset/limit semantics ("most-recent-first") are defined kernel/
// server-side. The no-parameter ListAllProcs() above is intentionally retained
// for the 5 full-fetch callers (ps -a / resume / apply / compose_resume).
//
// RED-PHASE SKELETON (Story 34.8): superseded — now sends the
// ListAllProcsRequest payload through call() and parses the total/has_more
// metadata from the shared ListProcsResponse.
func (c *Client) ListAllProcsPaged(offset, limit int) (procs []vfs.ProcInfo, total int, hasMore bool, err error) {
	resp, err := c.call(MethodListAllProcs, ListAllProcsRequest{Offset: offset, Limit: limit})
	if err != nil {
		return nil, 0, false, err
	}
	var lr ListProcsResponse
	if err := json.Unmarshal(resp.Payload, &lr); err != nil {
		return nil, 0, false, fmt.Errorf("ipc: unmarshal list_all_procs (paged): %w", err)
	}
	result := make([]vfs.ProcInfo, len(lr.Processes))
	for i, w := range lr.Processes {
		result[i] = WireToProcInfo(w)
	}
	return result, lr.Total, lr.HasMore, nil
}

// CtxProfile returns context profiling results for the given PID.
// An optional UUID enables lookup for historical (reaped) processes where PID is 0.
func (c *Client) CtxProfile(pid types.PID, uuid ...string) (*debug.CtxProfileResult, error) {
	req := CtxProfileRequest{PID: pid}
	if len(uuid) > 0 {
		req.UUID = uuid[0]
	}
	resp, err := c.call(MethodCtxProfile, req)
	if err != nil {
		return nil, err
	}
	var result debug.CtxProfileResult
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal ctx_profile: %w", err)
	}
	return &result, nil
}

// CtxGrowth returns context growth prediction for the given PID.
func (c *Client) CtxGrowth(pid types.PID) (*debug.GrowthPrediction, error) {
	resp, err := c.call(MethodCtxGrowth, CtxGrowthRequest{PID: pid})
	if err != nil {
		return nil, err
	}
	var result debug.GrowthPrediction
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal ctx_growth: %w", err)
	}
	return &result, nil
}

// Kill sends a kill signal to the specified process, attributed to origin
// (Story 66.3). The signature carries origin deliberately — the compiler then
// forces every call site to name a source, which is exactly the gap this story
// closes. requester is auto-filled as argv0[pid].
func (c *Client) Kill(pid types.PID, signal types.Signal, origin types.KillOrigin) error {
	_, err := c.call(MethodKill, KillRequest{
		PID:       pid,
		Signal:    signal,
		Origin:    origin.String(),
		Requester: clientRequester(),
	})
	return err
}

// SignalTree sends a signal to the target process and all its living
// descendants, attributed to origin (Story 66.3).
func (c *Client) SignalTree(pid types.PID, signal types.Signal, origin types.KillOrigin) (*SignalTreeResponse, error) {
	resp, err := c.call(MethodSignalTree, SignalTreeRequest{
		PID:       pid,
		Signal:    signal,
		Origin:    origin.String(),
		Requester: clientRequester(),
	})
	if err != nil {
		return nil, err
	}
	var result SignalTreeResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal signal_tree response: %w", err)
	}
	return &result, nil
}

// clientRequester identifies the calling process to the daemon audit log as
// `<argv0>[<pid>]`, e.g. `rnix[41234]`.
func clientRequester() string {
	return fmt.Sprintf("%s[%d]", filepath.Base(os.Args[0]), os.Getpid())
}

// PauseSubtree suspends the target process and all its living descendants
// (Story 44.4 AC#1). dashboard `p` routes here instead of emitting a raw
// SIGPAUSE via SignalTree.
func (c *Client) PauseSubtree(pid types.PID) (*PauseSubtreeResponse, error) {
	resp, err := c.call(MethodPauseSubtree, PauseSubtreeRequest{PID: pid})
	if err != nil {
		return nil, err
	}
	var result PauseSubtreeResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal pause_subtree response: %w", err)
	}
	return &result, nil
}

// ResumeSubtree resumes every Suspended node in the target subtree, skipping
// Dead/Failed/Zombie nodes (Story 44.4 AC#1). dashboard `r` on a Suspended
// process routes here (Decker bug core fix).
func (c *Client) ResumeSubtree(pid types.PID) (*ResumeSubtreeResponse, error) {
	resp, err := c.call(MethodResumeSubtree, ResumeSubtreeRequest{PID: pid})
	if err != nil {
		return nil, err
	}
	var result ResumeSubtreeResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal resume_subtree response: %w", err)
	}
	return &result, nil
}

// Suspend suspends the specified running process.
func (c *Client) Suspend(pid types.PID) (*SuspendResponse, error) {
	resp, err := c.call(MethodSuspend, SuspendRequest{PID: pid})
	if err != nil {
		return nil, err
	}
	var result SuspendResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal suspend response: %w", err)
	}
	return &result, nil
}

// Resume resumes a suspended process from its checkpoint.
func (c *Client) Resume(uuid string) (*ResumeResponse, error) {
	return c.ResumeWithOpts(uuid, false)
}

// ResumeWithOpts resumes a process with optional fork mode.
func (c *Client) ResumeWithOpts(uuid string, fork bool) (*ResumeResponse, error) {
	resp, err := c.call(MethodResume, ResumeRequest{UUID: uuid, Fork: fork})
	if err != nil {
		return nil, err
	}
	var result ResumeResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal resume response: %w", err)
	}
	return &result, nil
}

// ResumeWithOptsV2 issues a resume request carrying full opts (Story 42.3).
// fromStep > 0 truncates history replay before continuing reasoning. The legacy
// ResumeWithOpts(uuid, fork) wrapper remains for callers that don't need
// FromStep.
func (c *Client) ResumeWithOptsV2(uuid string, fork bool, fromStep int) (*ResumeResponse, error) {
	return c.ResumeWithOptsV3(uuid, fork, fromStep, "", "")
}

// ResumeWithOptsV3 — Epic 42 fix: carries ProjectDir / RnixEnv so the daemon
// rebuilds ProjectConfig (project .env / providers.yaml / LLMFileOpener) for
// the resumed process, mirroring SpawnRequest. Without this, resumed processes
// fall back to the global VFS driver and lose project-level API keys (401 root
// cause for the Dashboard `r` key bug).
func (c *Client) ResumeWithOptsV3(uuid string, fork bool, fromStep int, projectDir, rnixEnv string) (*ResumeResponse, error) {
	return c.ResumeWithRequest(ResumeRequest{
		UUID:       uuid,
		Fork:       fork,
		FromStep:   fromStep,
		ProjectDir: projectDir,
		RnixEnv:    rnixEnv,
	})
}

// ResumeWithRequest issues a one-shot resume carrying the full ResumeRequest
// (apex 10-11: adds NewInput without another positional-arg V4 wrapper).
func (c *Client) ResumeWithRequest(req ResumeRequest) (*ResumeResponse, error) {
	resp, err := c.call(MethodResume, req)
	if err != nil {
		return nil, err
	}
	var result ResumeResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal resume response: %w", err)
	}
	return &result, nil
}

// ResumeAndWatch resumes a process via MethodResumeWatch and streams events
// until completion, mirroring SpawnAndWatch: the initial Response carries
// ResumeResponse, then StreamProgress events flow until complete/error. The
// onEvent callback receives every StreamEvent; the final complete/error
// ProgressPayload is returned.
func (c *Client) ResumeAndWatch(req ResumeRequest, onEvent func(StreamEvent)) (*ResumeResponse, *ProgressPayload, error) {
	if err := c.sendRequest(MethodResumeWatch, req); err != nil {
		return nil, nil, err
	}

	if !c.scanner.Scan() {
		return nil, nil, fmt.Errorf("ipc: no initial resume_watch response")
	}
	var resp Response
	if err := json.Unmarshal(c.scanner.Bytes(), &resp); err != nil {
		return nil, nil, fmt.Errorf("ipc: unmarshal resume_watch response: %w", err)
	}
	if !resp.OK {
		msg := "resume_watch failed"
		if resp.Error != nil {
			msg = resp.Error.Message
		}
		return nil, nil, fmt.Errorf("ipc: %s", msg)
	}

	var rr ResumeResponse
	if err := json.Unmarshal(resp.Payload, &rr); err != nil {
		return nil, nil, fmt.Errorf("ipc: unmarshal resume_watch payload: %w", err)
	}

	var finalPayload *ProgressPayload
	for c.scanner.Scan() {
		var ev StreamEvent
		if err := json.Unmarshal(c.scanner.Bytes(), &ev); err != nil {
			continue
		}
		if onEvent != nil {
			onEvent(ev)
		}
		if ev.Type == StreamComplete || ev.Type == StreamError {
			var pp ProgressPayload
			if err := json.Unmarshal(ev.Payload, &pp); err == nil {
				finalPayload = &pp
			}
			break
		}
	}

	return &rr, finalPayload, nil
}

// GetResumeLineage returns the resume lineage (ancestors + descendants) for a
// given UUID (Story 42.3 stub). RED PHASE: server-side handler is not yet
// wired; dev-story will implement handleGetResumeLineage.
func (c *Client) GetResumeLineage(uuid string) (*GetResumeLineageResponse, error) {
	resp, err := c.call(MethodGetResumeLineage, GetResumeLineageRequest{UUID: uuid})
	if err != nil {
		return nil, err
	}
	var result GetResumeLineageResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal get_resume_lineage response: %w", err)
	}
	return &result, nil
}

// ListResumable returns processes recoverable from disk (Story 42.2).
func (c *Client) ListResumable() (*ListResumableResponse, error) {
	resp, err := c.call(MethodListResumable, nil)
	if err != nil {
		return nil, err
	}
	var result ListResumableResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal list_resumable: %w", err)
	}
	if result.Processes == nil {
		result.Processes = []ResumableProcessWire{}
	}
	return &result, nil
}

// Gc triggers an actual disk garbage collection on the daemon side (Story 42.5).
// The daemon handler invokes kernel.RunGc(dryRun=false, force=true) and returns
// a stats payload. Per AC#13 the request payload is empty — daemon always treats
// CLI-side gc as force=true.
func (c *Client) Gc() (*GcResponse, error) {
	resp, err := c.call(MethodGc, GcRequest{})
	if err != nil {
		return nil, err
	}
	var result GcResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal gc: %w", err)
	}
	if result.RemovedUUIDs == nil {
		result.RemovedUUIDs = []string{}
	}
	return &result, nil
}

// GcDryRun asks the daemon for the candidate list without performing deletion
// (Story 42.5 AC#4). Implementation calls kernel.RunGc(dryRun=true, _).
func (c *Client) GcDryRun() (*GcDryRunResponse, error) {
	resp, err := c.call(MethodGcDryRun, GcRequest{})
	if err != nil {
		return nil, err
	}
	var result GcDryRunResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal gc_dry_run: %w", err)
	}
	if result.Candidates == nil {
		result.Candidates = []GcCandidateWire{}
	}
	return &result, nil
}

// MCPList projects the daemon's MountManager + MCPRegistry into a wire
// snapshot (Story 48.3 AC1). Mounts is normalised to `[]` when the daemon
// emits null so cmd-side renderers never crash on a nil slice; mirror of
// ListResumable.
func (c *Client) MCPList() (*MCPListResponse, error) {
	resp, err := c.call(MethodMCPList, nil)
	if err != nil {
		return nil, err
	}
	var result MCPListResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal mcp_list: %w", err)
	}
	if result.Mounts == nil {
		result.Mounts = []MCPMountWire{}
	}
	return &result, nil
}

// MCPTest invokes the daemon's one-shot probe for a registered server
// (Story 48.3 AC2). The returned response always carries the per-stage
// timeline; resp.OK reflects probe success (connect stage) — IPC-layer
// errors are returned via the err channel only for routing/validation
// failures (empty name, unknown server). Probe failures (connect_fail,
// timeout) still produce err=nil with resp.OK=false so callers can render
// the stage timeline.
func (c *Client) MCPTest(name string) (*MCPTestResponse, error) {
	resp, err := c.call(MethodMCPTest, MCPTestRequest{Name: name})
	if err != nil {
		return nil, err
	}
	var result MCPTestResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal mcp_test: %w", err)
	}
	if result.Stages == nil {
		result.Stages = []MCPTestStageWire{}
	}
	return &result, nil
}

// MCPLogs fetches a mounted MCP server's captured stderr ring buffer (Story
// 48.5 AC4). Lines is normalised to `[]` when the daemon emits null so cmd-side
// renderers never crash on a nil slice. An unknown server surfaces as an err
// (NOT_FOUND) carrying the available-server hint.
func (c *Client) MCPLogs(name string) (*MCPLogsResponse, error) {
	resp, err := c.call(MethodMCPLogs, MCPLogsRequest{Name: name})
	if err != nil {
		return nil, err
	}
	var result MCPLogsResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal mcp_logs: %w", err)
	}
	if result.Lines == nil {
		result.Lines = []string{}
	}
	return &result, nil
}

// MCPReload re-parses mcp.yaml on the daemon and swaps the kernel registry,
// returning the refreshed server count + sorted names. Takes no request payload
// (reload always targets the canonical global mcp.yaml). Servers is normalised
// to `[]` when the daemon emits null so cmd-side renderers never crash on nil.
func (c *Client) MCPReload() (*MCPReloadResponse, error) {
	resp, err := c.call(MethodMCPReload, nil)
	if err != nil {
		return nil, err
	}
	var result MCPReloadResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal mcp_reload: %w", err)
	}
	if result.Servers == nil {
		result.Servers = []string{}
	}
	return &result, nil
}

// Wait blocks until the target process reaches a terminal state and returns
// its exit code, or until timeoutMs elapses daemon-side (TimedOut=true in the
// response). timeoutMs = 0 means wait forever. The underlying readResponse
// has no read deadline, so an unbounded wait is safe (Story 63.1).
func (c *Client) Wait(pid types.PID, timeoutMs int64) (*WaitResponse, error) {
	resp, err := c.call(MethodWait, WaitRequest{PID: pid, TimeoutMs: timeoutMs})
	if err != nil {
		return nil, err
	}
	var result WaitResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal wait: %w", err)
	}
	return &result, nil
}

// ErrStreamInterrupted reports that the daemon went away while a process was
// running. Its outcome is unknown, so it must not be counted as a success.
var ErrStreamInterrupted = errors.New("connection to the daemon was lost before the process finished")

// SpawnAndWatch spawns a process and streams events until completion.
// The onEvent callback is called for each StreamEvent. Returns the final SpawnResponse PID
// and the complete ProgressPayload (from the complete/error event). If the stream
// ends without one, it returns the PID with ErrStreamInterrupted.
func (c *Client) SpawnAndWatch(req SpawnRequest, onEvent func(StreamEvent)) (types.PID, *ProgressPayload, error) {
	if err := c.sendRequest(MethodSpawn, req); err != nil {
		return 0, nil, err
	}

	if !c.scanner.Scan() {
		return 0, nil, fmt.Errorf("ipc: no initial spawn response")
	}
	var resp Response
	if err := json.Unmarshal(c.scanner.Bytes(), &resp); err != nil {
		return 0, nil, fmt.Errorf("ipc: unmarshal spawn response: %w", err)
	}
	if !resp.OK {
		msg := "spawn failed"
		if resp.Error != nil {
			msg = resp.Error.Message
		}
		return 0, nil, fmt.Errorf("ipc: %s", msg)
	}

	var sr SpawnResponse
	if err := json.Unmarshal(resp.Payload, &sr); err != nil {
		return 0, nil, fmt.Errorf("ipc: unmarshal spawn payload: %w", err)
	}

	var finalPayload *ProgressPayload
	for c.scanner.Scan() {
		var ev StreamEvent
		if err := json.Unmarshal(c.scanner.Bytes(), &ev); err != nil {
			continue
		}

		if onEvent != nil {
			onEvent(ev)
		}

		if ev.Type == StreamComplete || ev.Type == StreamError {
			var pp ProgressPayload
			if err := json.Unmarshal(ev.Payload, &pp); err == nil {
				finalPayload = &pp
			}
			if ev.Type == StreamError && finalPayload != nil && finalPayload.ExitCode == 0 {
				// The daemon reports its own failures as an ErrorPayload.
				var ep ErrorPayload
				_ = json.Unmarshal(ev.Payload, &ep)
				finalPayload.ExitCode = 1
				if finalPayload.ErrorMessage == "" {
					finalPayload.ErrorMessage = ep.Message
				}
			}
			break
		}
	}
	if finalPayload == nil {
		return sr.PID, nil, ErrStreamInterrupted
	}

	return sr.PID, finalPayload, nil
}

// SpawnPipelineAndWatch spawns a pipeline of processes and streams events until completion.
// The onEvent callback is called for each StreamEvent (progress per stage).
// Returns the SpawnPipelineResponse with all stage results.
func (c *Client) SpawnPipelineAndWatch(req SpawnPipelineRequest, onEvent func(StreamEvent)) (*SpawnPipelineResponse, error) {
	if err := c.sendRequest(MethodSpawnPipeline, req); err != nil {
		return nil, err
	}

	if !c.scanner.Scan() {
		return nil, fmt.Errorf("ipc: no initial pipeline response")
	}
	var resp Response
	if err := json.Unmarshal(c.scanner.Bytes(), &resp); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal pipeline response: %w", err)
	}
	if !resp.OK {
		msg := "pipeline spawn failed"
		if resp.Error != nil {
			msg = resp.Error.Message
		}
		return nil, fmt.Errorf("ipc: %s", msg)
	}

	var finalResp *SpawnPipelineResponse
	for c.scanner.Scan() {
		var ev StreamEvent
		if err := json.Unmarshal(c.scanner.Bytes(), &ev); err != nil {
			continue
		}

		if onEvent != nil {
			onEvent(ev)
		}

		if ev.Type == StreamComplete {
			var pr SpawnPipelineResponse
			if err := json.Unmarshal(ev.Payload, &pr); err == nil {
				finalResp = &pr
			}
			break
		}
		if ev.Type == StreamError {
			var ep ErrorPayload
			if err := json.Unmarshal(ev.Payload, &ep); err == nil {
				return nil, fmt.Errorf("ipc: pipeline error: %s", ep.Message)
			}
			return nil, fmt.Errorf("ipc: pipeline failed")
		}
	}

	return finalResp, nil
}

// ExecScriptAndWatch sends a script to the daemon for execution and streams events.
// The onEvent callback is called for each StreamEvent (progress per script step).
// Returns the ExecScriptResponse with final results.
func (c *Client) ExecScriptAndWatch(req ExecScriptRequest, onEvent func(StreamEvent)) (*ExecScriptResponse, error) {
	if err := c.sendRequest(MethodExecScript, req); err != nil {
		return nil, err
	}

	if !c.scanner.Scan() {
		return nil, fmt.Errorf("ipc: no initial exec_script response")
	}
	var resp Response
	if err := json.Unmarshal(c.scanner.Bytes(), &resp); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal exec_script response: %w", err)
	}
	if !resp.OK {
		msg := "exec_script failed"
		if resp.Error != nil {
			msg = resp.Error.Message
		}
		return nil, fmt.Errorf("ipc: %s", msg)
	}

	var finalResp *ExecScriptResponse
	for c.scanner.Scan() {
		var ev StreamEvent
		if err := json.Unmarshal(c.scanner.Bytes(), &ev); err != nil {
			continue
		}

		if onEvent != nil {
			onEvent(ev)
		}

		if ev.Type == StreamComplete {
			var sr ExecScriptResponse
			if err := json.Unmarshal(ev.Payload, &sr); err == nil {
				finalResp = &sr
			}
			break
		}
		if ev.Type == StreamError {
			var ep ErrorPayload
			if err := json.Unmarshal(ev.Payload, &ep); err == nil {
				return nil, fmt.Errorf("ipc: script error: %s", ep.Message)
			}
			return nil, fmt.Errorf("ipc: script failed")
		}
	}

	return finalResp, nil
}

// AttachDebug streams SyscallEvents from the specified process.
// The onEvent callback is called for each SyscallEventWire. Blocks until the stream ends.
func (c *Client) AttachDebug(pid types.PID, onEvent func(SyscallEventWire)) error {
	return c.AttachDebugWithReady(pid, nil, onEvent)
}

// AttachDebugWithReady is AttachDebug plus an onReady hook invoked after the
// initial OK response is received — i.e. once the debug tap is registered
// server-side. Callers that release a gated process before attaching (10-10
// S-1 probe race: syscalls can drain before the tap registers) synchronize on
// onReady instead of racing the registration.
func (c *Client) AttachDebugWithReady(pid types.PID, onReady func(), onEvent func(SyscallEventWire)) error {
	if err := c.sendRequest(MethodAttachDebug, AttachDebugRequest{PID: pid}); err != nil {
		return err
	}

	if !c.scanner.Scan() {
		return fmt.Errorf("ipc: no attach_debug response")
	}
	var resp Response
	if err := json.Unmarshal(c.scanner.Bytes(), &resp); err != nil {
		return fmt.Errorf("ipc: unmarshal attach_debug response: %w", err)
	}
	if !resp.OK {
		msg := "attach failed"
		if resp.Error != nil {
			msg = resp.Error.Message
		}
		return fmt.Errorf("ipc: %s", msg)
	}
	if onReady != nil {
		onReady()
	}

	for c.scanner.Scan() {
		var ev StreamEvent
		if err := json.Unmarshal(c.scanner.Bytes(), &ev); err != nil {
			continue
		}

		switch {
		case ev.Type == StreamEOF:
			return nil
		case ev.Type == StreamError:
			return streamError(ev)
		case ev.Type == StreamSyscallEvent && onEvent != nil:
			var sew SyscallEventWire
			if err := json.Unmarshal(ev.Payload, &sew); err == nil {
				onEvent(sew)
			}
		}
	}
	return c.streamLost()
}

// streamError turns a StreamError event into an error.
func streamError(ev StreamEvent) error {
	var ep ErrorPayload
	_ = json.Unmarshal(ev.Payload, &ep)
	return fmt.Errorf("ipc: %s", ep.Message)
}

// streamLost explains why a stream ended without its final event. A client that
// closed the connection itself did not lose anything.
func (c *Client) streamLost() error {
	err := c.scanner.Err()
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("ipc: read stream: %w", err)
	}
	return errors.New("connection to the daemon was lost")
}

// AttachLog streams LogEntries from the specified process.
// The onEntry callback is called for each LogEntryWire. Blocks until the stream ends.
func (c *Client) AttachLog(pid types.PID, onEntry func(LogEntryWire)) error {
	if err := c.sendRequest(MethodAttachLog, AttachLogRequest{PID: pid}); err != nil {
		return err
	}

	if !c.scanner.Scan() {
		return fmt.Errorf("ipc: no attach_log response")
	}
	var resp Response
	if err := json.Unmarshal(c.scanner.Bytes(), &resp); err != nil {
		return fmt.Errorf("ipc: unmarshal attach_log response: %w", err)
	}
	if !resp.OK {
		msg := "attach failed"
		if resp.Error != nil {
			msg = resp.Error.Message
		}
		return fmt.Errorf("ipc: %s", msg)
	}

	for c.scanner.Scan() {
		var ev StreamEvent
		if err := json.Unmarshal(c.scanner.Bytes(), &ev); err != nil {
			continue
		}

		switch {
		case ev.Type == StreamEOF:
			return nil
		case ev.Type == StreamLogEntry && onEntry != nil:
			var lew LogEntryWire
			if err := json.Unmarshal(ev.Payload, &lew); err == nil {
				onEntry(lew)
			}
		}
	}
	return c.streamLost()
}

// Shutdown requests the daemon to shut down gracefully.
func (c *Client) Shutdown() error {
	_, err := c.call(MethodShutdown, nil)
	return err
}

// AnswerUser sends an answer for a pending ask_user request.
// Uses a separate connection to avoid interfering with the spawn stream.
func AnswerUser(socketPath string, requestID string, answers json.RawMessage) error {
	client, err := Dial(socketPath)
	if err != nil {
		return fmt.Errorf("dial for answer_user: %w", err)
	}
	defer client.Close()

	_, err = client.call(MethodAnswerUser, AnswerUserRequest{
		RequestID: requestID,
		Answers:   answers,
	})
	return err
}

// RecordStart starts execution recording for a process.
// Returns the recording ID.
func (c *Client) RecordStart(pid types.PID) (string, error) {
	resp, err := c.call(MethodRecordStart, RecordStartRequest{PID: pid})
	if err != nil {
		return "", err
	}
	var rr RecordStartResponse
	if err := json.Unmarshal(resp.Payload, &rr); err != nil {
		return "", fmt.Errorf("ipc: unmarshal record_start: %w", err)
	}
	return rr.RecordID, nil
}

// RecordStop stops execution recording for a process.
// Returns the number of events captured.
func (c *Client) RecordStop(pid types.PID) (uint64, error) {
	resp, err := c.call(MethodRecordStop, RecordStopRequest{PID: pid})
	if err != nil {
		return 0, err
	}
	var rr RecordStopResponse
	if err := json.Unmarshal(resp.Payload, &rr); err != nil {
		return 0, fmt.Errorf("ipc: unmarshal record_stop: %w", err)
	}
	return rr.EventCount, nil
}

// RecordList returns metadata for all recording sessions.
func (c *Client) RecordList() ([]RecordMetadataWire, error) {
	resp, err := c.call(MethodRecordList, nil)
	if err != nil {
		return nil, err
	}
	var rr RecordListResponse
	if err := json.Unmarshal(resp.Payload, &rr); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal record_list: %w", err)
	}
	return rr.Records, nil
}

// ReplayLoad loads a recording's metadata for replay.
func (c *Client) ReplayLoad(recordID string) (*ReplayLoadResponse, error) {
	resp, err := c.call(MethodReplayLoad, ReplayLoadRequest{RecordID: recordID})
	if err != nil {
		return nil, err
	}
	var rr ReplayLoadResponse
	if err := json.Unmarshal(resp.Payload, &rr); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal replay_load: %w", err)
	}
	return &rr, nil
}

// AttachGdb attaches to a process for interactive debugging, receiving both
// syscall events and log entries via a unified stream. Returns the initial
// process metadata snapshot. The onEvent callback is called for each GdbEvent
// in a background goroutine.
//
// AttachGdb waits for the event stream to end naturally (EOF from server).
// If the stream does not end within a short window, it returns immediately
// so the caller can interact with the session (e.g., call SendDetach).
func (c *Client) AttachGdb(pid types.PID, onEvent func(GdbEvent)) (*AttachGdbResponse, error) {
	if err := c.sendRequest(MethodAttachGdb, AttachGdbRequest{PID: pid}); err != nil {
		return nil, err
	}

	if !c.scanner.Scan() {
		return nil, fmt.Errorf("ipc: no attach_gdb response")
	}
	var resp Response
	if err := json.Unmarshal(c.scanner.Bytes(), &resp); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal attach_gdb response: %w", err)
	}
	if !resp.OK {
		msg := "attach failed"
		if resp.Error != nil {
			msg = resp.Error.Message
		}
		return nil, fmt.Errorf("ipc: %s", msg)
	}

	var info AttachGdbResponse
	if err := json.Unmarshal(resp.Payload, &info); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal attach_gdb payload: %w", err)
	}

	// Stream events in background goroutine
	done := make(chan struct{})
	go func() {
		defer close(done)
		for c.scanner.Scan() {
			var ev GdbEvent
			if err := json.Unmarshal(c.scanner.Bytes(), &ev); err != nil {
				continue
			}

			if ev.Type == StreamEOF {
				break
			}

			if onEvent != nil {
				onEvent(ev)
			}
		}
	}()

	// Wait for the stream to end, or return early for interactive sessions.
	// Short-lived streams (process exit, channel close) complete before the
	// timeout and all events are guaranteed delivered. Long-lived streams
	// (interactive attach) return after the timeout to allow SendDetach calls.
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
	}

	return &info, nil
}

// SendDetach sends a detach request to the server for the given PID.
// This opens a separate connection to send the detach command, which
// triggers server-side EOF on the attach stream and unblocks AttachGdb.
func (c *Client) SendDetach(pid types.PID) error {
	detachConn, err := DialTimeout(c.socketPath, 3*time.Second)
	if err != nil {
		return fmt.Errorf("ipc: detach dial: %w", err)
	}
	defer detachConn.Close()
	_, err = detachConn.call(MethodDetachGdb, DetachGdbRequest{PID: pid})
	return err
}

// SendGdbCommand sends a gdb command to a process via a separate connection.
// This allows sending commands (break, delete, continue, info) while the
// gdb attach event stream remains active on the primary connection.
func (c *Client) SendGdbCommand(pid types.PID, command string, args []string) (*GdbCommandResponse, error) {
	cmdConn, err := DialTimeout(c.socketPath, 3*time.Second)
	if err != nil {
		return nil, fmt.Errorf("ipc: gdb_command dial: %w", err)
	}
	defer cmdConn.Close()
	resp, err := cmdConn.call(MethodGdbCommand, GdbCommandRequest{PID: pid, Command: command, Args: args})
	if err != nil {
		return nil, err
	}
	var gcr GdbCommandResponse
	if err := json.Unmarshal(resp.Payload, &gcr); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal gdb_command response: %w", err)
	}
	return &gcr, nil
}

// call sends a request and reads a single response.
func (c *Client) call(method Method, payload any) (*Response, error) {
	if err := c.sendRequest(method, payload); err != nil {
		return nil, err
	}
	return c.readResponse()
}

func (c *Client) sendRequest(method Method, payload any) error {
	var rawPayload json.RawMessage
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("ipc: marshal payload: %w", err)
		}
		rawPayload = data
	}
	req := Request{Method: method, Payload: rawPayload}
	enc := json.NewEncoder(c.conn)
	if err := enc.Encode(req); err != nil {
		return fmt.Errorf("ipc: send request: %w", err)
	}
	return nil
}

func (c *Client) readResponse() (*Response, error) {
	if !c.scanner.Scan() {
		if err := c.scanner.Err(); err != nil {
			return nil, fmt.Errorf("ipc: read response: %w", err)
		}
		return nil, fmt.Errorf("ipc: connection closed")
	}
	var resp Response
	if err := json.Unmarshal(c.scanner.Bytes(), &resp); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal response: %w", err)
	}
	if !resp.OK {
		msg := "request failed"
		if resp.Error != nil {
			msg = fmt.Sprintf("[%s] %s", resp.Error.Code, resp.Error.Message)
		}
		return nil, fmt.Errorf("ipc: %s", msg)
	}
	return &resp, nil
}

// --- Intent Client Methods ---

// ApplyIntentAndWatch sends an apply_intent request and streams events.
func (c *Client) ApplyIntentAndWatch(req ApplyIntentRequest, onEvent func(StreamEvent)) (*ApplyIntentResponse, error) {
	if err := c.sendRequest(MethodApplyIntent, req); err != nil {
		return nil, err
	}

	resp, err := c.readResponse()
	if err != nil {
		return nil, err
	}

	var applyResp ApplyIntentResponse
	if err := json.Unmarshal(resp.Payload, &applyResp); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal apply_intent response: %w", err)
	}

	for c.scanner.Scan() {
		var ev StreamEvent
		if err := json.Unmarshal(c.scanner.Bytes(), &ev); err != nil {
			continue
		}
		if onEvent != nil {
			onEvent(ev)
		}
		if ev.Type == StreamIntentComplete || ev.Type == StreamError {
			break
		}
	}

	return &applyResp, nil
}

// ConfirmIntent sends a confirmation for an intent awaiting confirmation.
func (c *Client) ConfirmIntent(intentID string, confirm bool) error {
	req := Request{
		Method:  MethodIntentConfirm,
		Payload: marshalPayload(IntentConfirmRequest{IntentID: intentID, Confirm: confirm}),
	}
	enc := json.NewEncoder(c.conn)
	return enc.Encode(req)
}

// IntentStatus queries the status of an intent or all active intents.
func (c *Client) IntentStatus(intentID string) (*IntentStatusResponse, error) {
	resp, err := c.call(MethodIntentStatus, IntentStatusRequest{IntentID: intentID})
	if err != nil {
		return nil, err
	}
	var statusResp IntentStatusResponse
	if err := json.Unmarshal(resp.Payload, &statusResp); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal intent_status response: %w", err)
	}
	return &statusResp, nil
}

// ApplyIncrementalIntent sends an incremental update to an existing intent.
func (c *Client) ApplyIncrementalIntent(req ApplyIncrementalIntentRequest) (*ApplyIncrementalIntentResponse, error) {
	resp, err := c.call(MethodApplyIncrementalIntent, req)
	if err != nil {
		return nil, err
	}
	var result ApplyIncrementalIntentResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal apply_incremental_intent response: %w", err)
	}
	return &result, nil
}

// IntentList queries all intents (active + completed).
func (c *Client) IntentList() (*IntentStatusResponse, error) {
	resp, err := c.call(MethodIntentList, nil)
	if err != nil {
		return nil, err
	}
	var statusResp IntentStatusResponse
	if err := json.Unmarshal(resp.Payload, &statusResp); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal intent_list response: %w", err)
	}
	return &statusResp, nil
}

// GetStepDetail returns the full prompt and step detail for a specific process step (Story 27.2).
func (c *Client) GetStepDetail(pid types.PID, step int) (*GetStepDetailResponse, error) {
	resp, err := c.call(MethodGetStepDetail, GetStepDetailRequest{PID: pid, Step: step})
	if err != nil {
		return nil, err
	}
	var result GetStepDetailResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal get_step_detail: %w", err)
	}
	return &result, nil
}

// SpawnDetached sends a spawn request and returns the PID without watching events.
// The process runs in the daemon; events are not consumed.
func (c *Client) SpawnDetached(req SpawnRequest) (types.PID, error) {
	if err := c.sendRequest(MethodSpawn, req); err != nil {
		return 0, err
	}

	if !c.scanner.Scan() {
		return 0, fmt.Errorf("ipc: no initial spawn response")
	}
	var resp Response
	if err := json.Unmarshal(c.scanner.Bytes(), &resp); err != nil {
		return 0, fmt.Errorf("ipc: unmarshal spawn response: %w", err)
	}
	if !resp.OK {
		msg := "spawn failed"
		if resp.Error != nil {
			msg = resp.Error.Message
		}
		return 0, fmt.Errorf("ipc: %s", msg)
	}

	var sr SpawnResponse
	if err := json.Unmarshal(resp.Payload, &sr); err != nil {
		return 0, fmt.Errorf("ipc: unmarshal spawn payload: %w", err)
	}
	return sr.PID, nil
}

// GetStepDetailByUUID returns the full prompt and step detail for a specific process step by UUID (Story 28.3).
func (c *Client) GetStepDetailByUUID(uuid string, step int) (*GetStepDetailResponse, error) {
	resp, err := c.call(MethodGetStepDetail, GetStepDetailRequest{UUID: uuid, Step: step})
	if err != nil {
		return nil, err
	}
	var result GetStepDetailResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal get_step_detail: %w", err)
	}
	return &result, nil
}

// ListSteps returns step summaries for a process (Story 27.3).
// If afterStep > 0, only steps after that step number are returned.
func (c *Client) ListSteps(pid types.PID, afterStep int) (*ListStepsResponse, error) {
	resp, err := c.call(MethodListSteps, ListStepsRequest{PID: pid, AfterStep: afterStep})
	if err != nil {
		return nil, err
	}
	var result ListStepsResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal list_steps: %w", err)
	}
	return &result, nil
}

// ListStepsByUUID returns step summaries for a process by UUID (Story 28.3).
func (c *Client) ListStepsByUUID(uuid string, afterStep int) (*ListStepsResponse, error) {
	resp, err := c.call(MethodListSteps, ListStepsRequest{UUID: uuid, AfterStep: afterStep})
	if err != nil {
		return nil, err
	}
	var result ListStepsResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal list_steps: %w", err)
	}
	return &result, nil
}

// ListStepsPaged returns a paginated slice of step summaries (Story 72.2 AC1).
// Offset/Limit apply to the deduped view after afterStep filtering.
// Limit<=0 = full set (same as ListSteps/ListStepsByUUID).
func (c *Client) ListStepsPaged(pid types.PID, uuid string, afterStep, offset, limit int) (*ListStepsResponse, error) {
	resp, err := c.call(MethodListSteps, ListStepsRequest{PID: pid, UUID: uuid, AfterStep: afterStep, Offset: offset, Limit: limit})
	if err != nil {
		return nil, err
	}
	var result ListStepsResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal list_steps: %w", err)
	}
	return &result, nil
}

// Lineage returns the differentiation lineage for the given PID.
func (c *Client) Lineage(pid types.PID) (*LineageResponse, error) {
	resp, err := c.call(MethodLineage, LineageRequest{PID: pid})
	if err != nil {
		return nil, err
	}
	var result LineageResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal lineage response: %w", err)
	}
	return &result, nil
}

// ProviderStatus returns the health status of all registered providers.
func (c *Client) ProviderStatus() ([]ProviderStatusWire, error) {
	resp, err := c.call(MethodProviderStatus, nil)
	if err != nil {
		return nil, err
	}
	var pr ProviderStatusResponse
	if err := json.Unmarshal(resp.Payload, &pr); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal provider_status: %w", err)
	}
	return pr.Providers, nil
}

// ReputationStatus returns reputation summaries for the specified agent or all agents.
func (c *Client) ReputationStatus(agentName string) (*ReputationStatusResponse, error) {
	resp, err := c.call(MethodReputationStatus, ReputationStatusRequest{AgentName: agentName})
	if err != nil {
		return nil, err
	}
	var result ReputationStatusResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal reputation_status: %w", err)
	}
	return &result, nil
}

// SynergyList returns the skill combination matrix summaries (Story 21.5).
func (c *Client) SynergyList() (*SynergyListResponse, error) {
	resp, err := c.call(MethodSynergyList, SynergyListRequest{})
	if err != nil {
		return nil, err
	}
	var result SynergyListResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal synergy_list: %w", err)
	}
	return &result, nil
}

// ImmuneStatus returns the immune daemon status and behavior profiles (Story 22.1).
func (c *Client) ImmuneStatus() (*ImmuneStatusResponse, error) {
	resp, err := c.call(MethodImmuneStatus, ImmuneStatusRequest{})
	if err != nil {
		return nil, err
	}
	var result ImmuneStatusResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal immune_status: %w", err)
	}
	return &result, nil
}

// ImmuneResume resumes a suspended process and clears its alert (Story 22.2).
func (c *Client) ImmuneResume(pid uint64) (*ImmuneResumeResponse, error) {
	resp, err := c.call(MethodImmuneResume, ImmuneResumeRequest{PID: pid})
	if err != nil {
		return nil, err
	}
	var result ImmuneResumeResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal immune_resume: %w", err)
	}
	return &result, nil
}

// ImmuneForget removes threat signatures from the immune threat memory
// (IN-3 F3). Pass all=true to clear everything, or a template (optionally
// narrowed by metric) to remove matching signatures.
func (c *Client) ImmuneForget(template, metric string, all bool) (*ImmuneForgetResponse, error) {
	resp, err := c.call(MethodImmuneForget, ImmuneForgetRequest{Template: template, Metric: metric, All: all})
	if err != nil {
		return nil, err
	}
	var result ImmuneForgetResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal immune_forget: %w", err)
	}
	return &result, nil
}

// SimilarityQuery returns similar agents for the given agent (Story 22.4).
func (c *Client) SimilarityQuery(agentName string, minScore float64) (*SimilarityQueryResponse, error) {
	resp, err := c.call(MethodSimilarityQuery, SimilarityQueryRequest{AgentName: agentName, MinScore: minScore})
	if err != nil {
		return nil, err
	}
	var result SimilarityQueryResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal similarity_query: %w", err)
	}
	return &result, nil
}

// TopologyQuery returns the collaboration topology (Story 22.5).
func (c *Client) TopologyQuery() (*TopologyQueryResponse, error) {
	resp, err := c.call(MethodTopologyQuery, TopologyQueryRequest{})
	if err != nil {
		return nil, err
	}
	var result TopologyQueryResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal topology_query: %w", err)
	}
	return &result, nil
}

// GetProcDetail returns full process detail including env, skills, FD table, context stats (Story 27.6).
func (c *Client) GetProcDetail(pid types.PID, uuid ...string) (*GetProcDetailResponse, error) {
	req := GetProcDetailRequest{PID: pid}
	if len(uuid) > 0 {
		req.UUID = uuid[0]
	}
	resp, err := c.call(MethodGetProcDetail, req)
	if err != nil {
		return nil, err
	}
	var result GetProcDetailResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal get_proc_detail: %w", err)
	}
	return &result, nil
}

// ListEvents returns persisted syscall events from disk for a process.
func (c *Client) ListEvents(pid types.PID, uuid string) ([]SyscallEventWire, error) {
	resp, err := c.call(MethodListEvents, ListEventsRequest{PID: pid, UUID: uuid})
	if err != nil {
		return nil, err
	}
	var result ListEventsResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal list_events: %w", err)
	}
	return result.Events, nil
}

// ListEventsSince returns the persisted events of the given syscalls that were
// logged after byte offset since, and the offset to continue from. A daemon that
// does not support this returns every event and next 0.
func (c *Client) ListEventsSince(pid types.PID, uuid string, since int64, syscalls []string) (events []SyscallEventWire, next int64, err error) {
	resp, err := c.call(MethodListEvents, ListEventsRequest{PID: pid, UUID: uuid, Incremental: true, SinceOffset: since, Syscalls: syscalls})
	if err != nil {
		return nil, 0, err
	}
	var result ListEventsResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, 0, fmt.Errorf("ipc: unmarshal list_events: %w", err)
	}
	return result.Events, result.NextOffset, nil
}

// ListEventsPaged returns a paginated slice of persisted syscall events plus
// the full-file total (Story 72.2 AC1). Limit<=0 = full set.
func (c *Client) ListEventsPaged(pid types.PID, uuid string, offset, limit int) ([]SyscallEventWire, int, error) {
	resp, err := c.call(MethodListEvents, ListEventsRequest{PID: pid, UUID: uuid, Offset: offset, Limit: limit})
	if err != nil {
		return nil, 0, err
	}
	var result ListEventsResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, 0, fmt.Errorf("ipc: unmarshal list_events: %w", err)
	}
	return result.Events, result.Total, nil
}

// GetRawCapture returns raw LLM request/response records from raw.jsonl for a
// process (Story 56.4 · CAP-3 单一数据后端). step=0 取全部，step>0 取单条。
// uuid 非空时覆盖 PID 解析以直接定位已 reaped 进程。
func (c *Client) GetRawCapture(pid types.PID, uuid string, step int) (*GetRawCaptureResponse, error) {
	resp, err := c.call(MethodGetRawCapture, GetRawCaptureRequest{PID: pid, UUID: uuid, Step: step})
	if err != nil {
		return nil, err
	}
	var result GetRawCaptureResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal get_raw_capture: %w", err)
	}
	return &result, nil
}

// StreamRawCapture calls fn for each raw capture record of a process, in order, and
// returns how many malformed lines were skipped. Unlike GetRawCapture it works for
// recordings of any size. step > 0 selects that step only.
func (c *Client) StreamRawCapture(pid types.PID, uuid string, step int, fn func(vfs.RawCapture)) (parseErrors int, err error) {
	resp, err := c.call(MethodGetRawCapture, GetRawCaptureRequest{PID: pid, UUID: uuid, Step: step, Stream: true})
	if err != nil {
		return 0, err
	}
	if len(resp.Payload) > 0 {
		// Everything in one answer: a single step, no recording, or a daemon that
		// does not know Stream.
		var all GetRawCaptureResponse
		if err := json.Unmarshal(resp.Payload, &all); err != nil {
			return 0, fmt.Errorf("ipc: unmarshal get_raw_capture: %w", err)
		}
		for _, rec := range all.Records {
			fn(rec)
		}
		return all.ParseErrors, nil
	}
	for c.scanner.Scan() {
		var ev StreamEvent
		if err := json.Unmarshal(c.scanner.Bytes(), &ev); err != nil {
			return 0, fmt.Errorf("ipc: unmarshal raw capture event: %w", err)
		}
		switch ev.Type {
		case StreamEOF:
			var end GetRawCaptureResponse
			_ = json.Unmarshal(ev.Payload, &end)
			return end.ParseErrors, nil
		case StreamError:
			return 0, streamError(ev)
		case StreamRawCapture:
			var rec vfs.RawCapture
			if err := json.Unmarshal(ev.Payload, &rec); err != nil {
				return 0, fmt.Errorf("ipc: unmarshal raw capture: %w", err)
			}
			fn(rec)
		}
	}
	return 0, c.streamLost()
}

// GetRawCapturePaged returns a paginated slice of raw capture records (Story
// 72.2 AC1). Step>0 takes priority — pagination is not applied in that case.
// Limit<=0 = full set.
func (c *Client) GetRawCapturePaged(pid types.PID, uuid string, step, offset, limit int) (*GetRawCaptureResponse, error) {
	resp, err := c.call(MethodGetRawCapture, GetRawCaptureRequest{PID: pid, UUID: uuid, Step: step, Offset: offset, Limit: limit})
	if err != nil {
		return nil, err
	}
	var result GetRawCaptureResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal get_raw_capture: %w", err)
	}
	return &result, nil
}

// TraceList returns all trace summaries (Story 27.9).
func (c *Client) TraceList() ([]TraceSummaryWire, error) {
	resp, err := c.call(MethodTraceList, nil)
	if err != nil {
		return nil, err
	}
	var result TraceListResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal trace_list: %w", err)
	}
	return result.Traces, nil
}

// TraceTree returns the span tree for a given trace ID (Story 27.9).
func (c *Client) TraceTree(traceID string) (*SpanTreeWire, error) {
	resp, err := c.call(MethodTraceTree, TraceTreeRequest{TraceID: traceID})
	if err != nil {
		return nil, err
	}
	var result TraceTreeResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal trace_tree: %w", err)
	}
	return result.Tree, nil
}

func marshalPayload(v any) json.RawMessage {
	data, _ := json.Marshal(v)
	return data
}

// HeartbeatStatus returns the heartbeat monitor status from the daemon (Story 30.6).
func (c *Client) HeartbeatStatus() (*HeartbeatStatusResponse, error) {
	resp, err := c.call(MethodHeartbeatStatus, HeartbeatStatusRequest{})
	if err != nil {
		return nil, err
	}
	var result HeartbeatStatusResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal heartbeat_status: %w", err)
	}
	return &result, nil
}

// Compact triggers manual context compaction for a running process (Story 31.2).
func (c *Client) Compact(pid types.PID, instructions string) (*CompactResponse, error) {
	resp, err := c.call(MethodCompact, CompactRequest{PID: pid, CustomInstructions: instructions})
	if err != nil {
		return nil, err
	}
	var result CompactResponse
	if err := json.Unmarshal(resp.Payload, &result); err != nil {
		return nil, fmt.Errorf("ipc: unmarshal compact: %w", err)
	}
	return &result, nil
}
