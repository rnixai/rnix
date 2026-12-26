package fs

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	rnixctx "github.com/rnixai/rnix/context"
	"github.com/rnixai/rnix/internal/types"
)

const (
	// maxReadRangeTokens leaves room for the notice below maxReadFileTokens.
	maxReadRangeTokens = maxReadFileTokens - 1000
	// maxReadLineBytes is how much of a single line is kept.
	maxReadLineBytes = 64 * 1024
)

// execRead returns lines offset..offset+limit-1 (1-based) of a file. Unlike a
// plain read it can reach any part of a file of any size.
func (f *HostFSFile) execRead(ctx context.Context, req writeRequest) ([]byte, error) {
	device := "/dev/fs"
	if req.Offset < 0 || req.Limit < 0 {
		return nil, types.NewDriverError("Read", device, fmt.Errorf("offset and limit must not be negative"), types.ErrInvalid)
	}
	if err := newProtection(f.workDir).check("Read", f.path); err != nil {
		return nil, err
	}
	file, info, err := openRegular("Read", device, f.path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	first := max(req.Offset, 1)
	br := bufio.NewReaderSize(file, 64*1024)
	if head, _ := br.Peek(binarySniffBytes); isBinary(head) {
		return []byte(binaryNotice(info.Size())), nil
	}
	var out strings.Builder
	line, tokens, more := 0, 0, false
	for {
		text, n, err := readLineCapped(br, maxReadLineBytes)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, mapOSError("Read", device, err)
		}
		if n == 0 {
			break // end of file
		}
		line++
		if line%256 == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if line < first {
			continue
		}
		if req.Limit > 0 && line >= first+req.Limit {
			more = true
			break
		}
		if n > maxReadLineBytes {
			text += fmt.Sprintf("… [line cut: first %d of %d bytes shown]\n", maxReadLineBytes, n)
		}
		cost := rnixctx.EstimateTokens(text)
		if out.Len() > 0 && tokens+cost > maxReadRangeTokens {
			more = true
			break
		}
		tokens += cost
		out.WriteString(text)
	}

	switch {
	case out.Len() == 0 && line == 0:
		out.WriteString("[File is empty]")
	case out.Len() == 0:
		fmt.Fprintf(&out, "[offset %d is past the end: the file has %d lines]", first, line)
	case more:
		// line is the first one not shown.
		fmt.Fprintf(&out, "\n[Showing lines %d-%d. Continue with offset=%d]", first, line-1, line)
	}
	return []byte(out.String()), nil
}

// openRegular opens a regular file. Opening a named pipe would block until
// something writes to it, and devices can be endless.
func openRegular(op, device, path string) (*os.File, os.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, mapOSError(op, device, err)
	}
	if info.IsDir() {
		return nil, nil, types.NewDriverError(op, device, fmt.Errorf("is a directory; use Glob with pattern \"*\" to enumerate"), types.ErrIsDirectory)
	}
	if !info.Mode().IsRegular() {
		return nil, nil, types.NewDriverError(op, device, fmt.Errorf("%s is not a regular file (%s)", path, info.Mode().Type()), types.ErrInvalid)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, mapOSError(op, device, err)
	}
	return file, info, nil
}

// readLineCapped reads one line including its newline. It keeps at most limit
// bytes of it and returns the full length as n; n is 0 only at the end of file.
func readLineCapped(br *bufio.Reader, limit int) (string, int, error) {
	var buf []byte
	n := 0
	for {
		chunk, err := br.ReadSlice('\n')
		n += len(chunk)
		if room := limit - len(buf); room > 0 {
			buf = append(buf, chunk[:min(room, len(chunk))]...)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if n > limit {
			// The cut may have split a character.
			for len(buf) > 0 && !utf8.RuneStart(buf[len(buf)-1]) {
				buf = buf[:len(buf)-1]
			}
			if len(buf) > 0 && buf[len(buf)-1] >= utf8.RuneSelf {
				buf = buf[:len(buf)-1]
			}
		}
		return string(buf), n, err
	}
}
