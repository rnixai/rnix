package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rnixai/rnix/internal/jsonl"
)

// writebackChCap is the buffer size for the writeback job channel.
const writebackChCap = 16

const (
	writebackLLMTimeout   = 60 * time.Second
	writebackDrainTimeout = 5 * time.Second
	writebackMaxTokens    = 2000
)

// LLMCaller abstracts the LLM invocation for writeback extraction.
// Implemented by the daemon layer using DriverRegistry.
type LLMCaller interface {
	Call(ctx context.Context, systemPrompt string, userPrompt string, maxTokens int) (string, error)
}

// SkillWriter abstracts runtime skill creation for writeback suggestions.
// Implemented by skills.SkillManager.
type SkillWriter interface {
	CreateSkill(name, description, allowedTools, body string) error
}

// writebackJob carries the minimal data needed for async knowledge extraction.
type writebackJob struct {
	UUID       string
	StepsDir   string // .rnix/data/steps/<uuid>/
	ProjectDir string // caller's project dir for per-project memory routing (Fix H)
	ExitCode   int
	ExitReason string
}

// NewWritebackJob creates a writebackJob (exported for kernel integration).
func NewWritebackJob(uuid, stepsDir, projectDir string, exitCode int, exitReason string) writebackJob {
	return writebackJob{
		UUID:       uuid,
		StepsDir:   stepsDir,
		ProjectDir: projectDir,
		ExitCode:   exitCode,
		ExitReason: exitReason,
	}
}

// extractionEntry represents a single knowledge entry extracted by the LLM.
type extractionEntry struct {
	Content string `json:"content"`
	Target  string `json:"target"`
}

// extractionResponse is the expected JSON structure from the LLM.
type extractionResponse struct {
	Entries []extractionEntry `json:"entries"`
}

// WritebackWorker consumes writebackJobs asynchronously and extracts
// knowledge from completed process conversations via an auxiliary LLM.
type WritebackWorker struct {
	ch              chan writebackJob
	store           *MemoryStore
	caller          LLMCaller
	cfg             WritebackConfig
	defaultProvider string
	wg              sync.WaitGroup
	startOnce       sync.Once
	submitMu        sync.RWMutex // held for writing while ch is closed
	stopped         bool         // guarded by submitMu
	callerMu        sync.Mutex   // protects caller replacement (for testing)
	recallIndex     *RecallIndex // optional, for incremental index updates (Story 35.4)
	skillWriter     SkillWriter  // optional, for skill suggestions (Story 35.5)
}

// NewWritebackWorker creates a new WritebackWorker.
func NewWritebackWorker(store *MemoryStore, caller LLMCaller, cfg WritebackConfig, defaultProvider string) *WritebackWorker {
	return &WritebackWorker{
		ch:              make(chan writebackJob, writebackChCap),
		store:           store,
		caller:          caller,
		cfg:             cfg,
		defaultProvider: defaultProvider,
	}
}

// Config returns the worker's writeback configuration.
func (w *WritebackWorker) Config() WritebackConfig {
	return w.cfg
}

// SetRecallIndex injects the recall index for incremental updates after knowledge extraction.
func (w *WritebackWorker) SetRecallIndex(ri *RecallIndex) {
	w.recallIndex = ri
}

// SetSkillWriter injects the skill writer for automatic skill suggestions after knowledge extraction.
func (w *WritebackWorker) SetSkillWriter(sw SkillWriter) {
	w.skillWriter = sw
}

// Start launches the background worker goroutine that consumes writeback jobs.
// Idempotent: only the first call spawns the goroutine, so wiring paths that
// cannot know whether the worker is already running may call it safely.
func (w *WritebackWorker) Start() {
	w.startOnce.Do(func() {
		w.wg.Go(func() {
			for job := range w.ch {
				func() {
					defer func() {
						if r := recover(); r != nil {
							log.Printf("[writeback] panic recovered for uuid=%s: %v", job.UUID, r)
						}
					}()
					w.processJob(job)
				}()
			}
		})
	})
}

