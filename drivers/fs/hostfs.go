// Package fs implements the host filesystem driver for /dev/fs.
package fs

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	rnixctx "github.com/rnixai/rnix/context"
	"github.com/rnixai/rnix/internal/atomicfile"
	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

// HostFSDriver is the driver object for the host filesystem device.
// Implements vfs.ToolDescriptor to describe Read, Write, Edit, Glob, Grep tools.
type HostFSDriver struct{}

// compile-time interface check
var _ vfs.ToolDescriptor = (*HostFSDriver)(nil)

// NewDriver creates a new HostFSDriver instance.
func NewDriver() *HostFSDriver {
	return &HostFSDriver{}
}

// ToolDefs returns tool definitions for the host filesystem device.
func (d *HostFSDriver) ToolDefs() []vfs.ToolDef {
	return []vfs.ToolDef{
		{
			Name:              "Read",
			Description:       loadPrompt("Read"),
			MaxResultTokens:   25000,
			IsReadOnly:        true,
			IsConcurrencySafe: true,
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{
						"type":        "string",
						"description": "File path relative to the working directory",
					},
					"offset": map[string]any{
						"type":        "integer",
						"description": "Line number to start reading from (1-based). Only provide it for large files",
					},
					"limit": map[string]any{
						"type":        "integer",
						"description": "Number of lines to read. Only provide it for large files",
					},
				},
				"required": []string{"path"},
			},
		},
		{
			Name:              "Write",
			Description:       loadPrompt("Write"),
			IsConcurrencySafe: true,
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{
						"type":        "string",
						"description": "File path relative to the working directory",
					},
					"content": map[string]any{
						"type":        "string",
						"description": "Content to write to the file",
					},
				},
				"required": []string{"path", "content"},
			},
		},
		{
			Name:        "Edit",
			Description: loadPrompt("Edit"),
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{
						"type":        "string",
						"description": "File path relative to the working directory",
					},
					"old_string": map[string]any{
						"type":        "string",
						"description": "The exact text to find in the file (must match uniquely)",
					},
					"new_string": map[string]any{
						"type":        "string",
						"description": "The replacement text",
					},
					"replace_all": map[string]any{
						"type":        "boolean",
						"description": "Replace all occurrences (default: false, requires unique match)",
					},
				},
				"required": []string{"path", "old_string", "new_string"},
			},
		},
		{
			Name:              "Glob",
			Description:       loadPrompt("Glob"),
			MaxResultTokens:   5000,
			IsReadOnly:        true,
			IsConcurrencySafe: true,
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pattern": map[string]any{
						"type":        "string",
						"description": "Glob pattern to match (e.g., \"**/*.go\", \"src/**/*.ts\")",
					},
					"path": map[string]any{
						"type":        "string",
						"description": "Directory to search in (default: working directory)",
					},
					"head_limit": map[string]any{
						"type":        "integer",
						"description": "Maximum number of results (default: 100)",
					},
				},
				"required": []string{"pattern"},
			},
		},
		{
			Name:              "Grep",
			Description:       loadPrompt("Grep"),
			MaxResultTokens:   10000,
			IsReadOnly:        true,
			IsConcurrencySafe: true,
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pattern": map[string]any{
						"type":        "string",
						"description": "Regular expression pattern to search for",
					},
					"path": map[string]any{
						"type":        "string",
						"description": "File or directory to search in (default: working directory)",
					},
					"output_mode": map[string]any{
						"type":        "string",
						"enum":        []string{"content", "files_with_matches", "count"},
						"description": "Output format (default: content)",
					},
					"case_insensitive": map[string]any{
						"type":        "boolean",
						"description": "Ignore case when matching",
					},
					"glob": map[string]any{
						"type":        "string",
						"description": "File filter (e.g., \"*.go\", \"*.{ts,tsx}\", \"src/**/*.go\")",
					},
					"context": map[string]any{
						"type":        "integer",
						"description": "Number of context lines around matches (only with output_mode: content)",
					},
					"head_limit": map[string]any{
						"type":        "integer",
						"description": "Maximum number of results",
					},
				},
				"required": []string{"pattern"},
			},
		},
	}
}
func (d *HostFSDriver) FileFactory() vfs.VFSFileFactory {
	return FileFactory()
}

