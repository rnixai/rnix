package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rnixai/rnix/vfs"
)

func TestHTTPTransport_KeepsHeadersAtOrigin(t *testing.T) {
	var leaked atomic.Value
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { leaked.Store(r.Header.Get("X-Api-Key")) }))
	defer other.Close()
	mock := newMockHTTPServer(t, &mockStreamableHTTPServer{noGetStream: true})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()

	tr := NewHTTPTransport(vfs.MCPConfig{TransportType: "http", URL: srv.URL, Headers: map[string]string{"X-Api-Key": "secret"}})
	err := tr.Connect(context.Background())
	if err == nil || !strings.Contains(err.Error(), "refusing to send") {
		t.Errorf("Connect = %v, want a refusal", err)
	}
	if v := leaked.Load(); v != nil {
		t.Errorf("the other server got %q", v)
	}

	// Without configured headers there is nothing to protect.
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, mock.URL, http.StatusTemporaryRedirect)
	}))
	defer plain.Close()
	tr = NewHTTPTransport(vfs.MCPConfig{TransportType: "http", URL: plain.URL})
	if err := tr.Connect(context.Background()); err != nil {
		t.Errorf("Connect without headers: %v", err)
	}
	_ = tr.Close()
}
