package lsp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func save(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceSync(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a b.go"), filepath.Join(dir, "b.go")
	save(t, a, "one")
	save(t, filepath.Join(dir, ".git", "HEAD"), "x")
	w := newWorkspace(dir)

	var sent []string
	sync := func(target string) []string {
		t.Helper()
		sent = nil
		err := w.sync(target, func(method string, params any) error {
			data, _ := json.Marshal(params)
			sent = append(sent, method+" "+strings.ReplaceAll(string(data), dir, ""))
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return sent
	}
	expect := func(what string, got []string, want ...string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("%s:\n got %q\nwant %q", what, got, want)
		}
	}

	expect("open", sync(a), `textDocument/didOpen {"textDocument":{"languageId":"go","text":"one","uri":"file:///a%20b.go","version":1}}`)
	expect("no change", sync(a))

	save(t, a, "three")
	save(t, b, "new")
	save(t, filepath.Join(dir, ".git", "HEAD"), "ignored")
	got := sync("")
	if len(got) != 2 || got[0] != `textDocument/didChange {"contentChanges":[{"text":"three"}],"textDocument":{"uri":"file:///a%20b.go","version":2}}` ||
		!strings.Contains(got[1], `{"type":1,"uri":"file:///b.go"}`) || !strings.Contains(got[1], `{"type":2,"uri":"file:///a%20b.go"}`) {
		t.Errorf("change: %q", got)
	}

	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	expect("delete", sync(""),
		`textDocument/didClose {"textDocument":{"uri":"file:///a%20b.go"}}`,
		`workspace/didChangeWatchedFiles {"changes":[{"type":3,"uri":"file:///a%20b.go"}]}`)
	if err := w.sync(a, func(string, any) error { return nil }); !os.IsNotExist(err) {
		t.Errorf("opening a missing file: %v", err)
	}

	for i := range maxOpenDocuments + 5 {
		p := filepath.Join(dir, fmt.Sprintf("f%d.go", i))
		save(t, p, "x")
		sync(p)
	}
	if len(w.open) != maxOpenDocuments {
		t.Errorf("%d documents open", len(w.open))
	}
}

// A real server must see what changed on disk after it started.
func TestGopls_SeesEdits(t *testing.T) {
	if testing.Short() {
		t.Skip("starts gopls")
	}
	if _, err := exec.LookPath("gopls"); err != nil {
		t.Skip("gopls not installed")
	}
	dir := t.TempDir()
	save(t, filepath.Join(dir, "go.mod"), "module example.com/m\n\ngo 1.21\n")
	save(t, filepath.Join(dir, "a.go"), "package m\n\nfunc First() {}\n")

	client := NewClient("gopls", nil, dir)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := client.EnsureInitialized(ctx); err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	symbols := func(name string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := client.SyncFiles(context.Background(), path); err != nil {
			t.Fatal(err)
		}
		res, err := client.Call(ctx, "textDocument/documentSymbol", map[string]any{"textDocument": map[string]any{"uri": fileURI(path)}})
		if err != nil {
			t.Fatal(err)
		}
		return string(res)
	}
	if got := symbols("a.go"); !strings.Contains(got, "First") {
		t.Fatalf("symbols = %s", got)
	}
	save(t, filepath.Join(dir, "a.go"), "package m\n\n// moved\nfunc Second() {}\n")
	if got := symbols("a.go"); !strings.Contains(got, "Second") || strings.Contains(got, "First") {
		t.Errorf("symbols after an edit = %s", got)
	}
	save(t, filepath.Join(dir, "b.go"), "package m\n\nfunc Third() { Second() }\n")
	if got := symbols("b.go"); !strings.Contains(got, "Third") {
		t.Errorf("symbols of a new file = %s", got)
	}
	// References across files need b.go to be part of the workspace.
	res, err := client.Call(ctx, "textDocument/references", map[string]any{
		"textDocument": map[string]any{"uri": fileURI(filepath.Join(dir, "a.go"))},
		"position":     map[string]any{"line": 3, "character": 5},
		"context":      map[string]any{"includeDeclaration": false},
	})
	if err != nil || !strings.Contains(string(res), "b.go") {
		t.Errorf("references = %s, %v", res, err)
	}
}
