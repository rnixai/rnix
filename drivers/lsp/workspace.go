package lsp

import (
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	// maxWatchedFiles bounds the scan of a workspace.
	maxWatchedFiles = 50000
	// maxOpenDocuments bounds the files the server keeps open.
	maxOpenDocuments = 50
)

// LSP FileChangeType values.
const (
	fileCreated = 1
	fileChanged = 2
	fileDeleted = 3
)

type fileStamp struct {
	mtime time.Time
	size  int64
}

type openDocument struct {
	path    string
	version int
	text    string
}

// workspace tracks what the language server knows about the files on disk.
type workspace struct {
	root  string
	files map[string]fileStamp
	open  []*openDocument // oldest first
}

func newWorkspace(root string) workspace {
	return workspace{root: root, files: scanFiles(root)}
}

func scanFiles(root string) map[string]fileStamp {
	files := make(map[string]fileStamp)
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != root && (strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules" || d.Name() == "__pycache__") {
				return filepath.SkipDir
			}
			return nil
		}
		if len(files) >= maxWatchedFiles {
			return filepath.SkipAll
		}
		if info, err := d.Info(); err == nil && info.Mode().IsRegular() {
			files[p] = fileStamp{mtime: info.ModTime(), size: info.Size()}
		}
		return nil
	})
	return files
}

// sync reports changed files and makes sure target is open with its content on
// disk. target may be empty.
func (w *workspace) sync(target string, notify func(method string, params any) error) error {
	// Open documents first: for those the server uses the text it was sent.
	for _, doc := range slices.Clone(w.open) {
		data, err := os.ReadFile(doc.path)
		if err != nil {
			if err := w.close(doc, notify); err != nil {
				return err
			}
			continue
		}
		if text := string(data); text != doc.text {
			doc.version++
			doc.text = text
			err := notify("textDocument/didChange", map[string]any{
				"textDocument":   map[string]any{"uri": fileURI(doc.path), "version": doc.version},
				"contentChanges": []any{map[string]any{"text": text}},
			})
			if err != nil {
				return err
			}
		}
	}

	files := scanFiles(w.root)
	changes := []map[string]any{}
	add := func(path string, kind int) {
		changes = append(changes, map[string]any{"uri": fileURI(path), "type": kind})
	}
	for path, stamp := range files {
		if old, known := w.files[path]; !known {
			add(path, fileCreated)
		} else if old != stamp {
			add(path, fileChanged)
		}
	}
	for path := range w.files {
		if _, ok := files[path]; !ok {
			add(path, fileDeleted)
		}
	}
	w.files = files
	if len(changes) > 0 {
		if err := notify("workspace/didChangeWatchedFiles", map[string]any{"changes": changes}); err != nil {
			return err
		}
	}

	if target == "" || slices.ContainsFunc(w.open, func(d *openDocument) bool { return d.path == target }) {
		return nil
	}
	data, err := os.ReadFile(target)
	if err != nil {
		return err
	}
	if len(w.open) >= maxOpenDocuments {
		if err := w.close(w.open[0], notify); err != nil {
			return err
		}
	}
	doc := &openDocument{path: target, version: 1, text: string(data)}
	w.open = append(w.open, doc)
	return notify("textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{
			"uri": fileURI(target), "languageId": languageID(target), "version": doc.version, "text": doc.text,
		},
	})
}

func (w *workspace) close(doc *openDocument, notify func(method string, params any) error) error {
	w.open = slices.DeleteFunc(w.open, func(d *openDocument) bool { return d == doc })
	return notify("textDocument/didClose", map[string]any{"textDocument": map[string]any{"uri": fileURI(doc.path)}})
}

func fileURI(path string) string {
	return (&url.URL{Scheme: "file", Path: filepath.ToSlash(path)}).String()
}

// languageID returns the LSP language identifier for a file name.
func languageID(path string) string {
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".")
	switch ext {
	case "ts", "mts", "cts":
		return "typescript"
	case "tsx":
		return "typescriptreact"
	case "js", "mjs", "cjs":
		return "javascript"
	case "jsx":
		return "javascriptreact"
	case "py", "pyi":
		return "python"
	case "rs":
		return "rust"
	case "rb":
		return "ruby"
	case "h":
		return "c"
	case "cc", "cxx", "hpp", "hh":
		return "cpp"
	case "cs":
		return "csharp"
	case "kt", "kts":
		return "kotlin"
	case "sh", "bash":
		return "shellscript"
	case "md":
		return "markdown"
	case "yml":
		return "yaml"
	case "":
		return "plaintext"
	}
	return ext // go, java, c, cpp, php, swift, lua, json, ...
}
