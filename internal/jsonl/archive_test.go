package jsonl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeLines(t *testing.T, path string, n int) []byte {
	t.Helper()
	var buf bytes.Buffer
	for i := range n {
		fmt.Fprintf(&buf, "{\"step\":%d,\"text\":\"the same words again and again\"}\n", i)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour).Truncate(time.Millisecond)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func replaceNow(replace func() error) error { return replace() }

func mustCompress(t *testing.T, path string) {
	t.Helper()
	saved, err := Compress(context.Background(), path, replaceNow)
	if err != nil || saved <= 0 {
		t.Fatalf("Compress = %d, %v", saved, err)
	}
}

func readAll(t *testing.T, f *File, err error) []byte {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func TestCompress_ReadersSeeTheSameFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "steps.jsonl")
	want := writeLines(t, path, 5000)
	size, modTime, err := Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	stale := path + CompressedSuffix + ".1-00000000.tmp"
	if err := os.WriteFile(stale, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	mustCompress(t, path)

	if got := names(t, dir); len(got) != 1 || got[0] != "steps.jsonl.zst" {
		t.Fatalf("files = %v", got)
	}
	gotSize, gotTime, err := Stat(path)
	if err != nil || gotSize != size || !gotTime.Equal(modTime) {
		t.Errorf("Stat = %d %v %v, want %d %v", gotSize, gotTime, err, size, modTime)
	}
	if !Exists(path) {
		t.Error("Exists = false")
	}
	f, err := Open(path)
	if err == nil && (f.Size != size || !f.ModTime.Equal(modTime)) {
		t.Errorf("Open: size %d time %v", f.Size, f.ModTime)
	}
	if !bytes.Equal(readAll(t, f, err), want) {
		t.Error("content differs")
	}
	for _, offset := range []int64{0, 1234, size, size + 10} {
		f, err := OpenAt(path, offset)
		if !bytes.Equal(readAll(t, f, err), want[min(offset, size):]) {
			t.Errorf("content from %d differs", offset)
		}
	}
}

func TestOpenAppend_RestoresCompressedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "steps.jsonl")
	want := writeLines(t, path, 100)
	mustCompress(t, path)

	a, err := OpenAppend(path, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	offset, err := a.Append([]byte(`{"step":100}`))
	if err != nil || offset != int64(len(want)) {
		t.Fatalf("Append = %d, %v; want offset %d", offset, err, len(want))
	}
	a.Close()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != string(want)+"{\"step\":100}\n" {
		t.Errorf("content differs (%v)", err)
	}
	if got := names(t, dir); len(got) != 1 {
		t.Errorf("files = %v", got)
	}
}

// A crash between creating one file and removing the other leaves both.
func TestOpen_PlainFileWins(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "steps.jsonl")
	writeLines(t, path, 100)
	mustCompress(t, path)
	newer := writeLines(t, path, 101)

	f, err := Open(path)
	if !bytes.Equal(readAll(t, f, err), newer) {
		t.Error("Open read the older file")
	}
	if err := Restore(path); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, newer) {
		t.Error("Restore overwrote the newer file")
	}
	if got := names(t, dir); len(got) != 1 {
		t.Errorf("files = %v", got)
	}
}

func TestCompress_KeepsOriginal(t *testing.T) {
	refused := errors.New("refused")
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, tc := range map[string]struct {
		ctx    context.Context
		commit func(path string, replace func() error) error
		want   error
	}{
		"not committed": {context.Background(), func(string, func() error) error { return nil }, nil},
		"refused":       {context.Background(), func(string, func() error) error { return refused }, refused},
		"cancelled":     {cancelled, func(_ string, r func() error) error { return r() }, context.Canceled},
		"written to": {context.Background(), func(path string, r func() error) error {
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				return err
			}
			fmt.Fprintln(f, "{}")
			f.Close()
			return r()
		}, ErrChanged},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "raw.jsonl")
			want := writeLines(t, path, 100)
			saved, err := Compress(tc.ctx, path, func(replace func() error) error { return tc.commit(path, replace) })
			if !errors.Is(err, tc.want) || saved != 0 {
				t.Errorf("Compress = %d, %v; want error %v", saved, err, tc.want)
			}
			if got, _ := os.ReadFile(path); !bytes.HasPrefix(got, want) {
				t.Error("the original is damaged")
			}
			if got := names(t, dir); len(got) != 1 {
				t.Errorf("files = %v", got)
			}
		})
	}
}

func TestOpen_DamagedCompressedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "steps.jsonl")
	writeLines(t, path, 5000)
	mustCompress(t, path)
	data, err := os.ReadFile(path + CompressedSuffix)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+CompressedSuffix, data[:len(data)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := io.ReadAll(f); err == nil {
		t.Error("reading half a file reported no error")
	}
	if err := Restore(path); err == nil {
		t.Error("Restore reported no error")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("Restore left a partial file (%v)", err)
	}
	if _, _, err := Stat(filepath.Join(t.TempDir(), "none")); !os.IsNotExist(err) {
		t.Errorf("Stat of a missing file: %v", err)
	}
}