const (
	// maxReadFileTokens is the maximum token count for read_file results.
	maxReadFileTokens = 25000
)

// HostFSFile implements vfs.VFSFile for host filesystem file access.
// Supports two modes:
//   - Read mode (O_RDONLY): wraps an os.File for direct reading.
//   - Command mode (O_WRONLY/O_RDWR): Write→Read pattern for write-file and list-directory operations.
type HostFSFile struct {
	file     *os.File // non-nil in read mode
	path     string   // resolved host path
	workDir  string   // sandbox root for command mode
	mode     vfs.OpenFlag
	response []byte // buffered result in command mode
	closed   bool
}

// writeRequest is the JSON payload for /dev/fs command-mode writes.
type writeRequest struct {
	Content *string `json:"content"` // pointer to distinguish absent from empty string
	Op      string  `json:"op"`      // "read", "edit", "glob", "grep"

	// read fields
	Offset int `json:"offset"` // first line, 1-based (0 = 1)
	Limit  int `json:"limit"`  // number of lines (0 = as many as fit)

	// edit_file fields
	OldString  *string `json:"old_string"`  // exact match to find
	NewString  *string `json:"new_string"`  // replacement text
	ReplaceAll bool    `json:"replace_all"` // replace all occurrences (default: first only)

	// glob fields
	Pattern   string `json:"pattern"`    // glob pattern (e.g. "**/*.go")
	HeadLimit int    `json:"head_limit"` // max results (0 = default)

	// grep fields
	// Pattern is shared with glob
	Path            string `json:"path"`             // search scope (file or dir)
	OutputMode      string `json:"output_mode"`      // "files_with_matches", "content", "count"
	CaseInsensitive bool   `json:"case_insensitive"` // ignore case
	Context         int    `json:"context"`           // context lines around match
	Glob            string `json:"glob"`              // file name filter
}

// Read reads up to length bytes from the file (read mode) or returns
// buffered command results (command mode).
func (f *HostFSFile) Read(length int) ([]byte, error) {
	if f.closed {
		return nil, fmt.Errorf("read from closed hostfs file: %s", f.path)
	}

	// Command mode: return buffered response from Write.
	if f.mode != vfs.O_RDONLY {
		if f.response == nil {
			return nil, &types.DriverError{
				Op: "Read", Device: "/dev/fs", Err: fmt.Errorf("no result: write a command first"), Code: types.ErrDriver,
			}
		}
		data := f.response
		f.response = nil // one-shot read
		return data, nil
	}

	// Read mode: delegate to underlying os.File.
	var data []byte
	var readErr error
	if length <= 0 {
		data, readErr = io.ReadAll(f.file)
	} else {
		buf := make([]byte, length)
		n, err := io.ReadAtLeast(f.file, buf, 1)
		if err != nil && err != io.ErrUnexpectedEOF {
			return nil, err
		}
		data = buf[:n]
		readErr = nil
	}
	if readErr != nil {
		return nil, readErr
	}

	// Apply token-based truncation for read_file results.
	content := string(data)
	truncated, didTruncate := rnixctx.TruncateResult(content, maxReadFileTokens)
	if didTruncate {
		originalTokens := rnixctx.EstimateTokens(content)
		shownTokens := rnixctx.EstimateTokens(truncated)
		nextLine := strings.Count(truncated, "\n") + 1

		var overflowPath string
		if f.workDir != "" {
			overflowPath, _ = rnixctx.WriteOverflow(content, f.workDir)
		}

		truncated += rnixctx.FormatTruncationNotice(originalTokens, shownTokens, overflowPath)
		// The last shown line may be cut, so continue with it.
		truncated += fmt.Sprintf("\n[Continue with offset=%d]", nextLine)
		return []byte(truncated), nil
	}

	return data, nil
}

