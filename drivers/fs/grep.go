package fs

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	// maxGrepLineBytes is how much of a single line is searched.
	maxGrepLineBytes = 1024 * 1024
	// maxGrepLineShown is how much of a matching line is returned.
	maxGrepLineShown = 500
	// binarySniffBytes is how much of a file decides whether it is binary.
	binarySniffBytes = 512
)

// matchedLine represents a matched line for content output mode.
type matchedLine struct {
	Line    int
	Content string
}

// lineMatcher searches one file line by line, so its size does not matter.
type lineMatcher struct {
	re      *regexp.Regexp
	mode    string // Grep output mode
	context int    // lines around a match (content mode)
	limit   int    // most lines to return (content mode)

	count int           // matching lines; at most 1 in files_with_matches mode
	lines []matchedLine // content mode
	cut   bool          // a line was longer than maxGrepLineBytes
}

// scan searches the file at path. Binary files have no matches.
func (m *lineMatcher) scan(ctx context.Context, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 64*1024)
	if head, _ := br.Peek(binarySniffBytes); isBinary(head) {
		return nil
	}

	var before []matchedLine // context lines that wait for a match
	after := 0               // context lines still to add after a match
	for n := 1; ; n++ {
		if n%256 == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		text, size, err := readLineCapped(br, maxGrepLineBytes)
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if size == 0 {
			return nil
		}
		m.cut = m.cut || size > maxGrepLineBytes
		text = strings.TrimSuffix(strings.TrimSuffix(text, "\n"), "\r")
		matched := m.re.MatchString(text)
		if matched {
			m.count++
		}
		switch m.mode {
		case "files_with_matches":
			if matched {
				return nil
			}
		case "content":
			line := matchedLine{Line: n, Content: shortenLine(text)}
			switch {
			case matched:
				m.lines = append(append(m.lines, before...), line)
				before, after = nil, m.context
			case after > 0:
				m.lines = append(m.lines, line)
				after--
			case m.context > 0:
				if before = append(before, line); len(before) > m.context {
					before = before[1:]
				}
			}
			if len(m.lines) >= m.limit {
				m.lines = m.lines[:m.limit]
				return nil
			}
		}
	}
}

// shortenLine cuts a line to maxGrepLineShown bytes at a character boundary.
func shortenLine(s string) string {
	if len(s) <= maxGrepLineShown {
		return s
	}
	end := maxGrepLineShown
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + "…"
}

// isBinary reports whether data, the start of a file, holds a null byte.
func isBinary(data []byte) bool {
	return bytes.IndexByte(data[:min(len(data), binarySniffBytes)], 0) >= 0
}

func binaryNotice(size int64) string {
	return fmt.Sprintf("[Binary file, %d bytes. Its content is not shown]", size)
}

// listSome joins the first few names.
func listSome(names []string) string {
	const most = 5
	if len(names) <= most {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:most], ", "), len(names)-most)
}
