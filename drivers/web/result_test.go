package web

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestFetch_LimitsCharacters(t *testing.T) {
	for name, page := range map[string]string{
		"ascii":      strings.Repeat("a", 1<<20),
		"multi-byte": strings.Repeat("字", 1<<17),
	} {
		client := newMockHTTPClient(func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/plain"}}, Body: io.NopCloser(strings.NewReader(page)), Request: req}, nil
		})
		got, err := NewDriverWithOptions(DriverOpts{HTTPClient: client}).fetch(context.Background(), "https://a.example/", "")
		if err != nil {
			t.Fatal(err)
		}
		if n := utf8.RuneCountInString(got); n < maxResultChars || n > maxResultChars+200 || !utf8.ValidString(got) {
			t.Errorf("%s: %d characters", name, n)
		}
		if !strings.Contains(got, "[Truncated") {
			t.Errorf("%s: no notice", name)
		}
	}
	if got := limitResult("short", false); got != "short" {
		t.Errorf("got %q", got)
	}
	if got := limitResult("short", true); !strings.Contains(got, "[Truncated") {
		t.Errorf("got %q", got)
	}
}

func TestStripTags_KeepsText(t *testing.T) {
	for in, want := range map[string]string{
		"if a < b and c > d <b>bold</b>":  "if a < b and c > d bold",
		"x<!-- a > b -->y":                "xy",
		"1 <2, i<=3":                      "1 <2, i<=3",
		"end <":                           "end <",
		"no closing <b tag":               "no closing <b tag",
		"<!DOCTYPE html><P class=x>p</P>": "p",
	} {
		if got := stripTags(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}
