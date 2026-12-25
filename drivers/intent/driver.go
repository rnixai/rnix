package intentdriver

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/rnixai/rnix/intent"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

var _ vfs.ToolDescriptor = (*IntentDriver)(nil)
var _ vfs.CallerProviderAware = (*IntentFile)(nil)
var _ vfs.LLMOpenerAware = (*IntentFile)(nil)
var _ vfs.ProjectConfigAware = (*IntentFile)(nil)
var _ vfs.CallerProcessInfoAware = (*IntentFile)(nil)

// IntentDriver provides VFS device access to the intent management system.
type IntentDriver struct {
	manager *intent.Manager

	// CallerUUID resolves the UUID of a calling process. Optional: without it an
	// interrupted intent is only continued through its ID.
	CallerUUID func(pid types.PID) string

	// ApprovePlan is asked before a decomposed intent is confirmed. An error means
	// that the user did not agree. Optional: without it every plan is approved.
	ApprovePlan func(ctx context.Context, caller types.PID, tree *intent.IntentTree) error
}

// ConfirmPlanPrefix marks the intent of a process whose plans the user wants to
// approve ('rnix apply' in a terminal, without --yes).
const ConfirmPlanPrefix = "[CONFIRM_PLAN]"

func NewDriver(mgr *intent.Manager) *IntentDriver {
	return &IntentDriver{manager: mgr}
}

func (d *IntentDriver) ToolDefs() []vfs.ToolDef {
	return []vfs.ToolDef{
		{
			Name:              "IntentDecompose",
			Description:       loadPrompt("intent_decompose"),
			IsReadOnly:        false,
			IsConcurrencySafe: true,
			IsDestructive:     false,
			ShouldDefer:       true,
			SearchHint:        "intent decompose plan task goal",
			MaxResultTokens:   16384,
			Subpath:           "/decompose",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"intent": map[string]any{
						"type":        "string",
						"description": "High-level intent description",
					},
					"model": map[string]any{
						"type":        "string",
						"description": "LLM model name (optional)",
					},
					"provider": map[string]any{
						"type":        "string",
						"description": "LLM provider name (optional, overrides default)",
					},
					"auto_start": map[string]any{
						"type":        "boolean",
						"description": "If true, automatically confirm + execute after a successful decompose, blocking until the whole intent tree finishes; suitable for [AUTO_CONFIRM] flows, avoiding subsequent manual IntentConfirm/IntentExecute calls. Note: orchestration runs synchronously inside the daemon, so sub-tasks that restart the daemon (e.g. rnix daemon stop/restart) may interrupt the orchestration itself — the system intercepts such cases on a best-effort basis by literal matching, but not exhaustively (it can be bypassed via Bash); move such work outside the orchestration",
					},
				},
				"required": []string{"intent"},
			},
		},
		{
			Name:              "IntentStatus",
			Description:       loadPrompt("intent_status"),
			IsReadOnly:        true,
			IsConcurrencySafe: true,
			IsDestructive:     false,
			ShouldDefer:       false,
			SearchHint:        "intent status query",
			MaxResultTokens:   4096,
			Subpath:           "/status",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"intent_id": map[string]any{
						"type":        "string",
						"description": "Intent ID (e.g. intent-1)",
					},
				},
				"required": []string{"intent_id"},
			},
		},
		{
			Name:              "IntentConfirm",
			Description:       loadPrompt("intent_confirm"),
			IsReadOnly:        false,
			IsConcurrencySafe: true,
			IsDestructive:     false,
			ShouldDefer:       false,
			SearchHint:        "intent confirm approve",
			MaxResultTokens:   256,
			Subpath:           "/confirm",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"intent_id": map[string]any{
						"type":        "string",
						"description": "Intent ID (e.g. intent-1)",
					},
				},
				"required": []string{"intent_id"},
			},
		},
		{
			Name:              "IntentExecute",
			Description:       loadPrompt("intent_execute"),
			IsReadOnly:        false,
			IsConcurrencySafe: false,
			IsDestructive:     false,
			ShouldDefer:       true,
			SearchHint:        "intent execute run reconcile",
			MaxResultTokens:   4096,
			Subpath:           "/execute",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"intent_id": map[string]any{
						"type":        "string",
						"description": "Intent ID (e.g. intent-1)",
					},
				},
				"required": []string{"intent_id"},
			},
		},
	}
}