// Write executes a filesystem command in command mode.
// Accepts JSON: {"content": "..."} to write a file, or {"op": "read"|"edit"|"glob"|"grep"} for other operations.
func (f *HostFSFile) Write(_ context.Context, data []byte) error {
	if f.closed {
		return fmt.Errorf("write to closed hostfs file: %s", f.path)
	}
	if f.mode == vfs.O_RDONLY {
		return &types.DriverError{Op: "Write", Device: "/dev/fs" + f.path, Err: fmt.Errorf("read-only mode"), Code: types.ErrPermission}
	}

	var req writeRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return &types.DriverError{Op: "Write", Device: "/dev/fs", Err: fmt.Errorf("invalid JSON payload: %w", err), Code: types.ErrDriver}
	}

	switch {
	case req.Op == "read":
		return f.execRead(req)
	case req.Op == "edit":
		return f.execEdit(req)
	case req.Op == "glob":
		return f.execGlob(req)
	case req.Op == "grep":
		return f.execGrep(req)
	case req.Content != nil:
		return f.execWrite(*req.Content)
	default:
		return &types.DriverError{Op: "Write", Device: "/dev/fs", Err: fmt.Errorf("unknown operation: payload must contain \"content\", or \"op\" must be one of: read, edit, glob, grep"), Code: types.ErrDriver}
	}
}

// execWrite creates/overwrites a file at f.path with the given content.
func (f *HostFSFile) execWrite(content string) error {
	device := "/dev/fs"

	path, err := f.checkWritable()
	if err != nil {
		return err
	}

	// Auto-create parent directories.
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return mapOSError("Write", device, err)
	}

	if err := atomicfile.Rewrite(path, []byte(content)); err != nil {
		return mapOSError("Write", device, err)
	}

	f.response = []byte("ok")
	return nil
}

// execEdit performs a string replacement edit on a file.
func (f *HostFSFile) execEdit(req writeRequest) error {
	device := "/dev/fs"

	if req.OldString == nil || req.NewString == nil {
		return &types.DriverError{Op: "Write", Device: device, Err: fmt.Errorf("edit requires \"old_string\" and \"new_string\" fields"), Code: types.ErrDriver}
	}

	path, err := f.checkWritable()
	if err != nil {
		return err
	}

	oldStr := *req.OldString
	newStr := *req.NewString

	data, err := os.ReadFile(f.path)
	if oldStr == "" {
		// An empty old_string creates a file. It must never replace content.
		switch {
		case newStr == "":
			return &types.DriverError{Op: "Write", Device: device, Err: fmt.Errorf("old_string and new_string must not both be empty"), Code: types.ErrDriver}
		case os.IsNotExist(err), err == nil && len(data) == 0:
			return f.execWrite(newStr)
		case err == nil:
			return &types.DriverError{Op: "Write", Device: device, Err: fmt.Errorf("old_string is empty but the file already has content: give the text to replace, or use Write to replace the whole file"), Code: types.ErrInvalid}
		}
	}
	if err != nil {
		return mapOSError("Write", device, err)
	}
	content := string(data)

	count := strings.Count(content, oldStr)
	if count == 0 {
		return &types.DriverError{Op: "Write", Device: device, Err: fmt.Errorf("old_string not found in file"), Code: types.ErrNotFound}
	}

	if !req.ReplaceAll && count > 1 {
		return &types.DriverError{Op: "Write", Device: device, Err: fmt.Errorf("old_string matches %d locations; must be unique (or set replace_all: true)", count), Code: types.ErrDriver}
	}

	var result string
	if req.ReplaceAll {
		result = strings.ReplaceAll(content, oldStr, newStr)
	} else {
		result = strings.Replace(content, oldStr, newStr, 1)
	}

	if err := atomicfile.Rewrite(path, []byte(result)); err != nil {
		return mapOSError("Write", device, err)
	}

	replacedCount := 1
	if req.ReplaceAll {
		replacedCount = count
	}
	f.response = fmt.Appendf(nil, "ok: replaced %d occurrence(s)", replacedCount)
	return nil
}

const (
	// maxGlobResults is the default maximum number of glob results.
	maxGlobResults = 100
	// maxGrepFileResults is the default max files returned by grep.
	maxGrepFileResults = 50
	// maxGrepContentLines is the max matching lines returned by grep content mode.
	maxGrepContentLines = 250
)

