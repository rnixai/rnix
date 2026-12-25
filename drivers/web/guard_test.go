package web

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rnixai/rnix/internal/types"
	"github.com/rnixai/rnix/vfs"
)

func fetchURL(t *testing.T, d *WebDriver, url string) (string, error) {
	t.Helper()
	f, err := FileFactory(d)("", vfs.O_RDWR, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Write(context.Background(), []byte(`{"url":"`+url+`"}`)); err != nil {
		return "", err
	}
	data, err := f.Read(1 << 20)
	return string(data), err
}

func countingServer(t *testing.T, h http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestFetch_RefusesPrivateNetwork(t *testing.T) {
	srv, hits := countingServer(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("internal")) })
	url := strings.Replace(srv.URL, "127.0.0.1", "localhost", 1) // through a name

	_, err := fetchURL(t, NewDriverWithOptions(DriverOpts{}), url)
	de, ok := errors.AsType[*types.DriverError](err)
	if !ok || de.Code != types.ErrPermission || !strings.Contains(err.Error(), "allow_private_network") {
		t.Errorf("got %v, want a permission error that names the setting", err)
	}
	if hits.Load() != 0 {
		t.Error("the server was reached")
	}

	if text, err := fetchURL(t, NewDriverWithOptions(DriverOpts{HTTPClient: NewFetchClient(true)}), url); err != nil || text != "internal" {
		t.Errorf("with private addresses allowed: %q, %v", text, err)
	}
}

func TestFetch_DoesNotFollowToAnotherSite(t *testing.T) {
	target, hits := countingServer(t, func(http.ResponseWriter, *http.Request) {})
	from, _ := countingServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/same":
			http.Redirect(w, r, "/page", http.StatusFound)
		case "/page":
			_, _ = w.Write([]byte("moved here"))
		default:
			http.Redirect(w, r, target.URL+"/x", http.StatusFound)
		}
	})
	d := NewDriverWithOptions(DriverOpts{HTTPClient: NewFetchClient(true)})
	text, err := fetchURL(t, d, from.URL+"/other")
	if err != nil || !strings.Contains(text, "Cross-domain redirect") || !strings.Contains(text, target.URL+"/x") {
		t.Errorf("got %q, %v", text, err)
	}
	if hits.Load() != 0 {
		t.Error("the redirect was followed")
	}
	if text, err := fetchURL(t, d, from.URL+"/same"); err != nil || text != "moved here" {
		t.Errorf("redirect within a site: %q, %v", text, err)
	}
}

func TestCheckAddress(t *testing.T) {
	for ip, want := range map[string][2]bool{ // allowed by default, with allow_private_network
		"1.1.1.1": {true, true}, "198.18.0.7": {true, true}, "2606:4700::1111": {true, true},
		"127.0.0.1": {false, true}, "10.1.2.3": {false, true}, "192.168.1.1": {false, true}, "100.100.100.200": {false, true},
		"::1": {false, true}, "::ffff:127.0.0.1": {false, true}, "fd00::1": {false, true}, "0.0.0.0": {false, true},
		"169.254.169.254": {false, false}, "fe80::1": {false, false}, "::ffff:169.254.169.254": {false, false},
	} {
		addr := netip.MustParseAddr(ip)
		if got := [2]bool{checkAddress(addr, false) == nil, checkAddress(addr, true) == nil}; got != want {
			t.Errorf("%s: got %v, want %v", ip, got, want)
		}
	}
}

func TestIsCrossDomainRedirect_WWW(t *testing.T) {
	if isCrossDomainRedirect("https://example.com/a", "https://www.Example.com/a") {
		t.Error("www. counts as another site")
	}
	if !isCrossDomainRedirect("https://example.com/a", "https://example.com:8443/a") {
		t.Error("another port counts as the same site")
	}
}