// IntentFile implements vfs.VFSFile for /dev/intent via write-then-read semantics.
type IntentFile struct {
	driver         *IntentDriver
	subpath        string
	devicePath     string
	callerProvider string                                       // injected by kernel via CallerProviderAware
	llmOpener      func(provider string) (vfs.VFSFile, error)  // injected by kernel via LLMOpenerAware
	projectConfig  any                                          // injected by kernel via ProjectConfigAware
	callerPID      types.PID                                    // injected by kernel via CallerProcessInfoAware
	callerDepth    int                                          // injected by kernel via CallerProcessInfoAware
	response       []byte
	offset         int
	closed         bool
}

// SetCallerProvider implements vfs.CallerProviderAware.
func (f *IntentFile) SetCallerProvider(provider string) {
	f.callerProvider = provider
}

// SetLLMOpener implements vfs.LLMOpenerAware.
func (f *IntentFile) SetLLMOpener(opener func(provider string) (vfs.VFSFile, error)) {
	f.llmOpener = opener
}

// SetProjectConfig implements vfs.ProjectConfigAware.
func (f *IntentFile) SetProjectConfig(cfg any) {
	f.projectConfig = cfg
}

// SetCallerProcessInfo implements vfs.CallerProcessInfoAware.
func (f *IntentFile) SetCallerProcessInfo(pid types.PID, depth int) {
	f.callerPID = pid
	f.callerDepth = depth
}

func (f *IntentFile) Write(ctx context.Context, data []byte) error {
	if f.closed {
		return &types.DriverError{Op: "Write", Device: f.devicePath, Err: fmt.Errorf("intent file closed"), Code: types.ErrDriver}
	}

	var result any
	var opErr error

	switch f.subpath {
	case "", "/decompose":
		result, opErr = f.handleDecompose(ctx, data)
	case "/status":
		result, opErr = f.handleStatus(data)
	case "/confirm":
		result, opErr = f.handleConfirm(ctx, data)
	case "/execute":
		result, opErr = f.handleExecute(ctx, data)
	default:
		return &types.DriverError{Op: "Write", Device: f.devicePath, Err: fmt.Errorf("unknown subpath %q", f.subpath), Code: types.ErrNotFound}
	}

	if opErr != nil {
		return opErr
	}

	respJSON, err := json.Marshal(result)
	if err != nil {
		return &types.DriverError{Op: "Write", Device: f.devicePath, Err: fmt.Errorf("marshal response: %w", err), Code: types.ErrInternal}
	}
	f.response = respJSON
	f.offset = 0
	return nil
}

// withCallerContext attaches the calling process's LLM opener, project config
// and identity to ctx. Every operation that spawns sub-tasks needs all three:
// without the project config they run in the daemon's startup directory, with no
// project providers, agents or .env.
func (f *IntentFile) withCallerContext(ctx context.Context) context.Context {
	if f.llmOpener != nil {
		ctx = WithLLMOpener(ctx, f.llmOpener)
	}
	if f.projectConfig != nil {
		ctx = WithProjectConfig(ctx, f.projectConfig)
	}
	if f.callerPID > 0 {
		ctx = WithCallerProcessInfo(ctx, CallerProcessInfo{PID: f.callerPID, Depth: f.callerDepth})
	}
	return ctx
}

