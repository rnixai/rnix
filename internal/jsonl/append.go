package jsonl

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"time"
)

// Appender adds whole lines to a file. A line that could not be written in full
// is removed again, so an interrupted or failed write never damages the lines
// around it, and writing continues once the cause (a full disk) is gone.
//
// A file must have one Appender at a time. It does no locking of its own.
type Appender struct {
	f    *os.File
	size int64 // end of the last complete line
	torn bool  // bytes of a failed write may follow size
}

// OpenAppend opens or creates path for appending. An incomplete last line, left
// by a process that died while writing, is removed first, and a file that
// Compress replaced is restored.
func OpenAppend(path string, perm os.FileMode) (*Appender, error) {
	if err := Restore(path); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, perm)
	if err != nil {
		return nil, err
	}
	a := &Appender{f: f}
	if err := a.repairTail(); err != nil {
		f.Close()
		return nil, fmt.Errorf("repair %s: %w", path, err)
	}
	return a, nil
}

func (a *Appender) repairTail() error {
	end, err := a.f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	a.size = end
	// Collect the bytes after the last newline, reading backwards.
	var tail []byte
	start := end
	for start > 0 {
		chunk := make([]byte, min(start, initialBufSize))
		if _, err := a.f.ReadAt(chunk, start-int64(len(chunk))); err != nil {
			return err
		}
		start -= int64(len(chunk))
		if i := bytes.LastIndexByte(chunk, '\n'); i >= 0 {
			start += int64(i) + 1
			tail = append(chunk[i+1:], tail...)
			break
		}
		tail = append(chunk, tail...)
	}
	if len(tail) == 0 {
		return nil
	}
	if json.Valid(tail) { // only the newline is missing
		if _, err := a.f.Write([]byte{'\n'}); err != nil {
			return err
		}
		a.size = end + 1
		return nil
	}
	log.Printf("[jsonl] %s: removing an incomplete last line (%d bytes)", a.f.Name(), len(tail))
	if err := a.f.Truncate(start); err != nil {
		return err
	}
	a.size = start
	return nil
}

// Append writes line, which must not contain a newline, and returns the offset
// it starts at.
func (a *Appender) Append(line []byte) (int64, error) {
	if a.torn {
		if err := a.f.Truncate(a.size); err != nil {
			return 0, fmt.Errorf("remove incomplete line: %w", err)
		}
		a.torn = false
	}
	// Ask the file rather than trust size: a second writer must not make a failed
	// write cut off its lines.
	end, err := a.f.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, err
	}
	a.size = end
	buf := make([]byte, 0, len(line)+1)
	buf = append(append(buf, line...), '\n')
	if _, err := a.f.Write(buf); err != nil {
		a.torn = a.f.Truncate(a.size) != nil
		return 0, err
	}
	offset := a.size
	a.size += int64(len(buf))
	return offset, nil
}

// Size returns the length of the file up to its last complete line.
func (a *Appender) Size() int64 { return a.size }

// ModTime returns the modification time of the file.
func (a *Appender) ModTime() (time.Time, error) {
	fi, err := a.f.Stat()
	if err != nil {
		return time.Time{}, err
	}
	return fi.ModTime(), nil
}

// Close closes the file.
func (a *Appender) Close() error { return a.f.Close() }
