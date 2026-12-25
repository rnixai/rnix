package fs

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"
)

// maxBraceExpansions bounds what one {a,b} pattern may expand to.
const maxBraceExpansions = 1024

// globMatcher is a compiled glob: one segment list per brace alternative.
type globMatcher [][]string

// compileGlob parses a glob with *, ?, [...], {a,b} (nestable) and ** (any number
// of path segments).
func compileGlob(pattern string) (globMatcher, error) {
	alternatives, err := expandBraces(filepath.ToSlash(pattern))
	if err != nil {
		return nil, err
	}
	m := make(globMatcher, 0, len(alternatives))
	for _, alt := range alternatives {
		var segs []string
		for seg := range strings.SplitSeq(alt, "/") {
			if seg == "" || seg == "." {
				continue
			}
			if seg == "**" && len(segs) > 0 && segs[len(segs)-1] == "**" {
				continue
			}
			if _, err := path.Match(seg, ""); err != nil {
				return nil, fmt.Errorf("invalid glob pattern %q: %w", pattern, err)
			}
			segs = append(segs, seg)
		}
		if len(segs) > 0 {
			m = append(m, segs)
		}
	}
	return m, nil
}

func (m globMatcher) match(name string) bool {
	segs := strings.Split(filepath.ToSlash(name), "/")
	for _, pattern := range m {
		if matchSegments(pattern, segs) {
			return true
		}
	}
	return false
}

func matchSegments(pattern, name []string) bool {
	for len(pattern) > 0 {
		if pattern[0] == "**" {
			if len(pattern) == 1 {
				return len(name) > 0
			}
			for i := range name {
				if matchSegments(pattern[1:], name[i:]) {
					return true
				}
			}
			return false
		}
		if len(name) == 0 {
			return false
		}
		if ok, _ := path.Match(pattern[0], name[0]); !ok {
			return false
		}
		pattern, name = pattern[1:], name[1:]
	}
	return len(name) == 0
}

// matchGlob matches a relative path against a glob pattern.
func matchGlob(pattern, name string) bool {
	m, err := compileGlob(pattern)
	return err == nil && m.match(name)
}

// expandBraces expands {a,b} groups. Braces without a comma or without a partner
// are literal, as in a shell.
func expandBraces(pattern string) ([]string, error) {
	out := []string{}
	var expand func(prefix, rest string) error
	expand = func(prefix, rest string) error {
		open, end, parts := findBraceGroup(rest)
		if parts == nil {
			if len(out) >= maxBraceExpansions {
				return fmt.Errorf("glob pattern %q has too many {a,b} alternatives", pattern)
			}
			out = append(out, prefix+rest)
			return nil
		}
		for _, part := range parts {
			// The alternative may hold further groups, so it stays in the rest.
			if err := expand(prefix+rest[:open], part+rest[end+1:]); err != nil {
				return err
			}
		}
		return nil
	}
	if err := expand("", pattern); err != nil {
		return nil, err
	}
	return out, nil
}

// findBraceGroup returns the first {a,b} group of s: the positions of its braces
// and its top-level alternatives. parts is nil if there is none.
func findBraceGroup(s string) (open, end int, parts []string) {
	for open = 0; open < len(s); open++ {
		if s[open] == '\\' {
			open++
			continue
		}
		if s[open] != '{' {
			continue
		}
		depth, start := 0, open+1
		parts = nil
		for i := open; i < len(s); i++ {
			switch s[i] {
			case '\\':
				i++
			case '{':
				depth++
			case ',':
				if depth == 1 {
					parts = append(parts, s[start:i])
					start = i + 1
				}
			case '}':
				depth--
				if depth == 0 {
					if parts != nil {
						return open, i, append(parts, s[start:i])
					}
					i = len(s) // no comma: literal braces
				}
			}
		}
	}
	return 0, 0, nil
}
