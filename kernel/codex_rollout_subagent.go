package kernel

// Story 62.4 — Codex multi_agent_v2 subagent reconstruction from rollout files.
//
// Codex `--json` exposes collab_tool_call host activity, but subagent-internal
// function_call/function_call_output frames live only in
// ~/.codex/sessions/YYYY/MM/DD/rollout-*.jsonl. This tracker polls that side
// channel and writes synthetic child ProcInfo + steps/events in the same shape
// as Story 56.6 CLI subagents.

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

var codexRolloutNamespace = uuid.MustParse("62c0d3e0-6240-5a6b-9c0d-000000000624")

var codexRolloutWallTimeRE = regexp.MustCompile(`Wall time:\s*([0-9]+(?:\.[0-9]+)?)\s*seconds`)

const codexRolloutPollInterval = time.Second

var codexRolloutDirForNow = defaultCodexRolloutDir

type codexRolloutRecord struct {
	Timestamp string         `json:"timestamp"`
	Type      string         `json:"type"`
	Payload   map[string]any `json:"payload"`
}

type pendingCodexRolloutTool struct {
	step   int
	name   string
	start  time.Time
	input  string
	callID string
}

type codexRolloutChild struct {
	threadID string
	filePath string
	offset   int64 // read position in filePath, always at the start of a line
	// knownUntil is the size of filePath when a child recorded by an earlier
	// run was found again. Its records up to there are already on disk.
	knownUntil int64

	uuid      string
	createdAt time.Time
	info      vfs.ProcInfo
	sw        *StepWriter
	ew        *EventWriter

	driverStep int
	pending    map[string]*pendingCodexRolloutTool
	finalized  bool
}

type codexRolloutTracker struct {
	k              *KernelImpl
	host           *Process
	baseDir        string
	parentThreadID string
	rolloutDir     string
	dirs           []string               // rolloutDir, then that of each later day
	dirForNow      func(time.Time) string // nil = only rolloutDir

	children     map[string]*codexRolloutChild // keyed by child thread id
	childByFile  map[string]*codexRolloutChild
	rejectedFile map[string]bool // negative cache for unrelated rollout files
	warned       map[string]bool // paths whose read error was logged

	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}
}

func newCodexRolloutTracker(k *KernelImpl, host *Process, baseDir, parentThreadID, rolloutDir string) *codexRolloutTracker {
	return &codexRolloutTracker{
		k:              k,
		host:           host,
		baseDir:        baseDir,
		parentThreadID: parentThreadID,
		rolloutDir:     rolloutDir,
		dirs:           []string{rolloutDir},
		children:       make(map[string]*codexRolloutChild),
		childByFile:    make(map[string]*codexRolloutChild),
		rejectedFile:   make(map[string]bool),
		warned:         make(map[string]bool),
		stopCh:         make(chan struct{}),
		doneCh:         make(chan struct{}),
	}
}

func defaultCodexRolloutDir(now time.Time) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	root := os.Getenv("CODEX_HOME")
	if root == "" {
		root = filepath.Join(home, ".codex")
	}
	return filepath.Join(root, "sessions", now.Format("2006"), now.Format("01"), now.Format("02"))
}

// start polls until stop is called. The thread has only just begun, so its
// subagents do not exist yet.
func (t *codexRolloutTracker) start() {
	_ = t.scanOnce()
	go func() {
		defer close(t.doneCh)
		ticker := time.NewTicker(codexRolloutPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				_ = t.scanOnce()
			case <-t.stopCh:
				_ = t.scanOnce()
				t.finalizeAll()
				return
			}
		}
	}()
}

func (t *codexRolloutTracker) stop() {
	t.stopOnce.Do(func() {
		close(t.stopCh)
		<-t.doneCh
	})
}

func (t *codexRolloutTracker) scanOnce() error {
	if t == nil || t.rolloutDir == "" || t.parentThreadID == "" {
		return nil
	}
	if t.dirForNow != nil {
		// Codex files a rollout under the day its thread began.
		if dir := t.dirForNow(time.Now()); dir != "" && !slices.Contains(t.dirs, dir) {
			t.dirs = append(t.dirs, dir)
		}
	}
	for _, dir := range t.dirs {
		entries, err := os.ReadDir(dir) // sorted by name
		if err != nil {
			t.warnOnce(dir, err)
			continue
		}
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() || !strings.HasPrefix(name, "rollout-") || !strings.HasSuffix(name, ".jsonl") {
				continue
			}
			path := filepath.Join(dir, name)
			if t.rejectedFile[path] {
				continue
			}
			if err := t.scanFile(path); errors.Is(err, errCodexRolloutUnrelated) {
				t.rejectedFile[path] = true
			} else if err != nil {
				t.warnOnce(path, err)
			}
		}
	}
	return nil
}

