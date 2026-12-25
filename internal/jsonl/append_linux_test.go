package jsonl

import (
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// A file size limit makes a write fail after part of the line, like a full disk.
func TestAppend_RecoversFromAPartialWrite(t *testing.T) {
	signal.Ignore(syscall.SIGXFSZ)
	defer signal.Reset(syscall.SIGXFSZ)
	path := filepath.Join(t.TempDir(), "f.jsonl")
	a, err := OpenAppend(path, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, err := a.Append([]byte(`{"n":1}`)); err != nil {
		t.Fatal(err)
	}

	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 1000, Max: old.Max}); err != nil {
		t.Skip(err)
	}
	_, failed := a.Append([]byte(`{"n":"` + strings.Repeat("x", 5000) + `"}`))
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
		t.Fatal(err)
	}
	if failed == nil {
		t.Fatal("the write did not fail; the test proves nothing")
	}

	if _, err := a.Append([]byte(`{"n":2}`)); err != nil {
		t.Fatalf("still failing after the cause is gone: %v", err)
	}
	if got := readFile(t, path); got != "{\"n\":1}\n{\"n\":2}\n" {
		t.Errorf("file = %.80q", got)
	}
}