func (f *IntentFile) handleDecompose(ctx context.Context, data []byte) (*intent.IntentTree, error) {
	var req struct {
		Intent    string `json:"intent"`
		Model     string `json:"model"`
		Provider  string `json:"provider"`
		AutoStart bool   `json:"auto_start"`
		// Set by the kernel only, when it continues an interrupted call.
		ResumeIntentID string `json:"resume_intent_id"`
	}
	if err := json.Unmarshal(data, &req); err != nil {
		return nil, &types.DriverError{Op: "Write", Device: f.devicePath, Err: fmt.Errorf("invalid decompose request: %w", err), Code: types.ErrInvalid}
	}
	if req.ResumeIntentID != "" {
		return f.executeTree(f.withCallerContext(ctx), intent.IntentID(req.ResumeIntentID))
	}
	req.Intent = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(req.Intent), ConfirmPlanPrefix))
	if req.Intent == "" {
		return nil, &types.DriverError{Op: "Write", Device: f.devicePath, Err: fmt.Errorf("intent is required"), Code: types.ErrInvalid}
	}

	provider := req.Provider
	if provider == "" {
		provider = f.callerProvider
	}
	ctx = f.withCallerContext(ctx)
	owner := ""
	if f.driver.CallerUUID != nil && f.callerPID > 0 {
		owner = f.driver.CallerUUID(f.callerPID)
	}
	// A process that was killed in the middle of this call asks again after it is
	// resumed. A second decomposition would do the finished sub-tasks again.
	tree := f.driver.manager.FindInterrupted(owner, req.Intent)
	if tree == nil {
		var err error
		tree, err = f.driver.manager.Apply(ctx, intent.ApplyRequest{
			Intent:    req.Intent,
			Model:     req.Model,
			Provider:  provider,
			OwnerUUID: owner,
		})
		if err != nil {
			return nil, &types.DriverError{Op: "Write", Device: f.devicePath, Err: err, Code: types.ErrDriver}
		}
	}

	// Auto-start chain: when [AUTO_CONFIRM] flow sets auto_start=true, confirm
	// and execute synchronously inside this single tool call. This collapses
	// the LLM's three-step protocol (decompose → confirm → execute) into one
	// reliable call — LLMs (especially DeepSeek/weak models) frequently drop
	// the intent_id parameter on follow-up calls, leaving the reconciler
	// idle. The synchronous Execute waits for all child processes to finish,
	// so the returned tree reflects terminal state (completed or failed).
	if req.AutoStart {
		// Best-effort guard: auto_start runs the orchestration synchronously
		// inside this daemon process, so a sub-task that stops the daemon may
		// interrupt the orchestration. This is a literal-match reminder over the
		// node's free-text intent, not exhaustive enforcement — it can be evaded
		// (e.g. a sub-agent running kill/pkill/socat via Bash, or phrasings
		// the pattern misses). The reliable fix is eval externalization
		// (rnix-eval); see ADR Decision 43.
		if hits := daemonRestartNodes(tree); len(hits) > 0 {
			parts := make([]string, len(hits))
			for i, h := range hits {
				parts[i] = fmt.Sprintf("node %s: %q", h.NodeID, h.Matched)
			}
			return nil, &types.DriverError{Op: "Write", Device: f.devicePath, Code: types.ErrInvalid,
				Err: fmt.Errorf("auto_start intercepted, on a best-effort basis, sub-tasks that restart the daemon (%s): orchestration runs synchronously inside the daemon, and such sub-tasks may interrupt the orchestration itself. Note this is a literal, text-based reminder, not exhaustive interception — sub-tasks can still bypass it via Bash (kill/pkill/socat, etc.); the reliable approach is to move daemon restarts outside the orchestration, or switch to a step-by-step decompose→confirm→execute", strings.Join(parts, "; "))}
		}
		if err := f.approve(ctx, tree); err != nil {
			return nil, err
		}
		if err := f.driver.manager.Confirm(tree.ID); err != nil {
			return nil, &types.DriverError{Op: "Write", Device: f.devicePath, Err: fmt.Errorf("auto_start confirm: %w", err), Code: types.ErrDriver}
		}
		return f.executeTree(ctx, tree.ID)
	}

	return tree, nil
}