// Stop closes the job channel and waits for the worker to drain remaining jobs.
// If draining takes longer than writebackDrainTimeout, it returns anyway.
func (w *WritebackWorker) Stop() {
	w.submitMu.Lock()
	if !w.stopped {
		w.stopped = true
		close(w.ch)
	}
	w.submitMu.Unlock()
	done := make(chan struct{})
	go func() {
		w.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(writebackDrainTimeout):
		log.Printf("[writeback] drain timeout, abandoning remaining jobs")
	}
}

// Submit enqueues a writeback job. Non-blocking: if the channel is full or the
// worker has stopped, the job is dropped with a log warning. Processes keep
// finishing while the daemon shuts down, so a late Submit is normal.
func (w *WritebackWorker) Submit(job writebackJob) {
	w.submitMu.RLock()
	defer w.submitMu.RUnlock()
	if w.stopped {
		log.Printf("[writeback] shutting down, dropping job uuid=%s", job.UUID)
		return
	}
	select {
	case w.ch <- job:
	default:
		log.Printf("[writeback] channel full, dropping job uuid=%s", job.UUID)
	}
}

// replaceCaller swaps the LLM caller (used by tests for panic recovery verification).
func (w *WritebackWorker) replaceCaller(caller LLMCaller) {
	w.callerMu.Lock()
	defer w.callerMu.Unlock()
	w.caller = caller
}

// getCaller returns the current LLM caller under lock.
func (w *WritebackWorker) getCaller() LLMCaller {
	w.callerMu.Lock()
	defer w.callerMu.Unlock()
	return w.caller
}

// processJob performs the full knowledge extraction pipeline for one job.
func (w *WritebackWorker) processJob(job writebackJob) {
	// 1. Incremental recall index update (Story 35.4), which needs no LLM
	if w.recallIndex != nil {
		if err := w.recallIndex.IndexProcess(job.UUID, job.StepsDir); err != nil {
			log.Printf("[writeback] recall index update failed uuid=%s: %v", job.UUID, err)
		}
	}

	// 2. Build the extraction prompt from the end of the conversation
	stepsPath := filepath.Join(job.StepsDir, "steps.jsonl")
	userPrompt, err := buildExtractionPrompt(stepsPath)
	if err != nil {
		log.Printf("[writeback] failed to read steps uuid=%s: %v", job.UUID, err)
		return
	}

	// 3. Get LLM caller
	caller := w.getCaller()
	if caller == nil {
		log.Printf("[writeback] no LLM caller available, skipping uuid=%s", job.UUID)
		return
	}

	// 4. Call auxiliary LLM
	ctx, cancel := context.WithTimeout(context.Background(), writebackLLMTimeout)
	defer cancel()

	systemPrompt := loadPromptTemplate("writeback_extract.txt")
	resp, err := caller.Call(ctx, systemPrompt, userPrompt, writebackMaxTokens)
	if err != nil {
		log.Printf("[writeback] LLM call failed uuid=%s: %v", job.UUID, err)
		return
	}

	// 5. Parse structured knowledge entries
	entries, err := parseExtractionResponse(resp)
	if err != nil {
		log.Printf("[writeback] failed to parse LLM response uuid=%s: %v", job.UUID, err)
		return
	}

	// 6. Write each entry to MemoryStore
	written := 0
	for _, entry := range entries {
		target := entry.Target
		if target == "" {
			target = "memory"
		}
		if err := w.store.Add(target, entry.Content, job.ProjectDir); err != nil {
			log.Printf("[writeback] store.Add failed uuid=%s target=%s: %v", job.UUID, target, err)
			// Continue with remaining entries
			continue
		}
		written++
	}
	if written > 0 {
		log.Printf("[writeback] extracted %d knowledge entries from uuid=%s", written, job.UUID)
	}

	// 7. Skill suggestion (Story 35.5)
	if w.skillWriter != nil {
		suggestion := w.analyzeForSkill(stepsPath)
		if suggestion != nil {
			w.suggestSkill(suggestion, job.UUID)
		}
	}
}

