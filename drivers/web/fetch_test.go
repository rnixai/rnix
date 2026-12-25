package web

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestFetch_FallsBackToHTTP(t *testing.T) {
	var asked []string
	client := newMockHTTPClient(func(req *http.Request) (*http.Response, error) {
		asked = append(asked, req.URL.String())
		if req.URL.Scheme == "https" {
			return nil, errors.New("connection refused")
		}
		return &http.Response{
			StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/plain"}},
			Body: io.NopCloser(strings.NewReader("plain")), Request: req,
		}, nil
	})
	d := NewDriverWithOptions(DriverOpts{HTTPClient: client, Converter: &mockConverter{}})

	for range 2 { // the second answer comes from the cache
		got, err := d.fetch(context.Background(), "http://intranet.example/x", "")
		if err != nil || got != "plain" {
			t.Fatalf("got %q, %v", got, err)
		}
	}
	if len(asked) != 2 || asked[0] != "https://intranet.example/x" || asked[1] != "http://intranet.example/x" {
		t.Errorf("requests = %v", asked)
	}

	asked = nil
	if _, err := d.fetch(context.Background(), "https://intranet.example/y", ""); err == nil || len(asked) != 1 {
		t.Errorf("an https URL must not be downgraded: err = %v, requests = %v", err, asked)
	}
}
