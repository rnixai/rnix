package web

import (
	"strings"
	"testing"
)

// GBK / Latin-1 bytes are invalid UTF-8; lowercasing them used to shift offsets
// and slice out of range.
func TestConvert_NonUTF8PageDoesNotPanic(t *testing.T) {
	for name, word := range map[string]string{"gbk": "\xd6\xd0\xce\xc4", "latin1": "caf\xe9 ", "utf8": "中文", "shrinking": "K"} {
		page := "<html><body><p>" + strings.Repeat(word, 500) + "</p><SCRIPT>var a=1;</script>tail<style>x{}</STYLE></body></html>"
		out, err := (&simpleHTMLConverter{}).Convert(page)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if strings.Contains(out, "var a=1") || strings.Contains(out, "x{}") || !strings.Contains(out, "tail") {
			t.Errorf("%s: script/style not removed cleanly: %.80q", name, out[max(0, len(out)-80):])
		}
	}
}