// globEntry represents a single glob match result.
type globEntry struct {
	Path  string `json:"path"`
	IsDir bool   `json:"is_dir,omitempty"`
	Size  int64  `json:"size,omitempty"`
	Mtime int64  `json:"mtime,omitempty"` // Unix millis
}

// execGlob finds files matching a glob pattern within the sandbox.
func (f *HostFSFile) execGlob(req writeRequest) error {
	device := "/dev/fs"

	if req.Pattern == "" {
		return &types.DriverError{Op: "Write", Device: device, Err: fmt.Errorf("glob requires \"pattern\" field"), Code: types.ErrDriver}
	}

	searchRoot := f.workDir
	if searchRoot == "" {
		searchRoot = f.path
	}
	if req.Path != "" {
		searchRoot = resolvePath("/"+req.Path, f.workDir)
	}

	// Sandbox check on the search root
	if f.workDir != "" {
		absRoot, _ := filepath.Abs(searchRoot)
		absWork, _ := filepath.Abs(f.workDir)
		if !isWithin(absRoot, absWork) {
			return &types.DriverError{Op: "Write", Device: device, Err: fmt.Errorf("search root outside sandbox"), Code: types.ErrPermission}
		}
	}

	limit := req.HeadLimit
	if limit <= 0 {
		limit = maxGlobResults
	}

	matches := []globEntry{} // "[]", not "null", for the model
	pattern, err := compileGlob(req.Pattern)
	if err != nil {
		return &types.DriverError{Op: "Write", Device: device, Err: err, Code: types.ErrInvalid}
	}

	err = filepath.WalkDir(searchRoot, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // skip inaccessible dirs
		}
		if len(matches) >= limit {
			return filepath.SkipAll
		}

		rel, _ := filepath.Rel(searchRoot, p)
		if rel == "." {
			return nil
		}

		// Skip common noise directories
		name := d.Name()
		if d.IsDir() && (name == ".git" || name == "node_modules" || name == "__pycache__" || name == ".rnix") {
			return filepath.SkipDir
		}

		if pattern.match(rel) {
			entry := globEntry{Path: rel, IsDir: d.IsDir()}
			if info, err := d.Info(); err == nil {
				entry.Size = info.Size()
				entry.Mtime = info.ModTime().UnixMilli()
			}
			matches = append(matches, entry)
		}
		return nil
	})
	if err != nil {
		return mapOSError("Write", device, err)
	}

	// Sort by mtime descending (newest first)
	sort.Slice(matches, func(i, j int) bool {
		return matches[i].Mtime > matches[j].Mtime
	})

	type globResult struct {
		Matches []globEntry `json:"matches"`
		Notice  string      `json:"notice,omitempty"`
	}
	out := globResult{Matches: matches}
	if len(matches) >= limit {
		out.Notice = fmt.Sprintf("Results limited to %d entries. Use a more specific pattern.", limit)
	}

	b, err := json.Marshal(out)
	if err != nil {
		return &types.DriverError{Op: "Write", Device: device, Err: fmt.Errorf("marshal glob result: %w", err), Code: types.ErrDriver}
	}
	f.response = b
	return nil
}

// grepMatch represents a single grep match.
type grepMatch struct {
	File    string `json:"file"`
	Line    int    `json:"line,omitempty"`
	Content string `json:"content,omitempty"`
	Count   int    `json:"count,omitempty"`
}

