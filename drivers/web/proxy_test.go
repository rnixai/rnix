package web

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
)

// connectProxy is an HTTP proxy that records which targets it is asked for and
// connects all of them to backend.
func connectProxy(t *testing.T, backend string) (*url.URL, *[]string) {
	t.Helper()
	var targets []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targets = append(targets, r.Method+" "+r.Host)
		if r.Method != http.MethodConnect {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		up, err := net.Dial("tcp", backend)
		if err != nil {
			t.Error(err)
			return
		}
		defer up.Close()
		down, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer down.Close()
		_, _ = io.WriteString(down, "HTTP/1.1 200 OK\r\n\r\n")
		go func() { _, _ = io.Copy(up, down) }()
		_, _ = io.Copy(down, up)
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	return u, &targets
}

func proxiedClient(proxy *url.URL, addrs ...string) (*http.Client, *fetchTransport) {
	client := NewFetchClient(false)
	ft := client.Transport.(*fetchTransport)
	ft.proxy = http.ProxyURL(proxy)
	ft.lookup = func(context.Context, string) ([]netip.Addr, error) {
		var out []netip.Addr
		for _, a := range addrs {
			out = append(out, netip.MustParseAddr(a))
		}
		return out, nil
	}
	return client, ft
}

func TestFetchThroughProxy_ConnectsToCheckedAddress(t *testing.T) {
	var host, sni string
	page := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host = r.Host
		_, _ = w.Write([]byte("page"))
	}))
	page.TLS = &tls.Config{GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) { sni = h.ServerName; return nil, nil }}
	page.StartTLS()
	defer page.Close()
	proxy, targets := connectProxy(t, page.Listener.Addr().String())

	// The certificate of the test server is not trusted, which also shows that the
	// certificate is still verified behind the proxy.
	client, _ := proxiedClient(proxy, "2001:db8::1", "10.0.0.8", "93.184.216.34")
	_, err := client.Get("https://site.example/x")
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Errorf("err = %v, want a certificate error", err)
	}
	want := []string{"CONNECT 93.184.216.34:443", "CONNECT [2001:db8::1]:443"}
	if strings.Join(*targets, ",") != strings.Join(want, ",") {
		t.Errorf("proxy was asked for %q, want %q", *targets, want)
	}
	if sni != "site.example" {
		t.Errorf("TLS server name = %q", sni)
	}
	if host != "" {
		t.Error("a request went out over an unverified connection")
	}
}

func TestFetchThroughProxy_ReturnsPage(t *testing.T) {
	page := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old" {
			http.Redirect(w, r, "/new", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, "host "+r.Host)
	}))
	defer page.Close()
	proxy, _ := connectProxy(t, page.Listener.Addr().String())
	client, ft := proxiedClient(proxy, "93.184.216.34")
	ft.direct.TLSClientConfig.RootCAs = x509.NewCertPool()
	ft.direct.TLSClientConfig.RootCAs.AddCert(page.Certificate())
	got, err := NewDriverWithOptions(DriverOpts{HTTPClient: client}).fetch(context.Background(), "https://example.com/old", "")
	if err != nil || got != "host example.com" {
		t.Errorf("got %q, %v", got, err)
	}
}

func TestFetchThroughProxy_RefusesPrivateNetwork(t *testing.T) {
	proxy, targets := connectProxy(t, "127.0.0.1:1")
	for _, addr := range []string{"127.0.0.1", "10.0.0.8", "169.254.169.254", "::1"} {
		client, _ := proxiedClient(proxy, addr)
		d := NewDriverWithOptions(DriverOpts{HTTPClient: client})
		if _, err := d.fetch(context.Background(), "https://rebind.example/", ""); err == nil || !errors.Is(err, errPrivateAddress) && !strings.Contains(err.Error(), errPrivateAddress.Error()) {
			t.Errorf("%s: %v", addr, err)
		}
	}
	client, _ := proxiedClient(proxy)
	if _, err := client.Get("https://169.254.169.254/latest"); !errors.Is(err, errPrivateAddress) {
		t.Errorf("address in the URL: %v", err)
	}
	// Plain http pages go out directly, where the dialer checks.
	if _, err := client.Get("http://127.0.0.1:1/"); !errors.Is(err, errPrivateAddress) {
		t.Errorf("plain http: %v", err)
	}
	if len(*targets) != 0 {
		t.Errorf("the proxy was asked for %q", *targets)
	}
}

func TestSearchClient_UsesProxyFromEnvironment(t *testing.T) {
	tr, ok := NewSearchClient().Transport.(*http.Transport)
	if !ok || tr.Proxy == nil || tr.IdleConnTimeout == 0 {
		t.Errorf("transport = %+v", tr)
	}
}
