package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rnixai/rnix/vfs"
)

// scriptedServer answers list and initialize requests; the hooks decide the rest.
type scriptedServer struct {
	mu       sync.Mutex
	call     func(w http.ResponseWriter, id json.RawMessage)
	get      func(w http.ResponseWriter, n int) // n-th GET, from 1
	initFail bool
	gets     int
	replies  chan string // messages without a method
}

func (s *scriptedServer) set(fn func()) { s.mu.Lock(); defer s.mu.Unlock(); fn() }

func (s *scriptedServer) getCount() (n int) { s.set(func() { n = s.gets }); return n }

func (s *scriptedServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	call, get, initFail := s.call, s.get, s.initFail
	if r.Method == http.MethodGet {
		s.gets++
	}
	n := s.gets
	s.mu.Unlock()
	switch r.Method {
	case http.MethodGet:
		if get == nil {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		get(w, n)
		return
	case http.MethodDelete:
		return
	}
	body, _ := io.ReadAll(r.Body)
	var req struct {
		ID     json.RawMessage
		Method string
		Params struct{ Cursor string }
	}
	_ = json.Unmarshal(body, &req)
	result := ""
	switch req.Method {
	case "":
		s.replies <- string(body)
		w.WriteHeader(http.StatusAccepted)
		return
	case "initialize":
		if initFail {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Mcp-Session-Id", "s")
		result = `{"protocolVersion":"2025-06-18"}`
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
		return
	case "tools/list":
		result = `{"tools":[{"name":"a"},{"name":"b"}],"nextCursor":"2"}`
		if req.Params.Cursor == "2" {
			result = `{"tools":[{"name":"c"}]}`
		}
	case "resources/list":
		result = `{"resources":[{"uri":"x"}]}`
	default:
		call(w, req.ID)
		return
	}
	writeResult(w, req.ID, result)
}

func writeResult(w http.ResponseWriter, id json.RawMessage, result string) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, id, result)
}

func connectScripted(t *testing.T, s *scriptedServer, cfg vfs.MCPConfig) *HTTPTransport {
	t.Helper()
	s.replies = make(chan string, 10)
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	cfg.TransportType, cfg.URL = "http", srv.URL
	tr := NewHTTPTransport(cfg)
	if err := tr.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	return tr
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never happened: %s", what)
		}
	}
}

func TestHTTP_CountsAllPages(t *testing.T) {
	tr := connectScripted(t, &scriptedServer{}, vfs.MCPConfig{})
	if tr.ToolCount() != 3 || tr.ResourceCount() != 1 {
		t.Errorf("%d tools, %d resources", tr.ToolCount(), tr.ResourceCount())
	}
}

