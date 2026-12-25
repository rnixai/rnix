package jsonl

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestOpenAppend_RepairsTheLastLine(t *testing.T) {
	long := strings.Repeat("x", 3*initialBufSize)
	for name, tc := range map[string]struct{ before, after string }{
		"new file":         {"", ""},
		"complete":         {"{\"a\":1}\n", "{\"a\":1}\n"},
		"half a line":      {"{\"a\":1}\n{\"b\":", "{\"a\":1}\n"},
		"only half a line": {"{\"b\":", ""},
		"newline missing":  {"{\"a\":1}", "{\"a\":1}\n"},
		"long half line":   {"{\"a\":1}\n{\"b\":\"" + long, "{\"a\":1}\n"},
		"long, no newline": {"{\"b\":\"" + long + "\"}", "{\"b\":\"" + long + "\"}\n"},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "f.jsonl")
			if err := os.WriteFile(path, []byte(tc.before), 0o600); err != nil {
				t.Fatal(err)
			}
			a, err := OpenAppend(path, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			offset, err := a.Append([]byte(`{"c":3}`))
			if err != nil {
				t.Fatal(err)
			}
			if offset != int64(len(tc.after)) {
				t.Errorf("offset = %d, want %d", offset, len(tc.after))
			}
			if got := readFile(t, path); got != tc.after+"{\"c\":3}\n" {
				t.Errorf("file = %.80q", got)
			}
		})
	}
}