// execGrep searches file contents for a regex pattern.
func (f *HostFSFile) execGrep(req writeRequest) error {
	device := "/dev/fs"

	if req.Pattern == "" {
		return &types.DriverError{Op: "Write", Device: device, Err: fmt.Errorf("grep requires \"pattern\" field"), Code: types.ErrDriver}
	}

	flags := ""
	if req.CaseInsensitive {
		flags = "(?i)"
	}
	re, err := regexp.Compile(flags + req.Pattern)
	if err != nil {
		return &types.DriverError{Op: "Write", Device: device, Err: fmt.Errorf("invalid regex pattern: %w", err), Code: types.ErrDriver}
	}

	searchRoot := f.workDir
	if searchRoot == "" {
		searchRoot = f.path
	}

	// If a specific path was provided in the request, resolve it
	if req.Path != "" {
		searchRoot = resolvePath("/"+req.Path, f.workDir)
	}

	// Sandbox check
	if f.workDir != "" {
		absRoot, _ := filepath.Abs(searchRoot)
		absWork, _ := filepath.Abs(f.workDir)
		if !isWithin(absRoot, absWork) {
			return &types.DriverError{Op: "Write", Device: device, Err: fmt.Errorf("search path outside sandbox"), Code: types.ErrPermission}
		}
	}

	outputMode := req.OutputMode
	if outputMode == "" {
		outputMode = "content"
	}
	switch outputMode {
	case "content", "files_with_matches", "count":
		// valid
	default:
		return &types.DriverError{Op: "Write", Device: device, Err: fmt.Errorf("unrecognized output_mode: %q", outputMode), Code: types.ErrDriver}
	}

	limit := req.HeadLimit
	if limit <= 0 {
		switch outputMode {
		case "content":
			limit = maxGrepContentLines
		default:
			limit = maxGrepFileResults
		}
	}

	var globFilter func(string) bool
	if req.Glob != "" {
		glob, err := compileGlob(req.Glob)
		if err != nil {
			return &types.DriverError{Op: "Write", Device: device, Err: err, Code: types.ErrInvalid}
		}
		hasDir := strings.Contains(req.Glob, "/")
		globFilter = func(p string) bool {
			if !hasDir {
				return glob.match(filepath.Base(p))
			}
			// Relative to the search path, or to the working directory as in ripgrep.
			for _, root := range []string{searchRoot, f.workDir} {
				if rel, err := filepath.Rel(root, p); root != "" && err == nil && glob.match(rel) {
					return true
				}
			}
			return false
		}
	}

	protect := newProtection(f.workDir)
	if err := protect.check("Write", searchRoot); err != nil {
		return err
	}

	results := []grepMatch{} // "[]", not "null", for the model
	totalMatches := 0

	walkErr := filepath.WalkDir(searchRoot, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" || name == "__pycache__" || name == ".rnix" {
				return filepath.SkipDir
			}
			if abs, err := filepath.Abs(p); err == nil && protect.covers(abs) {
				return filepath.SkipDir
			}
			return nil
		}
		if totalMatches >= limit {
			return filepath.SkipAll
		}

		rel, _ := filepath.Rel(searchRoot, p)
		if rel == "." { // the search path is a file
			rel = filepath.Base(p)
		}
		if globFilter != nil && !globFilter(p) {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if protect.check("Write", p) != nil {
				return nil
			}
		} else if abs, err := filepath.Abs(p); err == nil && protect.covers(abs) {
			return nil
		}

		// Skip binary files (simple heuristic: check first 512 bytes)
		if isBinaryFile(p) {
			return nil
		}

		switch outputMode {
		case "files_with_matches":
			if fileContainsPattern(p, re) {
				results = append(results, grepMatch{File: rel})
				totalMatches++
			}
		case "count":
			count := countMatches(p, re)
			if count > 0 {
				results = append(results, grepMatch{File: rel, Count: count})
				totalMatches++
			}
		case "content":
			lines := matchLines(p, re, req.Context)
			for _, l := range lines {
				if totalMatches >= limit {
					break
				}
				results = append(results, grepMatch{File: rel, Line: l.Line, Content: l.Content})
				totalMatches++
			}
		}
		return nil
	})
	if walkErr != nil {
		return mapOSError("Write", device, walkErr)
	}

	type grepResult struct {
		Matches []grepMatch `json:"matches"`
		Notice  string      `json:"notice,omitempty"`
	}
	out := grepResult{Matches: results}
	if totalMatches >= limit {
		out.Notice = fmt.Sprintf("Results limited to %d. Use glob filter or more specific pattern.", limit)
	}

	b, err := json.Marshal(out)
	if err != nil {
		return &types.DriverError{Op: "Write", Device: device, Err: fmt.Errorf("marshal grep result: %w", err), Code: types.ErrDriver}
	}
	f.response = b
	return nil
}

// isBinaryFile checks if a file appears to be binary by scanning first 512 bytes for null bytes.
func isBinaryFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return true // can't open → skip
	}
	defer f.Close()
	buf := make([]byte, 512)
	n, _ := f.Read(buf)
	for i := range n {
		if buf[i] == 0 {
			return true
		}
	}
	return false
}