// buildExtractionPrompt constructs the user prompt for the auxiliary LLM from
// the recorded steps. Its size is bounded, see transcriptMaxBytes.
func buildExtractionPrompt(stepsPath string) (string, error) {
	transcript, err := readTranscript(stepsPath)
	if err != nil {
		return "", err
	}
	return "## Conversation\n\n" + transcript, nil
}

// parseExtractionResponse parses the LLM response into extraction entries.
// Handles raw JSON, markdown-fenced JSON, and empty/malformed responses.
func parseExtractionResponse(content string) ([]extractionEntry, error) {
	content = strings.TrimSpace(content)
	if content == "" {
		return nil, fmt.Errorf("empty response")
	}

	// Strip markdown code fences if present
	if strings.HasPrefix(content, "```") {
		lines := strings.Split(content, "\n")
		// Remove first line (```json or ```) and last line (```)
		if len(lines) >= 3 {
			end := len(lines) - 1
			for end > 0 && strings.TrimSpace(lines[end]) == "" {
				end--
			}
			if strings.TrimSpace(lines[end]) == "```" {
				lines = lines[1:end]
			} else {
				lines = lines[1:]
			}
			content = strings.Join(lines, "\n")
		}
	}

	content = strings.TrimSpace(content)

	var resp extractionResponse
	if err := json.Unmarshal([]byte(content), &resp); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}

	return resp.Entries, nil
}

// ShouldExtract determines whether a completed process should trigger
// async knowledge extraction. It performs a quick scan of steps.jsonl
// to count tool_call actions.
func ShouldExtract(cfg WritebackConfig, exitCode int, exitReason string, stepsDir string) bool {
	if !cfg.Enabled {
		return false
	}
	if exitCode != 0 {
		return false
	}
	if cfg.RequireSuccess && !strings.Contains(exitReason, "completed") {
		return false
	}
	// Quick scan: count tool_call actions in steps.jsonl
	stepsPath := filepath.Join(stepsDir, "steps.jsonl")
	return countToolCalls(stepsPath, cfg.TriggerThreshold) >= cfg.TriggerThreshold
}

// countToolCalls scans steps.jsonl and counts entries with action == "tool_call",
// stopping at limit: it runs while the process is being reaped, and the file
// can be hundreds of megabytes.
//
// Story 72.1 AC2: the count feeds ShouldExtract's `toolCalls >= TriggerThreshold`
// gate, so an undercount does not merely lose a log line — knowledge extraction
// silently fails to trigger when it should. The former 1 MB scanner limit caused
// exactly that, and the read error was not even checked. The count remains
// best-effort (signature unchanged), but a read failure now leaves a breadcrumb.
func countToolCalls(path string, limit int) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()

	count := 0
	if limit <= 0 {
		return 0
	}
	scanErr := jsonl.Scan(f, path, func(line []byte) error {
		// Lightweight extraction: only parse the "action" field
		var partial struct {
			Action string `json:"action"`
		}
		if json.Unmarshal(line, &partial) == nil && partial.Action == "tool_call" {
			if count++; count >= limit {
				return errEnough
			}
		}
		return nil
	})
	if scanErr != nil && !errors.Is(scanErr, errEnough) {
		log.Printf("[writeback] countToolCalls read error for %s: %v (count may be low: %d)", path, scanErr, count)
	}
	return count
}

// skillSuggestion holds analyzed tool call data for potential skill creation.
type skillSuggestion struct {
	ToolCalls   []string
	UniqueTools map[string]bool
}

// skillSuggestionResponse is the expected JSON from the skill suggestion LLM call.
type skillSuggestionResponse struct {
	Skip         bool   `json:"skip"`
	Name         string `json:"name"`
	Description  string `json:"description"`
	AllowedTools string `json:"allowed_tools"`
	Body         string `json:"body"`
}

