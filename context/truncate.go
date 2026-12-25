package context

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/rnixai/rnix/internal/config"
)

// TruncateResult truncates content if it exceeds maxTokens.
// Returns the (possibly truncated) content and whether truncation occurred.
// If maxTokens <= 0, no truncation is performed.
func TruncateResult(content string, maxTokens int) (string, bool) {
	if maxTokens <= 0 || len(content) == 0 {
		return content, false
	}

	tokens := EstimateTokens(content)
	if tokens <= maxTokens {
		return content, false
	}

	// Binary search for the cut point that fits within maxTokens.
	// Start with a rough estimate based on the ratio.
	runes := []rune(content)
	ratio := float64(maxTokens) / float64(tokens)
	cutIdx := int(float64(len(runes)) * ratio)
	cutIdx = min(cutIdx, len(runes))

	// Refine: ensure we don't exceed maxTokens
	truncated := string(runes[:cutIdx])
	for EstimateTokens(truncated) > maxTokens && cutIdx > 0 {
		cutIdx -= max(cutIdx/10, 1)
		if cutIdx < 0 {
			cutIdx = 0
		}
		truncated = string(runes[:cutIdx])
	}

	return truncated, true
}

// FormatTruncationNotice returns a truncation notice message.
func FormatTruncationNotice(originalTokens, shownTokens int, overflowPath string) string {
	if overflowPath != "" {
		return fmt.Sprintf("\n[Truncated: original %d tokens, showing first %d tokens. Full content saved to %s]",
			originalTokens, shownTokens, overflowPath)
	}
	return fmt.Sprintf("\n[Truncated: original %d tokens, showing first %d tokens]",
		originalTokens, shownTokens)
}

// EndTruncatingAccumulator truncates long output by keeping the first headLines
// and last tailLines, inserting a truncation notice in between. Output that is
// far over maxChars (few but long lines) is cut by size instead, so the result
// stays within twice maxChars plus the notice.
func EndTruncatingAccumulator(content string, maxChars int, headLines int, tailLines int) (string, bool) {
	if maxChars <= 0 || len(content) <= maxChars {
		return content, false
	}

	lines := strings.Split(content, "\n")
	totalLines := len(lines)
	if totalLines > headLines+tailLines {
		head := strings.Join(lines[:headLines], "\n")
		tail := strings.Join(lines[totalLines-tailLines:], "\n")
		if len(head)+len(tail) <= 2*maxChars {
			notice := fmt.Sprintf("\n... [%d lines truncated, showing first %d + last %d lines] ...\n",
				totalLines-headLines-tailLines, headLines, tailLines)
			return head + notice + tail, true
		}
	}

	head := content[:runeBoundary(content, maxChars/2)]
	tail := content[runeBoundary(content, len(content)-maxChars/2):]
	notice := fmt.Sprintf("\n... [%d bytes truncated, showing first %d + last %d bytes] ...\n",
		len(content)-len(head)-len(tail), len(head), len(tail))
	return head + notice + tail, true
}

// runeBoundary returns the start of the character that contains byte i.
func runeBoundary(s string, i int) int {
	for back := 0; back < utf8.UTFMax && i-back > 0; back++ {
		if utf8.RuneStart(s[i-back]) {
			return i - back
		}
	}
	return i
}

// OverflowDir is where full copies of truncated output go.
func OverflowDir(baseDir string) string {
	return config.ScratchDir(baseDir, "overflow")
}

// WriteOverflow writes content to an overflow file for the given working directory.
// Returns the path to the overflow file.
// The filename is derived from the SHA256 hash of the content (first 16 hex chars).
func WriteOverflow(content string, baseDir string) (string, error) {
	overflowDir := OverflowDir(baseDir)
	if err := os.MkdirAll(overflowDir, 0o700); err != nil {
		return "", fmt.Errorf("create overflow dir: %w", err)
	}

	hash := sha256.Sum256([]byte(content))
	filename := fmt.Sprintf("%x", hash[:8]) // first 16 hex chars (8 bytes)
	path := filepath.Join(overflowDir, filename)

	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return "", fmt.Errorf("write overflow file: %w", err)
	}

	return path, nil
}
