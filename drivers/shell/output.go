package shell

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	rnixctx "github.com/rnixai/rnix/context"
)

const (
	// maxHeldOutput is the output kept in memory. Beyond it only the start and
	// the end stay, and the rest goes to a file.
	maxHeldOutput = 1 << 20
	// maxSavedOutput is the most that is written to that file.
	maxSavedOutput = 100 << 20
)

// outputBuffer collects a command's output with bounded memory.
type outputBuffer struct {
	workDir string // decides where the overflow file goes; "" = none

	head  []byte
	tail  []byte
	total int64

	file  *os.File
	saved int64
}

func (b *outputBuffer) Write(p []byte) (int, error) {
	for chunk := range slices.Chunk(p, 32*1024) {
		b.add(chunk)
	}
	return len(p), nil
}

// add takes a chunk much smaller than half of maxHeldOutput.
func (b *outputBuffer) add(p []byte) {
	const half = maxHeldOutput / 2
	b.total += int64(len(p))
	if !b.overflowed() {
		b.head = append(b.head, p...)
		return
	}
	if b.tail == nil { // first chunk past the limit
		b.openFile()
		b.save(b.head)
		b.tail = append(make([]byte, 0, maxHeldOutput), b.head[half:]...)
		b.head = b.head[:half]
	}
	b.save(p)
	if len(b.tail)+len(p) > maxHeldOutput {
		b.tail = b.tail[:copy(b.tail, b.tail[len(b.tail)-half:])]
	}
	b.tail = append(b.tail, p...)
}

func (b *outputBuffer) overflowed() bool { return b.total > maxHeldOutput }

// openFile creates the overflow file. Without one the middle is lost, which the
// notice says; the command must not fail because of it.
func (b *outputBuffer) openFile() {
	if b.workDir == "" {
		return
	}
	dir := rnixctx.OverflowDir(b.workDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	if f, err := os.CreateTemp(dir, "command-*"); err == nil {
		b.file = f
	}
}

func (b *outputBuffer) save(p []byte) {
	if b.file == nil {
		return
	}
	p = p[:min(int64(len(p)), maxSavedOutput-b.saved)]
	n, err := b.file.Write(p)
	b.saved += int64(n)
	if err != nil { // disk full: keep what is there
		b.file.Close()
		b.file = nil
	}
}

// finish closes the overflow file and returns its path, "" if there is none.
func (b *outputBuffer) finish() string {
	if b.file == nil {
		return ""
	}
	path, err := filepath.Abs(b.file.Name())
	if err != nil {
		path = b.file.Name()
	}
	b.file.Close()
	b.file = nil
	return path
}

// firstPart returns the first lines of s, at most maxLines and maxBytes.
func firstPart(s string, maxLines, maxBytes int) string {
	s = strings.ToValidUTF8(s[:min(len(s), maxBytes)], "")
	if lines := strings.SplitAfterN(s, "\n", maxLines+1); len(lines) > maxLines {
		s = strings.Join(lines[:maxLines], "")
	}
	return s
}

// lastPart returns the last lines of s, at most maxLines and maxBytes.
func lastPart(s string, maxLines, maxBytes int) string {
	s = strings.ToValidUTF8(s[max(len(s)-maxBytes, 0):], "")
	if lines := strings.SplitAfter(s, "\n"); len(lines) > maxLines {
		s = strings.Join(lines[len(lines)-maxLines:], "")
	}
	return s
}