// executeTree runs or continues an intent and returns its final state. A failed
// intent is an error.
func (f *IntentFile) executeTree(ctx context.Context, id intent.IntentID) (*intent.IntentTree, error) {
	if err := f.driver.manager.Execute(ctx, id, intent.ReconcilerCallbacks{}); err != nil {
		de := &types.DriverError{Op: "Write", Device: f.devicePath, Err: fmt.Errorf("execute: %w", err), Code: types.ErrDriver}
		if ctx.Err() != nil {
			de.InterruptedIntent = string(id)
		}
		return nil, de
	}
	tree, err := f.driver.manager.Status(id)
	if err != nil {
		return nil, &types.DriverError{Op: "Write", Device: f.devicePath, Err: err, Code: types.ErrDriver}
	}
	if err := f.failedTreeError(tree); err != nil {
		return nil, err
	}
	return tree, nil
}

// failedTreeError returns an error for a tree that ended in failure, else nil.
//
// F2 (assessment integrity): reconciler.Execute returns nil on ANY terminal
// state, including IntentFailed, so a failed tree would otherwise surface as a
// *successful* tool result. The caller (orchestrator) then emits `complete` with
// exit 0, masking child failures (the rnix-eval mcp/hello-mcp "fake success").
// The error is marked FailsParent so the kernel routes it through the
// orchestrator's failedChildren (a Layer-1 child failure) and `rnix apply` exits
// non-zero (spec-exit-code-tool-error-fidelity C8). Intent sub-tasks do NOT flow
// through kernel ActionSpawn/MarkFailedChild on their own.
func (f *IntentFile) failedTreeError(tree *intent.IntentTree) error {
	if tree.State != intent.IntentFailed {
		return nil
	}
	failed := make([]string, 0, len(tree.Nodes))
	for _, node := range tree.Nodes {
		if node.State == intent.IntentFailed {
			failed = append(failed, fmt.Sprintf("%s: %s", node.ID, cmp.Or(node.Error, "failed")))
		}
	}
	sort.Strings(failed)
	return &types.DriverError{Op: "Write", Device: f.devicePath, Code: types.ErrDriver,
		FailsParent: true,
		Err:         fmt.Errorf("intent execution failed: %d of %d sub-task(s) failed [%s]", len(failed), len(tree.Nodes), strings.Join(failed, "; "))}
}

func (f *IntentFile) handleStatus(data []byte) (*intent.IntentTree, error) {
	var req struct {
		IntentID string `json:"intent_id"`
	}
	if err := json.Unmarshal(data, &req); err != nil {
		return nil, &types.DriverError{Op: "Write", Device: f.devicePath, Err: fmt.Errorf("invalid status request: %w", err), Code: types.ErrInvalid}
	}
	if req.IntentID == "" {
		return nil, &types.DriverError{Op: "Write", Device: f.devicePath, Err: fmt.Errorf("intent_id is required"), Code: types.ErrInvalid}
	}

	tree, err := f.driver.manager.Status(intent.IntentID(req.IntentID))
	if err != nil {
		return nil, &types.DriverError{Op: "Write", Device: f.devicePath, Err: err, Code: types.ErrNotFound}
	}
	return tree, nil
}

// approve lets the user decide about a plan that has not been confirmed yet. The
// decision is made here and not left to the calling agent. A plan that was not
// approved fails the caller, so that 'rnix apply' does not report success.
func (f *IntentFile) approve(ctx context.Context, tree *intent.IntentTree) error {
	if f.driver.ApprovePlan == nil || tree.State != intent.IntentAwaitConfirm {
		return nil
	}
	err := f.driver.ApprovePlan(ctx, f.callerPID, tree)
	if err == nil {
		return nil
	}
	return &types.DriverError{Op: "Write", Device: f.devicePath, Code: types.ErrPermission,
		FailsParent: ctx.Err() == nil, // else the caller was paused and will ask again
		Err:         fmt.Errorf("the plan was not approved and nothing was executed: %w. Do not decompose or execute it again; report this and finish", err)}
}

