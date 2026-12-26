package web

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"time"
)

// transport returns the settings shared by all clients of this package.
func transport() *http.Transport {
	return &http.Transport{
		DialContext:         (&net.Dialer{Timeout: httpTimeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: 10 * time.Second,
		MaxIdleConns:        100,
		IdleConnTimeout:     90 * time.Second,
	}
}

// NewSearchClient returns the client for search backends. The operator configures
// them, and they may well run on this machine, so any address is allowed. It
// uses the proxy given by HTTPS_PROXY, HTTP_PROXY and NO_PROXY.
func NewSearchClient() *http.Client {
	tr := transport()
	tr.Proxy = http.ProxyFromEnvironment
	return &http.Client{Timeout: httpTimeout, Transport: tr}
}

// fetchTransport fetches pages directly or through the proxy from the
// environment. A proxy makes the connection itself, out of reach of the check in
// the direct transport's dialer. So the name is resolved and checked here, and
// the proxy is given the checked address instead of the name.
type fetchTransport struct {
	direct       *http.Transport // refuses private addresses when it connects
	proxy        func(*http.Request) (*url.URL, error)
	lookup       func(ctx context.Context, host string) ([]netip.Addr, error)
	allowPrivate bool
}

func (t *fetchTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	proxy, err := t.proxy(req)
	if err != nil {
		return nil, fmt.Errorf("proxy settings: %w", err)
	}
	if proxy == nil || !canPin(req.URL, proxy) {
		return t.direct.RoundTrip(req)
	}

	addrs, err := t.checkedAddresses(req.Context(), req.URL.Hostname())
	if err != nil {
		return nil, err
	}
	port := req.URL.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[req.URL.Scheme]
	}
	// Not kept: its server name fits this host only.
	tr := t.direct.Clone()
	tr.DialContext = transport().DialContext // to the proxy, which may be on this machine
	tr.Proxy = http.ProxyURL(proxy)
	tr.TLSClientConfig.ServerName = req.URL.Hostname()
	tr.DisableKeepAlives = true
	for _, addr := range addrs {
		pinned := req.Clone(req.Context())
		if pinned.Host == "" {
			pinned.Host = req.URL.Host
		}
		pinned.URL.Host = net.JoinHostPort(addr.String(), port)
		var resp *http.Response
		if resp, err = tr.RoundTrip(pinned); err == nil {
			resp.Request = req
			return resp, nil
		}
		if req.Context().Err() != nil {
			break
		}
	}
	return nil, fmt.Errorf("through proxy %s: %w", proxy.Redacted(), err)
}

// canPin reports whether the proxy connects to the address in the request. For a
// plain http page an HTTP proxy replaces the Host header with that address, and
// the server would no longer know which site is meant. An HTTPS proxy would have
// its own certificate checked against the name of the site.
func canPin(target, proxy *url.URL) bool {
	for _, r := range target.Hostname() {
		if r > 127 {
			return false // the direct transport converts such names
		}
	}
	switch proxy.Scheme {
	case "socks5", "socks5h":
		return true
	case "https":
		return false
	}
	return target.Scheme == "https"
}

// checkedAddresses resolves host and returns the addresses that may be opened,
// IPv4 first because not every proxy has IPv6.
func (t *fetchTransport) checkedAddresses(ctx context.Context, host string) ([]netip.Addr, error) {
	addrs := []netip.Addr{}
	if ip, err := netip.ParseAddr(host); err == nil {
		addrs = append(addrs, ip)
	} else if addrs, err = t.lookup(ctx, host); err != nil {
		return nil, err
	}
	var allowed []netip.Addr
	refused := errors.New("no address found for " + host)
	for _, addr := range addrs {
		addr = addr.Unmap()
		if err := checkAddress(addr, t.allowPrivate); err != nil {
			refused = err
			continue
		}
		allowed = append(allowed, addr)
	}
	if len(allowed) == 0 {
		return nil, refused
	}
	slices.SortStableFunc(allowed, func(a, b netip.Addr) int { return a.BitLen() - b.BitLen() })
	return allowed, nil
}