// analyzeForSkill checks if a completed process has reusable workflow patterns.
// Returns a skill suggestion if a pattern is detected, nil otherwise.
func (w *WritebackWorker) analyzeForSkill(stepsPath string) *skillSuggestion {
	f, err := os.Open(stepsPath)
	if err != nil {
		return nil
	}
	defer f.Close()

	// Parse steps to extract tool call sequences
	var toolCalls []string
	err = jsonl.Scan(f, stepsPath, func(line []byte) error {
		var step struct {
			Action string `json:"action"`
			Tool   string `json:"tool"`
		}
		if json.Unmarshal(line, &step) == nil && step.Action == "tool_call" && step.Tool != "" {
			toolCalls = append(toolCalls, step.Tool)
		}
		return nil
	})
	if err != nil {
		return nil
	}

	// Check minimum diversity: >= 3 different tool paths
	uniqueTools := make(map[string]bool)
	for _, tc := range toolCalls {
		uniqueTools[tc] = true
	}
	if len(uniqueTools) < 3 {
		return nil
	}

	// Check minimum length: >= 5 total tool calls
	if len(toolCalls) < 5 {
		return nil
	}

	return &skillSuggestion{
		ToolCalls:   toolCalls,
		UniqueTools: uniqueTools,
	}
}

// suggestSkill calls the auxiliary LLM to generate a SKILL.md draft from analyzed tool calls,
// then writes it via SkillWriter after security scanning.
func (w *WritebackWorker) suggestSkill(suggestion *skillSuggestion, uuid string) {
	caller := w.getCaller()
	if caller == nil {
		return
	}

	// Build user prompt with tool call sequence
	var b strings.Builder
	b.WriteString("Tool call sequence:\n")
	for i, tc := range suggestion.ToolCalls {
		fmt.Fprintf(&b, "%d. %s\n", i+1, tc)
	}
	b.WriteString("\nUnique tools used: ")
	tools := make([]string, 0, len(suggestion.UniqueTools))
	for t := range suggestion.UniqueTools {
		tools = append(tools, t)
	}
	slices.Sort(tools)
	b.WriteString(strings.Join(tools, ", "))

	ctx, cancel := context.WithTimeout(context.Background(), writebackLLMTimeout)
	defer cancel()

	systemPrompt := loadPromptTemplate("writeback_skill_suggest.txt")
	resp, err := caller.Call(ctx, systemPrompt, b.String(), writebackMaxTokens)
	if err != nil {
		log.Printf("[writeback] skill suggestion LLM call failed uuid=%s: %v", uuid, err)
		return
	}

	// Parse skill suggestion response
	var skillResp skillSuggestionResponse
	respContent := strings.TrimSpace(resp)
	// Strip markdown code fences if present
	if strings.HasPrefix(respContent, "```") {
		lines := strings.Split(respContent, "\n")
		if len(lines) >= 3 {
			end := len(lines) - 1
			for end > 0 && strings.TrimSpace(lines[end]) == "" {
				end--
			}
			if strings.TrimSpace(lines[end]) == "```" {
				lines = lines[1:end]
			} else {
				lines = lines[1:]
			}
			respContent = strings.Join(lines, "\n")
		}
	}

	if err := json.Unmarshal([]byte(strings.TrimSpace(respContent)), &skillResp); err != nil {
		log.Printf("[writeback] skill suggestion parse failed uuid=%s: %v", uuid, err)
		return
	}

	if skillResp.Skip || skillResp.Name == "" {
		return
	}

	// Security scan before writing
	fullContent := skillResp.Description + "\n" + skillResp.Body
	if result := ScanContent(fullContent); result.Rejected {
		log.Printf("[writeback] skill suggestion security scan rejected uuid=%s: %s", uuid, result.Reason)
		return
	}

	// Write skill via SkillWriter
	if err := w.skillWriter.CreateSkill(skillResp.Name, skillResp.Description, skillResp.AllowedTools, skillResp.Body); err != nil {
		log.Printf("[writeback] skill creation failed uuid=%s: %v", uuid, err)
		return
	}

	log.Printf("[writeback] created skill suggestion %q from uuid=%s", skillResp.Name, uuid)
}