func (f *IntentFile) handleConfirm(ctx context.Context, data []byte) (any, error) {
	var req struct {
		IntentID string `json:"intent_id"`
	}
	if err := json.Unmarshal(data, &req); err != nil {
		return nil, &types.DriverError{Op: "Write", Device: f.devicePath, Err: fmt.Errorf("invalid confirm request: %w", err), Code: types.ErrInvalid}
	}
	if req.IntentID == "" {
		return nil, &types.DriverError{Op: "Write", Device: f.devicePath, Err: fmt.Errorf("intent_id is required"), Code: types.ErrInvalid}
	}

	if tree, err := f.driver.manager.Status(intent.IntentID(req.IntentID)); err == nil {
		if err := f.approve(ctx, tree); err != nil {
			return nil, err
		}
	}
	if err := f.driver.manager.Confirm(intent.IntentID(req.IntentID)); err != nil {
		return nil, &types.DriverError{Op: "Write", Device: f.devicePath, Err: err, Code: types.ErrDriver}
	}
	return map[string]bool{"ok": true}, nil
}

func (f *IntentFile) handleExecute(ctx context.Context, data []byte) (any, error) {
	var req struct {
		IntentID string `json:"intent_id"`
	}
	if err := json.Unmarshal(data, &req); err != nil {
		return nil, &types.DriverError{Op: "Write", Device: f.devicePath, Err: fmt.Errorf("invalid execute request: %w", err), Code: types.ErrInvalid}
	}
	if req.IntentID == "" {
		return nil, &types.DriverError{Op: "Write", Device: f.devicePath, Err: fmt.Errorf("intent_id is required"), Code: types.ErrInvalid}
	}

	// Executing a plan without confirming it first works, so ask here too.
	if tree, err := f.driver.manager.Status(intent.IntentID(req.IntentID)); err == nil {
		if err := f.approve(ctx, tree); err != nil {
			return nil, err
		}
	}
	if _, err := f.executeTree(f.withCallerContext(ctx), intent.IntentID(req.IntentID)); err != nil {
		return nil, err
	}
	return map[string]bool{"ok": true}, nil
}

func (f *IntentFile) Read(length int) ([]byte, error) {
	if f.closed {
		return nil, &types.DriverError{Op: "Read", Device: f.devicePath, Err: fmt.Errorf("intent file closed"), Code: types.ErrDriver}
	}
	if f.response == nil {
		return nil, &types.DriverError{Op: "Read", Device: f.devicePath, Err: fmt.Errorf("no data available: write a request first"), Code: types.ErrDriver}
	}

	remaining := f.response[f.offset:]
	if len(remaining) == 0 {
		return nil, nil
	}
	if length <= 0 || length > len(remaining) {
		length = len(remaining)
	}
	out := make([]byte, length)
	copy(out, remaining[:length])
	f.offset += length
	return out, nil
}

func (f *IntentFile) Close() error {
	if f.closed {
		return &types.DriverError{Op: "Close", Device: f.devicePath, Err: fmt.Errorf("intent file already closed"), Code: types.ErrDriver}
	}
	f.closed = true
	f.response = nil
	f.offset = 0
	return nil
}

func (f *IntentFile) Stat() (vfs.FileStat, error) {
	if f.closed {
		return vfs.FileStat{}, &types.DriverError{Op: "Stat", Device: f.devicePath, Err: fmt.Errorf("intent file closed"), Code: types.ErrDriver}
	}
	return vfs.FileStat{
		Name:       f.devicePath,
		Size:       int64(len(f.response)),
		IsDevice:   true,
		DevicePath: "/dev/intent",
	}, nil
}

var validSubpaths = map[string]bool{
	"":           true,
	"/decompose": true,
	"/status":    true,
	"/confirm":   true,
	"/execute":   true,
}

// FileFactory returns a VFSFileFactory that creates IntentFile instances.
func FileFactory(driver *IntentDriver) vfs.VFSFileFactory {
	return func(subpath string, flags vfs.OpenFlag, workDir string) (vfs.VFSFile, error) {
		if !validSubpaths[subpath] {
			return nil, &types.DriverError{Op: "Open", Device: "/dev/intent" + subpath, Err: fmt.Errorf("unknown subpath %q", subpath), Code: types.ErrNotFound}
		}
		return &IntentFile{
			driver:     driver,
			subpath:    subpath,
			devicePath: "/dev/intent" + subpath,
		}, nil
	}
}
