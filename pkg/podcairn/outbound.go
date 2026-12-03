package podcairn

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Reject all special-purpose ranges, including the globally reachable anycast
// exceptions. Keep this list checked against IANA's IPv4/IPv6 special registries.
var deniedNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"), netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.31.196.0/24"), netip.MustParsePrefix("192.52.193.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("192.175.48.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/3"),
	netip.MustParsePrefix("2001::/23"), netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("2620:4f:8000::/48"),
	netip.MustParsePrefix("3ffe::/16"), netip.MustParsePrefix("3fff::/20"),
}

var globalIPv6 = netip.MustParsePrefix("2000::/3")

var (
	errOutboundPolicy = errors.New("outbound destination denied")
	errOutboundFetch  = errors.New("outbound request failed")
	errBodyLimit      = errors.New("response exceeds byte limit")
	errBodyRead       = errors.New("response body incomplete or unreadable")
)

const maxLocatorBytes = 8 << 10

func publicAddress(addr netip.Addr) bool {
	addr = addr.Unmap()
	if addr.Zone() != "" || !addr.IsGlobalUnicast() || (addr.Is6() && !globalIPv6.Contains(addr)) {
		return false
	}
	for _, prefix := range deniedNetworks {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

func validDNSHost(host string) bool {
	if len(host) > 253 || !strings.Contains(host, ".") || strings.HasSuffix(host, ".") {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

func validateLocator(u *url.URL) error {
	if u == nil || len(u.String()) > maxLocatorBytes || u.Scheme != "https" || u.Opaque != "" || u.User != nil || u.Fragment != "" || !validDNSHost(u.Hostname()) || (u.Host != u.Hostname() && u.Host != u.Hostname()+":443") {
		return errOutboundPolicy
	}
	return nil
}

// Resolver and dialer are injected only in tests. The resolver result is
// validated in full before any literal-IP connection is attempted; no second
// lookup can change the chosen destination. TLS still verifies the URL host.
type lookupIP func(context.Context, string, string) ([]netip.Addr, error)
type dialIP func(context.Context, string, string) (net.Conn, error)

func checkedDial(resolve lookupIP, dial dialIP) dialIP {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		host, port, err := net.SplitHostPort(address)
		if err != nil || port != "443" || !validDNSHost(host) {
			return nil, errOutboundPolicy
		}
		// An absolute DNS name prevents search-domain expansion.
		ips, err := resolve(ctx, "ip", host+".")
		if err != nil || len(ips) == 0 || len(ips) > 64 {
			return nil, errOutboundFetch
		}
		for _, ip := range ips {
			if !publicAddress(ip) {
				return nil, errOutboundPolicy
			}
		}
		for _, ip := range ips {
			ip = ip.Unmap()
			conn, err := dial(ctx, network, net.JoinHostPort(ip.String(), port))
			if err != nil {
				continue
			}
			peer, ok := conn.RemoteAddr().(*net.TCPAddr)
			if !ok || peer.AddrPort().Addr().Unmap() != ip || peer.Port != 443 {
				_ = conn.Close()
				return nil, errOutboundPolicy
			}
			return conn, nil
		}
		return nil, errOutboundFetch
	}
}

func checkedRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > 5 || validateLocator(req.URL) != nil {
		return errOutboundPolicy
	}
	// Never carry conditionals to a different effective resource. No ambient
	// cookies, Authorization or Referer are needed for query-authenticated feeds.
	req.Header.Del("Referer")
	req.Header.Del("Authorization")
	req.Header.Del("Cookie")
	req.Header.Del("Proxy-Authorization")
	req.Header.Del("If-None-Match")
	req.Header.Del("If-Modified-Since")
	// Do not drain redirect bodies outside the bounded final-body reader.
	if req.Response != nil && req.Response.Body != nil {
		if req.Response.Body.Close() != nil {
			return errOutboundFetch
		}
	}
	return nil
}

type checkedClient struct {
	ctx    context.Context
	http   *http.Client
	budget *passBudget
}

func newCheckedClient(ctx context.Context) *checkedClient {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		DialContext:         checkedDial(net.DefaultResolver.LookupNetIP, dialer.DialContext),
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 15 * time.Second,
		MaxResponseHeaderBytes: 32 << 10, MaxIdleConns: 8, MaxIdleConnsPerHost: 2,
		MaxConnsPerHost: 2, IdleConnTimeout: 30 * time.Second,
		DisableCompression: true, // media must never be transparently decompressed
	}
	return &checkedClient{ctx: ctx, http: &http.Client{Transport: tr, CheckRedirect: checkedRedirect}}
}

func (c *checkedClient) Get(raw string) (*http.Response, error) {
	return fetchURL(c, raw, 60*time.Minute)
}

func (c *checkedClient) Do(req *http.Request) (*http.Response, error) {
	return c.do(req, 2*time.Minute)
}

func (c *checkedClient) do(req *http.Request, total time.Duration) (*http.Response, error) {
	return c.doScoped(req, total, FeedValidators{})
}
func (c *checkedClient) doScoped(req *http.Request, total time.Duration, validators FeedValidators) (*http.Response, error) {
	if req.Method != http.MethodGet || validateLocator(req.URL) != nil {
		return nil, errOutboundPolicy
	}
	wireMax := maxEpisodeBytes + 1
	if total == 2*time.Minute {
		wireMax = maxFeedSize + 1 + (64 << 10)
	} else if total == time.Minute {
		wireMax = maxCompanionBytes + 1 // ancillary wire bound; cover reads retain their smaller cap
	} else if total == largeCompanionTimeout {
		wireMax = maxLargeCompanionBytes + 1
	}
	var release func(int64)
	if c.budget != nil {
		var err error
		release, err = c.budget.reserveTransfer(wireMax)
		if err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithTimeout(c.ctx, total)
	req = req.Clone(ctx)
	req.Host = ""
	// Construct requests from the URL and purpose, not caller-controlled headers.
	req.Header = make(http.Header)
	if total == 60*time.Minute || total == largeCompanionTimeout {
		req.Header.Set("Accept-Encoding", "identity")
	}
	// Only the catalogue caller can supply previously committed direct-scope
	// validators. checkedRedirect strips them on every redirect.
	if total == 2*time.Minute || total == time.Minute || total == largeCompanionTimeout {
		if v := boundedValidator(validators.ETag); v != "" {
			req.Header.Set("If-None-Match", v)
		}
		if v := usableLastModified(validators.LastModified, req.URL.String()); v != "" {
			req.Header.Set("If-Modified-Since", v)
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		cancel()
		if release != nil {
			release(0)
		}
		return nil, safeFetchFailure(err)
	}
	resp.Body = &boundedBody{ReadCloser: resp.Body, ctx: ctx, cancel: cancel, remaining: wireMax, release: release, idle: 30 * time.Second}
	observeAcquisitionResponse(c.ctx, resp)
	return resp, nil
}

// Each blocked read has an idle deadline; the overall context limits trickles.
// Closing a body releases its request context on every exit path.
type boundedBody struct {
	io.ReadCloser
	ctx             context.Context
	cancel          context.CancelFunc
	remaining, used int64
	release         func(int64)
	idle            time.Duration
	once            sync.Once
	closeErr        error
}

func (b *boundedBody) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		return 0, errBodyLimit
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	timer := time.AfterFunc(b.idle, b.cancel)
	n, err := b.ReadCloser.Read(p)
	expired := !timer.Stop()
	b.used += int64(n)
	b.remaining -= int64(n)
	// Cancellation can make the peer close cleanly before the transport
	// reports the context error. EOF in that case is not a complete body.
	if expired || b.ctx.Err() != nil || err != nil && err != io.EOF {
		return n, errBodyRead
	}
	return n, err
}

func (b *boundedBody) Close() error {
	b.once.Do(func() {
		b.cancel()
		if b.ReadCloser.Close() != nil {
			b.closeErr = errBodyRead
		}
		if b.release != nil {
			b.release(b.used)
		}
	})
	return b.closeErr
}

func scopedClient(ctx context.Context, client HTTPClient, budget *passBudget) HTTPClient {
	if c, ok := client.(*checkedClient); ok {
		return &checkedClient{ctx: ctx, http: c.http, budget: budget}
	}
	return &testableContextClient{ctx: ctx, base: client, budget: budget}
}

// The interface allows deterministic loopback fixtures without weakening the
// production destination policy.
type testableContextClient struct {
	ctx    context.Context
	base   HTTPClient
	budget *passBudget
}

func (c *testableContextClient) Do(req *http.Request) (*http.Response, error) {
	resp, e := c.base.Do(req.Clone(c.ctx))
	if e == nil {
		observeAcquisitionResponse(c.ctx, resp)
	}
	return resp, e
}
func (c *testableContextClient) Get(raw string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(c.ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, errOutboundPolicy
	}
	resp, e := c.base.Do(req)
	if e == nil {
		observeAcquisitionResponse(c.ctx, resp)
	}
	return resp, e
}

func fetchURL(client HTTPClient, raw string, total time.Duration) (*http.Response, error) {
	if c, ok := client.(*checkedClient); ok {
		req, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			return nil, errOutboundPolicy
		}
		return c.do(req, total)
	}
	return client.Get(raw)
}

func readBounded(r io.Reader, max int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, errBodyRead
	}
	if int64(len(data)) > max {
		return nil, errBodyLimit
	}
	return data, nil
}