// fileContainsPattern checks if any line in the file matches the regex.
func fileContainsPattern(path string, re *regexp.Regexp) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 256*1024), 256*1024)
	for scanner.Scan() {
		if re.MatchString(scanner.Text()) {
			return true
		}
	}
	return false
}

// countMatches returns the number of matching lines in a file.
func countMatches(path string, re *regexp.Regexp) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	count := 0
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 256*1024), 256*1024)
	for scanner.Scan() {
		if re.MatchString(scanner.Text()) {
			count++
		}
	}
	return count
}

// matchedLine represents a matched line for content output mode.
type matchedLine struct {
	Line    int
	Content string
}

// matchLines returns matching lines with optional context from a file.
func matchLines(path string, re *regexp.Regexp, contextLines int) []matchedLine {
	// Clamp negative context
	if contextLines < 0 {
		contextLines = 0
	}

	// Skip files larger than 50MB
	info, err := os.Stat(path)
	if err != nil || info.Size() > 50*1024*1024 {
		return nil
	}

	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	const maxLineLen = 500
	var allLines []string
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 256*1024), 256*1024)
	for scanner.Scan() {
		allLines = append(allLines, scanner.Text())
	}

	var results []matchedLine
	included := make(map[int]bool) // track which lines are already included

	for i, line := range allLines {
		if re.MatchString(line) {
			start := max(i-contextLines, 0)
			end := i + contextLines
			if end >= len(allLines) {
				end = len(allLines) - 1
			}
			for j := start; j <= end; j++ {
				if !included[j] {
					included[j] = true
					content := allLines[j]
					if len(content) > maxLineLen {
						content = content[:maxLineLen] + "…"
					}
					results = append(results, matchedLine{Line: j + 1, Content: content})
				}
			}
		}
	}
	return results
}

// checkWritable returns the path to write to, with symlinks resolved, or an error
// if it lies outside the working directory or is protected.
func (f *HostFSFile) checkWritable() (string, error) {
	absPath, err := filepath.Abs(f.path)
	if err != nil {
		return "", &types.DriverError{Op: "Write", Device: "/dev/fs", Err: fmt.Errorf("cannot resolve path: %w", err), Code: types.ErrDriver}
	}
	realPath := followSymlinks(absPath)
	root, realRoot := string(filepath.Separator), string(filepath.Separator)
	if f.workDir != "" { // no sandbox when workDir is unset
		root, err = filepath.Abs(f.workDir)
		if err != nil {
			return "", &types.DriverError{Op: "Write", Device: "/dev/fs", Err: fmt.Errorf("cannot resolve workDir: %w", err), Code: types.ErrDriver}
		}
		realRoot = followSymlinks(root)
		if !isWithin(absPath, root) {
			return "", &types.DriverError{
				Op: "Write", Device: "/dev/fs",
				Err:  fmt.Errorf("path outside sandbox: %s is not within %s", absPath, root),
				Code: types.ErrPermission,
			}
		}
		if !isWithin(realPath, realRoot) {
			return "", &types.DriverError{
				Op: "Write", Device: "/dev/fs",
				Err:  fmt.Errorf("path outside sandbox: %s links to %s, which is not within %s", absPath, realPath, realRoot),
				Code: types.ErrPermission,
			}
		}
	}
	if err := checkWriteProtection(f.workDir, root, absPath, realRoot, realPath); err != nil {
		return "", err
	}
	return realPath, nil
}

// Close closes the underlying os.File (read mode) or releases buffers (command mode).
func (f *HostFSFile) Close() error {
	if f.closed {
		return fmt.Errorf("hostfs file already closed: %s", f.path)
	}
	f.closed = true
	f.response = nil
	if f.file != nil {
		return f.file.Close()
	}
	return nil
}

