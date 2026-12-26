package fs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

type searchResult struct {
	Matches []struct {
		File, Path, Content string
		Line, Count         int
	}
	Notice string
}

func search(t *testing.T, dir string, req map[string]any) (searchResult, error) {
	t.Helper()
	var res searchResult
	f, err := FileFactory()("/.", vfs.O_WRONLY, dir)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(req)
	if err := f.Write(context.Background(), data); err != nil {
		return res, err
	}
	out, err := f.Read(0)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatal(err)
	}
	return res, nil
}

func TestGrep_SearchesBehindLongLines(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a.txt"), "needle "+strings.Repeat("x", 300*1024)+"\nneedle 2\n"+strings.Repeat("y", maxGrepLineBytes+10)+"\r\nneedle 4\r\n")
	for mode, want := range map[string]int{"content": 3, "count": 1, "files_with_matches": 1} {
		res, err := search(t, dir, map[string]any{"op": "grep", "pattern": "needle( [24])?$|^needle", "output_mode": mode})
		if err != nil || len(res.Matches) != want {
			t.Fatalf("%s: %d matches, %v; want %d", mode, len(res.Matches), err, want)
		}
		if mode != "files_with_matches" && !strings.Contains(res.Notice, "a.txt") {
			t.Errorf("%s: notice %q does not mention the cut line", mode, res.Notice)
		}
		if mode == "count" && res.Matches[0].Count != 3 {
			t.Errorf("count = %d", res.Matches[0].Count)
		}
		if mode == "content" && (res.Matches[2].Line != 4 || res.Matches[2].Content != "needle 4") {
			t.Errorf("last match = %+v", res.Matches[2])
		}
	}
}

func TestGrep_ContextAroundCloseMatches(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a.txt"), "1\n2\nhit\n4\nhit\n6\n7\n8\n9\nhit")
	res, err := search(t, dir, map[string]any{"op": "grep", "pattern": "hit", "context": 1})
	var got []int
	for _, m := range res.Matches {
		got = append(got, m.Line)
	}
	if want := "[2 3 4 5 6 9 10]"; err != nil || fmt.Sprint(got) != want {
		t.Errorf("lines = %v, %v; want %s", got, err, want)
	}
	if res, _ = search(t, dir, map[string]any{"op": "grep", "pattern": "hit", "context": 1, "head_limit": 2}); len(res.Matches) != 2 || res.Notice == "" {
		t.Errorf("limited: %+v", res)
	}
}

func TestGrep_CutsLongMatchesBetweenCharacters(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a.txt"), "x"+strings.Repeat("字", 300))
	res, err := search(t, dir, map[string]any{"op": "grep", "pattern": "字"})
	if err != nil || len(res.Matches) != 1 || !utf8.ValidString(res.Matches[0].Content) || strings.ContainsRune(res.Matches[0].Content, utf8.RuneError) {
		t.Errorf("got %+v, %v", res, err)
	}
}

func TestGrep_MissingPathIsAnError(t *testing.T) {
	_, err := search(t, t.TempDir(), map[string]any{"op": "grep", "pattern": "x", "path": "no/such"})
	if de, ok := errors.AsType[*types.DriverError](err); !ok || de.Code != types.ErrNotFound {
		t.Errorf("got %v, want NOT_FOUND", err)
	}
}

func TestGlob_LimitKeepsTheNewest(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	for i := range 6 {
		p := filepath.Join(dir, fmt.Sprintf("%d.txt", i))
		writeFile(t, p, "")
		if err := os.Chtimes(p, now, now.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	res, err := search(t, dir, map[string]any{"op": "glob", "pattern": "*.txt", "head_limit": 2})
	if err != nil || len(res.Matches) != 2 || res.Matches[0].Path != "5.txt" || res.Matches[1].Path != "4.txt" || res.Notice == "" {
		t.Errorf("got %+v, %v", res, err)
	}
	if res, _ := search(t, dir, map[string]any{"op": "glob", "pattern": "*.txt", "head_limit": 6}); res.Notice != "" {
		t.Errorf("nothing was left out, but: %q", res.Notice)
	}
}

func TestRead_BinaryFile(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a.bin"), "\x7fELF\x00\x01\x02")
	f, err := FileFactory()("/a.bin", vfs.O_RDONLY, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if data, err := f.Read(1 << 20); err != nil || !strings.HasPrefix(string(data), "[Binary file, 7 bytes") {
		t.Errorf("plain read: %q, %v", data, err)
	}
	f, _ = FileFactory()("/a.bin", vfs.O_RDWR, dir)
	defer f.Close()
	if err := f.Write(context.Background(), []byte(`{"op":"read","offset":1}`)); err != nil {
		t.Fatal(err)
	}
	if data, err := f.Read(0); err != nil || !strings.HasPrefix(string(data), "[Binary file, 7 bytes") {
		t.Errorf("read of a range: %q, %v", data, err)
	}
}

func TestSearch_StopsWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a.txt"), "x")
	for _, req := range []string{`{"op":"glob","pattern":"*"}`, `{"op":"grep","pattern":"x"}`} {
		f, _ := FileFactory()("/.", vfs.O_WRONLY, dir)
		if err := f.Write(ctx, []byte(req)); !errors.Is(err, context.Canceled) {
			t.Errorf("%s: %v", req, err)
		}
	}
}

func TestRunCancelable_LeavesAHungOperation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	release := make(chan struct{})
	defer close(release)
	f := &HostFSFile{mode: vfs.O_RDWR}
	err := f.runCancelable(ctx, writeRequest{}, func(context.Context, writeRequest) ([]byte, error) {
		<-release
		return []byte("late"), nil
	})
	if !errors.Is(err, context.DeadlineExceeded) || f.response != nil {
		t.Errorf("err = %v, response = %q", err, f.response)
	}
}