// warnOnce logs a read error the first time it occurs for path. A missing
// directory is normal: codex creates it with the first thread of the day.
func (t *codexRolloutTracker) warnOnce(path string, err error) {
	if t.warned[path] || errors.Is(err, fs.ErrNotExist) {
		return
	}
	t.warned[path] = true
	log.Printf("[codex-rollout] parent_thread_id=%s: cannot read %s: %v", t.parentThreadID, path, err)
}

var errCodexRolloutUnrelated = errors.New("codex rollout unrelated")

// scanFile processes the lines added to path since the last scan. Codex may be
// in the middle of writing the last one; it is left for the next scan.
func (t *codexRolloutTracker) scanFile(path string) error {
	child := t.childByFile[path]
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	var offset int64
	if child != nil {
		offset = child.offset
		if info, err := f.Stat(); err == nil && info.Size() == offset {
			return nil
		}
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	r := bufio.NewReaderSize(f, 256*1024)
	for {
		line, err := r.ReadBytes('\n')
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		start := offset
		offset += int64(len(line))
		var rec codexRolloutRecord
		parseErr := json.Unmarshal(line, &rec)
		if child == nil {
			// The first line says whose thread this is.
			meta, ok := parseCodexSubagentMeta(rec)
			if parseErr != nil || !ok || meta.parentThreadID != t.parentThreadID {
				return errCodexRolloutUnrelated
			}
			child = t.getOrCreate(meta, path, parseRolloutTimestamp(rec.Timestamp))
			t.childByFile[path] = child
		}
		child.offset = offset
		if parseErr != nil {
			continue
		}
		if start < child.knownUntil {
			switch stringOf(rec.Payload["type"]) {
			case "function_call", "custom_tool_call":
				child.driverStep++
			}
			continue
		}
		t.processRecord(child, rec)
	}
}

type codexSubagentMeta struct {
	threadID       string
	parentThreadID string
	depth          int
	agentPath      string
	nickname       string
}

func parseCodexSubagentMeta(rec codexRolloutRecord) (codexSubagentMeta, bool) {
	if rec.Type != "session_meta" || rec.Payload == nil {
		return codexSubagentMeta{}, false
	}
	source := mapOf(rec.Payload["source"])
	subagent := mapOf(source["subagent"])
	threadSpawn := mapOf(subagent["thread_spawn"])
	parentThreadID := stringOf(threadSpawn["parent_thread_id"])
	if parentThreadID == "" {
		return codexSubagentMeta{}, false
	}
	depth := intOf(threadSpawn["depth"])
	threadID := stringOf(rec.Payload["id"])
	if threadID == "" {
		threadID = stringOf(rec.Payload["thread_id"])
	}
	return codexSubagentMeta{
		threadID:       threadID,
		parentThreadID: parentThreadID,
		depth:          depth,
		agentPath:      stringOf(threadSpawn["agent_path"]),
		nickname:       stringOf(threadSpawn["agent_nickname"]),
	}, true
}

func (t *codexRolloutTracker) getOrCreate(meta codexSubagentMeta, path string, createdAt time.Time) *codexRolloutChild {
	key := meta.threadID
	if key == "" {
		key = path
	}
	if c, ok := t.children[key]; ok {
		return c
	}
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	childUUID := uuid.NewSHA1(codexRolloutNamespace, []byte(t.host.UUID+"\x00"+key)).String()
	intent := meta.nickname
	if intent == "" {
		intent = filepath.Base(meta.agentPath)
	}
	if intent == "." || intent == string(filepath.Separator) {
		intent = meta.agentPath
	}
	if intent == "" {
		intent = "codex subagent"
	}
	info := vfs.ProcInfo{
		PID:        0,
		PPID:       t.host.PID,
		UUID:       childUUID,
		ParentUUID: t.host.UUID,
		Synthetic:  true,
		State:      types.StateRunning,
		Intent:     intent,
		Provider:   t.host.Provider,
		Model:      t.host.Model,
		CreatedAt:  createdAt,
		DriverMeta: map[string]string{
			"codex_thread_id":        meta.threadID,
			"codex_parent_thread_id": meta.parentThreadID,
			"codex_agent_path":       meta.agentPath,
			"codex_agent_nickname":   meta.nickname,
			"codex_rollout_file":     path,
			"codex_depth":            fmt.Sprintf("%d", meta.depth),
		},
	}
	c := &codexRolloutChild{
		threadID:  key,
		filePath:  path,
		uuid:      childUUID,
		createdAt: createdAt,
		info:      info,
		pending:   make(map[string]*pendingCodexRolloutTool),
	}
	t.children[key] = c
	if known := t.k.procHistory.FindByUUID(childUUID); known != nil {
		// A continued thread finds the subagents of its earlier run again.
		c.info = *known
		c.finalized = true
		if st, err := os.Stat(path); err == nil {
			c.knownUntil = st.Size()
		}
		return c
	}
	t.openWriters(c)
	t.k.procHistory.Upsert(info)
	_ = SaveProcInfo(t.baseDir, info)
	return c
}

func (t *codexRolloutTracker) openWriters(c *codexRolloutChild) {
	if t.baseDir == "" {
		return
	}
	if sw, err := NewStepWriter(t.baseDir, c.uuid); err == nil {
		c.sw = sw
	} else {
		log.Printf("[codex-rollout] uuid=%s: NewStepWriter failed: %v", c.uuid, err)
	}
	if ew, err := NewEventWriter(t.baseDir, c.uuid); err == nil {
		c.ew = ew
	} else {
		log.Printf("[codex-rollout] uuid=%s: NewEventWriter failed: %v", c.uuid, err)
	}
}

// reopen continues a subagent that had finished: it can be given more work. It
// stays listed as finished (the history never revives an entry) until the next
// finalize updates its result.
func (t *codexRolloutTracker) reopen(c *codexRolloutChild) {
	c.finalized = false
	c.pending = make(map[string]*pendingCodexRolloutTool)
	t.openWriters(c)
}

func (t *codexRolloutTracker) processRecord(c *codexRolloutChild, rec codexRolloutRecord) {
	if c == nil || rec.Payload == nil {
		return
	}
	ts := parseRolloutTimestamp(rec.Timestamp)
	payloadType := stringOf(rec.Payload["type"])
	if c.finalized {
		switch {
		case rec.Type == "event_msg" && (payloadType == "task_started" || payloadType == "turn_started"),
			rec.Type == "response_item" && (payloadType == "function_call" || payloadType == "custom_tool_call"):
			t.reopen(c)
		default:
			return // what codex writes after the end of a turn
		}
	}
	switch rec.Type {
	case "response_item":
		switch payloadType {
		case "function_call", "custom_tool_call":
			t.processFunctionCall(c, rec.Payload, ts)
		case "function_call_output", "custom_tool_call_output":
			t.processFunctionCallOutput(c, rec.Payload, ts)
		case "message", "reasoning":
			t.writeChildEvent(c, rec.Type, rec.Payload, ts, 0)
		}
	case "event_msg":
		switch payloadType {
		case "task_complete", "turn_complete", "task_completed", "task_failed":
			report := stringOf(rec.Payload["last_agent_message"])
			if report == "" {
				report = stringOf(rec.Payload["message"])
			}
			t.finalize(c, report)
		default:
			t.writeChildEvent(c, payloadType, rec.Payload, ts, 0)
		}
	}
}

func (t *codexRolloutTracker) processFunctionCall(c *codexRolloutChild, payload map[string]any, ts time.Time) {
	c.driverStep++
	name := stringOf(payload["name"])
	callID := stringOf(payload["call_id"])
	input := stringOf(payload["arguments"])
	if input == "" {
		input = stringOf(payload["input"]) // custom_tool_call
	}
	if name == "" {
		name = "function_call"
	}
	p := &pendingCodexRolloutTool{
		step:   c.driverStep,
		name:   name,
		start:  ts,
		input:  input,
		callID: callID,
	}
	if p.start.IsZero() {
		p.start = time.Now()
	}
	if callID != "" {
		c.pending[callID] = p
	}
	t.writeChildEvent(c, "tool_call", map[string]any{
		"type":    "tool_call",
		"content": "started",
		"tool":    name,
		"call_id": callID,
		"args":    input,
		"subtype": "started",
	}, ts, 0)
}

func (t *codexRolloutTracker) processFunctionCallOutput(c *codexRolloutChild, payload map[string]any, ts time.Time) {
	callID := stringOf(payload["call_id"])
	p := c.pending[callID]
	if p == nil {
		c.driverStep++
		p = &pendingCodexRolloutTool{step: c.driverStep, name: "function_call", start: ts, callID: callID}
	}
	result := codexOutputText(payload["output"])
	dur := ts.Sub(p.start)
	if wall, ok := parseCodexWallTime(result); ok {
		dur = wall
	}
	if dur < 0 {
		dur = 0
	}
	summary := driverToolSummary(p.name, p.name, p.input)
	if c.sw != nil {
		_ = c.sw.WriteStep(types.StepRecord{
			Step:         p.step,
			Timestamp:    sinceOrZero(ts, c.createdAt),
			Action:       p.name,
			Summary:      summary,
			ToolPath:     p.name,
			ToolInput:    p.input,
			ToolResult:   result,
			ToolDuration: dur,
		})
	}
	t.writeChildEvent(c, "tool_call", map[string]any{
		"type":    "tool_call",
		"content": "completed",
		"tool":    p.name,
		"call_id": callID,
		"result":  result,
		"subtype": "completed",
	}, ts, dur)
	if callID != "" {
		delete(c.pending, callID)
	}
}

// codexOutputText returns a tool output, which is a string or a list of content
// items.
func codexOutputText(output any) string {
	items, ok := output.([]any)
	if !ok {
		return stringOf(output)
	}
	var parts []string
	for _, item := range items {
		if text := stringOf(mapOf(item)["text"]); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n")
}

func (t *codexRolloutTracker) writeChildEvent(c *codexRolloutChild, evtType string, args map[string]any, ts time.Time, dur time.Duration) {
	if c.ew == nil {
		return
	}
	syscallName := driverEventToSyscall(evtType)
	ev := types.SyscallEvent{
		Timestamp: sinceOrZero(ts, c.createdAt),
		PID:       0,
		Syscall:   syscallName,
		Args:      args,
		Duration:  dur,
	}
	_ = c.ew.WriteEvent(ev)
}

func (t *codexRolloutTracker) finalize(c *codexRolloutChild, report string) {
	if c == nil || c.finalized {
		return
	}
	c.finalized = true
	for _, p := range c.pending {
		if c.sw != nil {
			_ = c.sw.WriteStep(types.StepRecord{
				Step:      p.step,
				Timestamp: sinceOrZero(p.start, c.createdAt),
				Action:    p.name,
				Summary:   driverToolSummary(p.name, p.name, p.input),
				ToolPath:  p.name,
				ToolInput: p.input,
				ToolError: "interrupted",
			})
		}
	}
	c.pending = nil
	if c.sw != nil {
		_ = c.sw.Close()
		c.sw = nil
	}
	if c.ew != nil {
		_ = c.ew.Close()
		c.ew = nil
	}
	c.info.State = types.StateDead
	c.info.DeadAt = time.Now()
	if report != "" {
		c.info.Result = truncateUTF8Bytes(report, maxSubagentResultBytes)
	}
	t.k.procHistory.Upsert(c.info)
	_ = SaveProcInfo(t.baseDir, c.info)
}

func (t *codexRolloutTracker) finalizeAll() {
	for _, c := range t.children {
		t.finalize(c, "")
	}
}

func parseRolloutTimestamp(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	if ts, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return ts
	}
	return time.Time{}
}

func sinceOrZero(ts, base time.Time) time.Duration {
	if ts.IsZero() || base.IsZero() {
		return 0
	}
	d := ts.Sub(base)
	if d < 0 {
		return 0
	}
	return d
}

func parseCodexWallTime(output string) (time.Duration, bool) {
	m := codexRolloutWallTimeRE.FindStringSubmatch(output)
	if len(m) != 2 {
		return 0, false
	}
	seconds, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, false
	}
	return time.Duration(seconds * float64(time.Second)), true
}

func mapOf(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func intOf(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	default:
		return 0
	}
}