// Stat returns metadata about this host filesystem file.
func (f *HostFSFile) Stat() (vfs.FileStat, error) {
	if f.closed {
		return vfs.FileStat{}, fmt.Errorf("stat on closed hostfs file: %s", f.path)
	}
	if f.file != nil {
		info, err := f.file.Stat()
		if err != nil {
			return vfs.FileStat{}, err
		}
		return vfs.FileStat{
			Name:       info.Name(),
			Size:       info.Size(),
			IsDevice:   false,
			DevicePath: "/dev/fs",
		}, nil
	}
	// Command mode: return basic info.
	return vfs.FileStat{
		Name:       filepath.Base(f.path),
		Size:       int64(len(f.response)),
		IsDevice:   false,
		DevicePath: "/dev/fs",
	}, nil
}

// ResolvePath returns the absolute host path that a tool's path argument refers to
// for a process with the given working directory.
func ResolvePath(path, workDir string) string {
	resolved := resolvePath("/"+path, workDir)
	if abs, err := filepath.Abs(resolved); err == nil {
		return abs
	}
	return resolved
}

// resolvePath resolves a VFS subpath to a host filesystem path using workDir.
//
// A VFS subpath always carries a single leading "/" introduced by device-prefix
// stripping (e.g. /dev/fs/foo → subpath "/foo"). That "/" is a VFS-layer artifact,
// NOT a signal that the LLM asked for a host-absolute path — the /dev/fs tool
// prompts require paths relative to the process working directory.
//
// When workDir is empty (e.g. spawn without ProjectConfig), the previous fallback
// returned the subpath verbatim, which silently promoted ".rnix/x" → "/.rnix/x" and
// caused os.Open to look at the filesystem root. The fix below treats the single
// leading "/" as a VFS artifact and lets the relative path resolve against the
// daemon's CWD when no workDir is registered.
//
// The IsAbs branch ("//abs/path" double-slash input) is preserved for backwards
// compatibility with existing callers — it is NOT a new contract. checkSandbox()
// (and the lack of sandbox enforcement when workDir is empty) governs whether
// such a path is allowed; resolvePath only computes the host path.
func resolvePath(subpath, workDir string) string {
	trimmed := strings.TrimPrefix(subpath, "/")
	if trimmed == "" {
		if workDir != "" {
			return workDir
		}
		return "."
	}
	if filepath.IsAbs(trimmed) {
		return trimmed
	}
	if workDir != "" {
		return filepath.Join(workDir, trimmed)
	}
	return trimmed
}

// FileFactory returns a VFSFileFactory that opens host filesystem files.
func FileFactory() vfs.VFSFileFactory {
	return func(subpath string, flags vfs.OpenFlag, workDir string) (vfs.VFSFile, error) {
		device := "/dev/fs" + subpath

		if subpath == "" {
			return nil, types.NewDriverError("Open", "/dev/fs", fmt.Errorf("missing file path: use /dev/fs/<path> (e.g. /dev/fs/src/main.go), not /dev/fs alone"), types.ErrNotFound)
		}

		resolved := resolvePath(subpath, workDir)

		// Command mode: O_WRONLY or O_RDWR — defer actual I/O to Write.
		if flags != vfs.O_RDONLY {
			return &HostFSFile{
				path:    resolved,
				workDir: workDir,
				mode:    flags,
			}, nil
		}

		// Read mode: open the file immediately.
		if err := newProtection(workDir).check("Open", resolved); err != nil {
			return nil, err
		}
		f, err := os.Open(resolved)
		if err != nil {
			return nil, mapOSError("Open", device, err)
		}

		// Reject directories — only regular files allowed in read mode.
		info, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, mapOSError("Open", device, err)
		}
		if info.IsDir() {
			f.Close()
			return nil, types.NewDriverError("Open", device, fmt.Errorf("is a directory; use Glob with pattern \"*\" to enumerate"), types.ErrIsDirectory)
		}

		return &HostFSFile{
			file:    f,
			path:    resolved,
			workDir: workDir,
			mode:    vfs.O_RDONLY,
		}, nil
	}
}

// mapOSError converts an os-level error to a *types.DriverError.
func mapOSError(op, device string, err error) *types.DriverError {
	switch {
	case os.IsNotExist(err):
		return types.NewDriverError(op, device, err, types.ErrNotFound)
	case os.IsPermission(err):
		return types.NewDriverError(op, device, err, types.ErrPermission)
	default:
		return types.NewDriverError(op, device, err, types.ErrDriver)
	}
}