func TestHTTP_StatusFollowsTheServer(t *testing.T) {
	status := http.StatusOK
	s := &scriptedServer{}
	s.call = func(w http.ResponseWriter, id json.RawMessage) {
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		writeResult(w, id, "{}")
	}
	tr := connectScripted(t, s, vfs.MCPConfig{})
	for _, c := range []struct {
		status int
		alive  bool
	}{{200, true}, {503, false}, {200, true}, {401, false}, {200, true}} {
		status = c.status
		_, err := tr.Call(context.Background(), "tools/call", nil)
		if tr.Alive() != c.alive || (err == nil) != c.alive || (tr.Status() == vfs.MCPStatusConnected) != c.alive {
			t.Errorf("after %d: alive %v, status %v, err %v", c.status, tr.Alive(), tr.Status(), err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := tr.Call(ctx, "tools/call", nil); err == nil || !tr.Alive() {
		t.Errorf("a canceled call: err %v, alive %v", err, tr.Alive())
	}
	_ = tr.Close()
	if tr.Alive() || tr.Status() != vfs.MCPStatusDisconnected {
		t.Errorf("closed: alive %v, status %v", tr.Alive(), tr.Status())
	}
}

func TestHTTP_StreamStopsOnClientError(t *testing.T) {
	s := &scriptedServer{get: func(w http.ResponseWriter, _ int) { w.WriteHeader(http.StatusForbidden) }}
	tr := connectScripted(t, s, vfs.MCPConfig{})
	inTimeWait := make(chan struct{})
	go func() { tr.streamWG.Wait(); close(inTimeWait) }()
	select {
	case <-inTimeWait:
	case <-time.After(5 * time.Second):
		t.Fatal("still trying")
	}
	if n := s.getCount(); n != 1 {
		t.Errorf("%d attempts", n)
	}
	if tr.ReconnectCount() != 0 || !tr.Alive() {
		t.Errorf("reconnects %d, alive %v", tr.ReconnectCount(), tr.Alive())
	}
}

func TestHTTP_FailedStreamIsNotAReconnect(t *testing.T) {
	s := &scriptedServer{get: func(w http.ResponseWriter, _ int) { w.WriteHeader(http.StatusInternalServerError) }}
	tr := connectScripted(t, s, vfs.MCPConfig{})
	eventually(t, "a second attempt", func() bool { return s.getCount() >= 2 })
	if tr.ReconnectCount() != 0 {
		t.Errorf("reconnects = %d", tr.ReconnectCount())
	}
}

func TestHTTP_NewSessionGetsANewStream(t *testing.T) {
	expired := true
	s := &scriptedServer{get: func(w http.ResponseWriter, _ int) { w.WriteHeader(http.StatusNotFound) }}
	s.call = func(w http.ResponseWriter, id json.RawMessage) {
		if expired {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeResult(w, id, "{}")
	}
	tr := connectScripted(t, s, vfs.MCPConfig{})
	eventually(t, "the first stream", func() bool { return s.getCount() == 1 })
	s.set(func() { s.initFail = true })
	if _, err := tr.Call(context.Background(), "tools/call", nil); err == nil {
		t.Fatal("the call succeeded")
	}
	// The server is back: the next call must not depend on the lost session.
	s.set(func() { s.initFail = false })
	expired = false
	if _, err := tr.Call(context.Background(), "tools/call", nil); err != nil {
		t.Errorf("call after recovery: %v", err)
	}
	eventually(t, "a stream for the new session", func() bool { return s.getCount() == 2 })
	if tr.ReconnectCount() != 1 {
		t.Errorf("reconnects = %d", tr.ReconnectCount())
	}
}

func TestHTTP_LargeResults(t *testing.T) {
	var result string
	s := &scriptedServer{call: func(w http.ResponseWriter, id json.RawMessage) { writeResult(w, id, result) }}
	tr := connectScripted(t, s, vfs.MCPConfig{MaxOutputBytes: 1024})
	for name, r := range map[string]string{
		"text":    `{"content":[{"type":"text","text":"` + strings.Repeat("x", 5000) + `"}]}`,
		"no text": `{"content":[{"type":"image","data":"` + strings.Repeat("x", 5000) + `"}]}`,
	} {
		result = r
		res, err := tr.Call(context.Background(), "tools/call", nil)
		if err != nil || !json.Valid(res) || len(res) > 1024 {
			t.Errorf("%s: %d bytes, valid %v, %v", name, len(res), json.Valid(res), err)
		}
	}
	result = `"` + strings.Repeat("x", readSlack+2000) + `"`
	if _, err := tr.Call(context.Background(), "tools/call", nil); err == nil || !strings.Contains(err.Error(), "max_output_bytes") {
		t.Errorf("err = %v", err)
	}
}

func TestHTTP_AnswersServerRequests(t *testing.T) {
	s := &scriptedServer{call: func(w http.ResponseWriter, id json.RawMessage) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"method\":\"ping\"}\n\n", id)
		fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"ok\":true}}\n\n", id)
	}}
	tr := connectScripted(t, s, vfs.MCPConfig{})
	res, err := tr.Call(context.Background(), "tools/call", nil)
	if err != nil || !strings.Contains(string(res), "ok") {
		t.Errorf("%s, %v", res, err)
	}
	select {
	case got := <-s.replies:
		if !strings.Contains(got, `"result":{}`) {
			t.Errorf("reply = %s", got)
		}
	case <-time.After(5 * time.Second):
		t.Error("no reply")
	}
}
