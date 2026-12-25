package fs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

func command(t *testing.T, workDir, path string, req map[string]any) (string, error) {
	t.Helper()
	f, err := FileFactory()("/"+path, vfs.O_RDWR, workDir)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	data, _ := json.Marshal(req)
	if err := f.Write(context.Background(), data); err != nil {
		return "", err
	}
	out, err := f.Read(1 << 20)
	return string(out), err
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func matchedPaths(t *testing.T, out, key string) []string {
	t.Helper()
	var res struct{ Matches []map[string]any }
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	paths := []string{}
	for _, m := range res.Matches {
		paths = append(paths, m[key].(string))
	}
	slices.Sort(paths)
	return paths
}

func TestEdit_EmptyOldString(t *testing.T) {
	dir := t.TempDir()
	edit := map[string]any{"op": "edit", "old_string": "", "new_string": "new"}

	writeFile(t, filepath.Join(dir, "full.txt"), "precious")
	if _, err := command(t, dir, "full.txt", edit); err == nil {
		t.Error("an empty old_string must not replace a file's content")
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "full.txt")); string(data) != "precious" {
		t.Errorf("content = %q", data)
	}

	writeFile(t, filepath.Join(dir, "empty.txt"), "")
	for _, name := range []string{"empty.txt", "sub/missing.txt"} {
		if _, err := command(t, dir, name, edit); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if data, _ := os.ReadFile(filepath.Join(dir, name)); string(data) != "new" {
			t.Errorf("%s = %q", name, data)
		}
	}
}

func TestReadRange(t *testing.T) {
	dir := t.TempDir()
	var b strings.Builder
	for i := 1; i <= 200000; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	if b.Len() < 2<<20 {
		t.Fatal("the file must be larger than a plain read returns")
	}
	writeFile(t, filepath.Join(dir, "big.txt"), b.String())
	writeFile(t, filepath.Join(dir, "long.txt"), strings.Repeat("ä", 500000)+"\nsecond\n")
	writeFile(t, filepath.Join(dir, "empty.txt"), "")

	read := func(name string, offset, limit int) string {
		t.Helper()
		out, err := command(t, dir, name, map[string]any{"op": "read", "offset": offset, "limit": limit})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got, want := read("big.txt", 199999, 1), "line 199999\n\n[Showing lines 199999-199999. Continue with offset=200000]"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := read("big.txt", 200000, 5); got != "line 200000\n" {
		t.Errorf("last line: %q", got)
	}
	if got := read("big.txt", 300000, 0); !strings.Contains(got, "past the end") || !strings.Contains(got, "200000 lines") {
		t.Errorf("past the end: %q", got)
	}
	if got := read("empty.txt", 1, 0); got != "[File is empty]" {
		t.Errorf("empty file: %q", got)
	}
	if got := read("long.txt", 1, 2); !strings.Contains(got, "line cut") || !strings.HasSuffix(got, "second\n") || strings.ToValidUTF8(got, "") != got {
		t.Errorf("long line not cut cleanly: %.100q ... %q", got, got[max(0, len(got)-100):])
	}

	// Following the notices must visit every line exactly once.
	next, seen := 1, 0
	for next > 0 {
		out := read("big.txt", next, 0)
		body, notice, more := strings.Cut(out, "\n[Showing lines ")
		for line := range strings.Lines(body) {
			seen++
			if strings.TrimSpace(line) != fmt.Sprintf("line %d", seen) {
				t.Fatalf("got %q, want line %d", line, seen)
			}
		}
		next = 0
		if more {
			_, off, _ := strings.Cut(notice, "offset=")
			fmt.Sscanf(off, "%d", &next)
		}
	}
	if seen != 200000 {
		t.Errorf("saw %d lines", seen)
	}
}

func TestPlainRead_CutTellsWhereToContinue(t *testing.T) {
	t.Setenv("RNIX_DATA_DIR", t.TempDir())
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "big.txt"), strings.Repeat("some words on a line\n", 20000))
	f, err := FileFactory()("/big.txt", vfs.O_RDONLY, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	out, err := f.Read(1 << 20)
	if err != nil {
		t.Fatal(err)
	}
	shown := strings.Count(string(out[:strings.Index(string(out), "\n[Truncated")]), "\n")
	if want := fmt.Sprintf("[Continue with offset=%d]", shown+1); !strings.HasSuffix(string(out), want) {
		t.Errorf("notice = %q, want %q", out[len(out)-200:], want)
	}
	if _, err := os.Stat(filepath.Join(dir, ".rnix")); !os.IsNotExist(err) {
		t.Error("the overflow copy turned the directory into a project")
	}
}

func TestMatchGlob_Extended(t *testing.T) {
	for _, tt := range []struct {
		pattern, name string
		want          bool
	}{
		{"*.{ts,tsx}", "a.ts", true},
		{"*.{ts,tsx}", "a.tsx", true},
		{"*.{ts,tsx}", "a.js", false},
		{"**/*.{ts,tsx}", "src/x/a.tsx", true},
		{"{src,lib}/**/*.go", "lib/x/a.go", true},
		{"{src,lib}/**/*.go", "cmd/a.go", false},
		{"{a,b{c,d}}.go", "bd.go", true},
		{"*/src/**/*.go", "app/src/x/y/a.go", true},
		{"*/src/**/*.go", "src/x/a.go", false},
		{"src/*/test/**", "src/a/test/b/c.go", true},
		{"src/**/test/**/*.go", "src/a/b/test/c/d.go", true},
		{"src/**", "src/a/b", true},
		{"./src/*.go", "src/a.go", true},
		{"a{b}.go", "a{b}.go", true},
		{"**", "a/b", true},
		{"src/**/a.go", "src/b/xa.go", false},
	} {
		if got := matchGlob(tt.pattern, tt.name); got != tt.want {
			t.Errorf("matchGlob(%q, %q) = %v", tt.pattern, tt.name, got)
		}
	}
	if _, err := compileGlob(strings.Repeat("{a,b}", 20)); err == nil {
		t.Error("a million alternatives must be refused")
	}
}

