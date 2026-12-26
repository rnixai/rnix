package kernel

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestResultPreview_CutsBetweenCharacters(t *testing.T) {
	got := resultPreview("x" + strings.Repeat("字", 300))
	if !utf8.ValidString(got) || !strings.HasSuffix(got, "(truncated, 901 bytes total)") {
		t.Errorf("got %q", got)
	}
	if got := resultPreview("short"); got != "short" {
		t.Errorf("got %q", got)
	}
}
