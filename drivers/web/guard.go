package web

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// errPrivateAddress is returned for a page on this machine or its networks. Web
// pages can talk an agent into fetching any URL, and services there often trust
// everyone who can reach them.
var errPrivateAddress = errors.New("private network address")

var carrierNAT = netip.MustParsePrefix("100.64.0.0/10")

// NewFetchClient returns the client that WebFetch uses. It checks the address
// that is really connected to, so neither a DNS name nor a redirect gets around
// it. Unless allowPrivate is set it refuses loopback and private networks;
// link-local addresses, where cloud machines serve credentials, always.
//
// 198.18.0.0/15 is allowed: local proxies in fake-IP mode resolve every name to it.
func NewFetchClient(allowPrivate bool) *http.Client {
	dialer := &net.Dialer{
		Timeout:   httpTimeout,
		KeepAlive: 30 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil {
				return fmt.Errorf("unexpected address %q: %w", address, err)
			}
			return checkAddress(ap.Addr(), allowPrivate)
		},
	}
	return &http.Client{
		Timeout: httpTimeout,
		Transport: &http.Transport{
			DialContext:     dialer.DialContext,
			TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
		},
	}
}

// defaultHTTPClient is for search backends. The operator configures them, and
// they may well run on this machine.
func defaultHTTPClient() *http.Client {
	return &http.Client{
		Timeout:   httpTimeout,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}},
	}
}

func checkAddress(ip netip.Addr, allowPrivate bool) error {
	ip = ip.Unmap()
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return fmt.Errorf("%w: %s is link-local", errPrivateAddress, ip)
	}
	if !allowPrivate && (ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || carrierNAT.Contains(ip)) {
		return fmt.Errorf("%w: WebFetch does not open %s. To allow it, set web.allow_private_network: true in the global config.yaml and restart the daemon", errPrivateAddress, ip)
	}
	return nil
}

// stopAtOtherSites makes client return a redirect to another site instead of
// following it. Other implementations of HTTPClient are returned as they are.
func stopAtOtherSites(client HTTPClient) HTTPClient {
	hc, ok := client.(*http.Client)
	if !ok {
		return client
	}
	c := *hc
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		if !sameSite(via[0].URL, req.URL) {
			return http.ErrUseLastResponse
		}
		return nil
	}
	return &c
}

// sameSite reports whether two URLs have the same host, ignoring a leading "www.".
func sameSite(a, b *url.URL) bool {
	host := func(u *url.URL) string { return strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.") }
	return host(a) == host(b) && a.Port() == b.Port()
}