func TestGlobAndGrep_Patterns(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"src/a.ts", "src/deep/b.tsx", "lib/c.ts", "src/d.go"} {
		writeFile(t, filepath.Join(dir, name), "needle\n")
	}
	out, err := command(t, dir, ".", map[string]any{"op": "glob", "pattern": "**/*.{ts,tsx}"})
	if err != nil {
		t.Fatal(err)
	}
	if got := matchedPaths(t, out, "path"); !slices.Equal(got, []string{"lib/c.ts", "src/a.ts", "src/deep/b.tsx"}) {
		t.Errorf("glob: %v", got)
	}

	grep := func(req map[string]any) []string {
		t.Helper()
		req["op"], req["pattern"], req["output_mode"] = "grep", "needle", "files_with_matches"
		out, err := command(t, dir, ".", req)
		if err != nil {
			t.Fatal(err)
		}
		return matchedPaths(t, out, "file")
	}
	if got := grep(map[string]any{"glob": "*.{ts,tsx}"}); !slices.Equal(got, []string{"lib/c.ts", "src/a.ts", "src/deep/b.tsx"}) {
		t.Errorf("name glob: %v", got)
	}
	if got := grep(map[string]any{"glob": "src/**/*.tsx"}); !slices.Equal(got, []string{"src/deep/b.tsx"}) {
		t.Errorf("path glob: %v", got)
	}
	if got := grep(map[string]any{"glob": "src/**/*.tsx", "path": "src"}); !slices.Equal(got, []string{"deep/b.tsx"}) {
		t.Errorf("path glob below a search path: %v", got)
	}
	if got := grep(map[string]any{"path": "src/a.ts"}); !slices.Equal(got, []string{"a.ts"}) {
		t.Errorf("single file: %v", got)
	}

	for _, req := range []map[string]any{{"op": "glob", "pattern": "*.none"}, {"op": "grep", "pattern": "absent"}} {
		if out, err := command(t, dir, ".", req); err != nil || !strings.Contains(out, "\"matches\":[]") {
			t.Errorf("%v: %s, %v", req, out, err)
		}
	}
	if _, err := command(t, dir, ".", map[string]any{"op": "glob", "pattern": "[a"}); err == nil {
		t.Error("a malformed pattern must be reported")
	}
}

func TestProtectedPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	key := filepath.Join(home, ".ssh", "id_test")
	providers := filepath.Join(home, ".config", "rnix", "providers.yaml")
	skill := filepath.Join(home, ".config", "rnix", "skills", "s", "ref.md")
	project := filepath.Join(home, "project")
	for _, p := range []string{key, providers, skill, filepath.Join(project, "a.txt"), filepath.Join(home, ".netrc")} {
		writeFile(t, p, "needle")
	}
	if err := os.Symlink(key, filepath.Join(project, "link")); err != nil {
		t.Skip("no symlinks")
	}

	denied := func(err error) bool {
		var de *types.DriverError
		return errors.As(err, &de) && de.Code == types.ErrPermission
	}
	open := func(path, workDir string) error {
		f, err := FileFactory()("/"+path, vfs.O_RDONLY, workDir)
		if err == nil {
			f.Close()
		}
		return err
	}
	for _, p := range []string{key, providers, "link", "../.ssh/id_test", "/proc/self/environ"} {
		if err := open(p, project); !denied(err) {
			t.Errorf("Read %s: err = %v", p, err)
		}
		if _, err := command(t, project, p, map[string]any{"op": "read", "offset": 1}); !denied(err) {
			t.Errorf("Read %s with offset: err = %v", p, err)
		}
	}
	for _, p := range []string{"a.txt", skill, "/etc/hostname"} {
		if err := open(p, project); denied(err) {
			t.Errorf("Read %s: %v", p, err)
		}
	}
	// The user chose to work in there.
	if err := open("id_test", filepath.Join(home, ".ssh")); err != nil {
		t.Errorf("inside the working directory: %v", err)
	}

	out, err := command(t, home, ".", map[string]any{"op": "grep", "pattern": "needle", "output_mode": "files_with_matches"})
	if err != nil {
		t.Fatal(err)
	}
	if got := matchedPaths(t, out, "file"); !slices.Equal(got, []string{".config/rnix/skills/s/ref.md", "project/a.txt"}) {
		// skills/ lies below a protected directory, so the walk may skip it too.
		if !slices.Equal(got, []string{"project/a.txt"}) {
			t.Errorf("Grep over the home directory: %v", got)
		}
	}
}

func TestSandbox_RootAsWorkingDirectory(t *testing.T) {
	if os.PathSeparator != '/' {
		t.Skip("unix paths")
	}
	target := filepath.Join(t.TempDir(), "a.txt")
	if _, err := command(t, "/", strings.TrimPrefix(target, "/"), map[string]any{"content": "x"}); err != nil {
		t.Error(err)
	}
}
