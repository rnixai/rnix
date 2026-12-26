package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rnixai/rnix/internal/types"
)

const fakeServerEnv = "RNIX_TEST_FAKE_LSP"

// TestFakeServer is not a test. It is run as an LSP server that behaves as the
// name of its directory says.
func TestFakeServer(t *testing.T) {
	if os.Getenv(fakeServerEnv) == "" {
		t.Skip("only run as a server")
	}
	defer os.Exit(0)
	dir, _ := os.Getwd()
	behavior := filepath.Base(dir)
	in := &Client{stdout: bufio.NewReader(os.Stdin)}
	send := func(msg string) { fmt.Printf("Content-Length: %d\r\n\r\n%s", len(msg), msg) }
	for {
		data, err := in.readMessage()
		if err != nil {
			return
		}
		var req struct {
			ID     *int64
			Method string
		}
		_ = json.Unmarshal(data, &req)
		switch {
		case req.Method == "initialize" && behavior == "never-starts":
			_, _ = io.Copy(io.Discard, os.Stdin)
			return
		case req.Method == "initialized" && behavior == "stops-reading":
			if _, err := os.Stat("restarted"); err != nil {
				_ = os.WriteFile("restarted", nil, 0o600)
				time.Sleep(time.Minute)
			}
		case req.Method == "textDocument/hover" && behavior == "crashes":
			return
		case req.Method == "textDocument/hover" && behavior == "no-answer":
			continue
		case req.Method == "textDocument/hover" && behavior == "asks-a-lot":
			for i := range 20000 {
				send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"client/registerCapability"}`, i))
			}
		}
		if req.ID != nil && req.Method != "" {
			send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"method":%q}}`, *req.ID, req.Method))
		}
	}
}

func fakeDriver(t *testing.T) *LspDriver {
	t.Helper()
	t.Setenv(fakeServerEnv, "1")
	d := NewDriverWithCommand(os.Args[0] + " -test.run=^TestFakeServer$")
	t.Cleanup(d.CloseAll)
	return d
}

func project(t *testing.T, behavior, content string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), behavior)
	save(t, filepath.Join(dir, "a.go"), content)
	return dir
}

func shorten(t *testing.T, v *time.Duration, d time.Duration) {
	t.Helper()
	old := *v
	*v = d
	t.Cleanup(func() { *v = old })
}

// ask returns the outcome of a hover request, which must come soon.
func ask(t *testing.T, d *LspDriver, ctx context.Context, dir string) error {
	t.Helper()
	result := make(chan error, 1)
	go func() {
		_, err := d.execute(ctx, dir, lspRequest{Operation: "hover", FilePath: "a.go", Line: 1, Character: 1})
		result <- err
	}()
	select {
	case err := <-result:
		return err
	case <-time.After(15 * time.Second):
		t.Fatalf("no result for %s", dir)
		return nil
	}
}

func codeOf(err error) types.ErrCode {
	if de, ok := errors.AsType[*types.DriverError](err); ok {
		return de.Code
	}
	return ""
}

func TestServers_DoNotWaitForEachOther(t *testing.T) {
	d := fakeDriver(t)
	stuck := project(t, "never-starts", "package a")
	result := make(chan error, 1)
	go func() {
		_, err := d.execute(context.Background(), stuck, lspRequest{Operation: "workspaceSymbol", Query: "x"})
		result <- err
	}()
	time.Sleep(200 * time.Millisecond)
	if err := ask(t, d, context.Background(), project(t, "ok", "package a")); err != nil {
		t.Errorf("another directory: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := ask(t, d, ctx, stuck); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("waiting for the same server: %v", err)
	}
	d.CloseAll()
	select {
	case err := <-result:
		if err == nil {
			t.Error("the stuck server started")
		}
	case <-time.After(10 * time.Second):
		t.Error("CloseAll did not stop the start")
	}
}

func TestServers_Timeouts(t *testing.T) {
	d := fakeDriver(t)
	shorten(t, &requestTimeout, 500*time.Millisecond)
	if err := ask(t, d, context.Background(), project(t, "no-answer", "package a")); codeOf(err) != types.ErrTimeout {
		t.Errorf("no answer: %v", err)
	}
	shorten(t, &initTimeout, 300*time.Millisecond)
	if err := ask(t, d, context.Background(), project(t, "never-starts", "package a")); codeOf(err) != types.ErrServiceUnavailable {
		t.Errorf("no start: %v", err)
	}
}

func TestServers_CrashedServerIsReapedAndReplaced(t *testing.T) {
	d := fakeDriver(t)
	dir := project(t, "crashes", "package a")
	if err := ask(t, d, context.Background(), dir); err == nil {
		t.Fatal("the server did not crash")
	}
	first := d.slots[dir].client
	select {
	case <-first.exited:
	case <-time.After(5 * time.Second):
		t.Error("the crashed server was not reaped")
	}
	if _, err := d.execute(context.Background(), dir, lspRequest{Operation: "workspaceSymbol", Query: "x"}); err != nil {
		t.Errorf("next request: %v", err)
	}
	if d.slots[dir].client == first {
		t.Error("the dead client is still used")
	}
}

func TestServers_CancelEndsBlockedWrite(t *testing.T) {
	d := fakeDriver(t)
	dir := project(t, "stops-reading", "package a // "+strings.Repeat("x", 1<<20))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := ask(t, d, ctx, dir); err == nil {
		t.Fatal("the request succeeded")
	}
	if err := ask(t, d, context.Background(), dir); err != nil {
		t.Errorf("next request: %v", err)
	}
}

func TestServers_ManyServerRequests(t *testing.T) {
	d := fakeDriver(t)
	if err := ask(t, d, context.Background(), project(t, "asks-a-lot", "package a")); err != nil {
		t.Error(err)
	}
}

func TestSplitCommand(t *testing.T) {
	dir := t.TempDir()
	spaced := filepath.Join(dir, "my server")
	if err := os.WriteFile(spaced, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for in, want := range map[string]string{
		"":                              "gopls []",
		" pyright-langserver  --stdio ": "pyright-langserver [--stdio]",
		"gopls -remote=auto serve":      "gopls [-remote=auto serve]",
		spaced:                          spaced + " []",
	} {
		if os.PathSeparator == '\\' && in == spaced {
			continue // not executable there
		}
		name, args := splitCommand(in)
		if got := fmt.Sprintf("%s %v", name, args); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}
