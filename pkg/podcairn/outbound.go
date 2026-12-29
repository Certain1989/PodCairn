package podcairn

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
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

const maxLocatorBytes = 32 << 10

func publicAddress(addr netip.Addr) bool {
	if addr.Zone() != "" {
		return false
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || (addr.Is6() && !globalIPv6.Contains(addr)) {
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

// Stored acquisition URLs are structurally checked, not pre-authorized. A
// nonstandard HTTPS port requires an applicable private rule at every dial.
func validateAcquisitionLocator(u *url.URL) error {
	if u == nil || len(u.String()) > maxLocatorBytes || u.Scheme != "https" || u.Opaque != "" || u.User != nil || u.Fragment != "" || !validDNSHost(u.Hostname()) {
		return errOutboundPolicy
	}
	if u.Host != u.Hostname() && (u.Host != u.Hostname()+":"+u.Port() || !validHTTPSPort(u.Port())) {
		return errOutboundPolicy
	}
	return nil
}

func validHTTPSPort(port string) bool {
	n, e := strconv.ParseUint(port, 10, 16)
	return e == nil && n > 0 && strconv.FormatUint(n, 10) == port
}

// Publishers still declare plain http:// addresses for hosts that serve
// HTTPS. Such a locator on the default port is requested as https:// with the
// same host, path and query; nothing is sent in cleartext, the declared
// locator stays the stored identity, and redirects to http:// stay refused.
func httpsLocator(u *url.URL) *url.URL {
	if u == nil || u.Scheme != "http" || u.Port() != "" && u.Port() != "80" {
		return u
	}
	v := *u
	v.Scheme, v.Host = "https", u.Hostname()
	return &v
}

// plainHTTPRequest marks a request context that may dial port 80 in
// cleartext. Only the plain-HTTP retry of an opted-in podcast sets it.
type plainHTTPRequest struct{}

// plainHTTPLocator admits a declared locator for the cleartext retry: plain
// http:// on the default port, otherwise acceptable for acquisition, and
// without credential-named query parameters.
func plainHTTPLocator(u *url.URL) bool {
	if u == nil || u.Scheme != "http" || u.Port() != "" && u.Port() != "80" || validateAcquisitionLocator(httpsLocator(u)) != nil {
		return false
	}
	q, e := url.ParseQuery(u.RawQuery)
	if e != nil {
		return false
	}
	for k := range q {
		if credentialKey(k) {
			return false
		}
	}
	return true
}

// allowPlainHTTP applies a podcast's explicit plain-HTTP choice. The HTTPS
// request is still made first; only a transport failure of a declared
// http:// locator is retried in cleartext. Redirects must still lead to
// HTTPS, so a cleartext response can only be the declared resource itself
// or a redirect to HTTPS.
func allowPlainHTTP(client HTTPClient) HTTPClient {
	switch c := client.(type) {
	case *checkedClient:
		copy := *c
		copy.plainHTTP = true
		return &copy
	case *testableContextClient:
		copy := *c
		copy.plainHTTP = true
		return &copy
	}
	return client
}

// The fixed public client (including directory providers) has no private
// exception or nonstandard port authority.
func validateLocator(u *url.URL) error {
	if validateAcquisitionLocator(u) != nil || u.Port() != "" && u.Port() != "443" {
		return errOutboundPolicy
	}
	return nil
}

// Resolver and dialer are injected only in tests. The resolver result is
// validated in full before any literal-IP connection is attempted; no second
// lookup can change the chosen destination. TLS still verifies the URL host.
type lookupIP func(context.Context, string, string) ([]netip.Addr, error)
type dialIP func(context.Context, string, string) (net.Conn, error)

type networkPolicyLoader func(context.Context) (trustedNetworkPolicy, error)

func checkedDial(resolve lookupIP, dial dialIP) dialIP {
	return checkedPolicyDial(resolve, dial, nil)
}

func checkedPolicyDial(resolve lookupIP, dial dialIP, load networkPolicyLoader) dialIP {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		host, port, err := net.SplitHostPort(address)
		// The cleartext retry dials the default HTTP port of a public host
		// with the same admission as default-port HTTPS.
		plain := port == "80" && ctx.Value(plainHTTPRequest{}) != nil
		if err != nil || !validHTTPSPort(port) || load == nil && port != "443" && !plain || !validDNSHost(host) {
			return nil, errOutboundPolicy
		}
		// Another port always needs a rule, so nothing is looked up without one.
		needsPolicy := port != "443" && !plain
		if needsPolicy {
			if rules, err := load(ctx); errors.Is(err, errOutboundPolicy) || err == nil && !rules.names(host, port) {
				return nil, errOutboundPolicy
			} else if err != nil {
				return nil, errOutboundFetch
			}
		}
		// An absolute DNS name prevents search-domain expansion.
		ips, err := resolve(ctx, "ip", host+".")
		if err != nil || len(ips) == 0 || len(ips) > 64 {
			return nil, errOutboundFetch
		}
		for _, ip := range ips {
			needsPolicy = needsPolicy || !publicAddress(ip)
		}
		var policy trustedNetworkPolicy
		if needsPolicy && load != nil {
			// Read after DNS, once for this entire answer set. Catalogue read
			// and mutation serialize; its successful read is the admission
			// point. No network operation holds the catalogue lock. A bounded
			// request admitted before revocation may finish, not a later hop.
			policy, err = load(ctx)
			if errors.Is(err, errOutboundPolicy) {
				return nil, errOutboundPolicy
			}
			if err != nil {
				return nil, errOutboundFetch // nobody could look, so nothing is denied
			}
		}
		for _, ip := range ips {
			if !(plain && publicAddress(ip.Unmap())) && !policy.allows(host, port, ip) {
				return nil, errOutboundPolicy
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		for _, ip := range ips {
			ip = ip.Unmap()
			conn, err := dial(ctx, network, net.JoinHostPort(ip.String(), port))
			if err != nil {
				continue
			}
			peer, ok := conn.RemoteAddr().(*net.TCPAddr)
			if !ok || peer.Zone != "" || peer.AddrPort().Addr().Unmap() != ip || strconv.Itoa(peer.Port) != port {
				_ = conn.Close()
				return nil, errOutboundPolicy
			}
			return conn, nil
		}
		return nil, errOutboundFetch
	}
}

func checkedRedirect(req *http.Request, via []*http.Request) error {
	return checkedPolicyRedirect(req, via, false)
}

func checkedPolicyRedirect(req *http.Request, via []*http.Request, privateDestinations bool) error {
	if len(via) > 5 || validateAcquisitionLocator(req.URL) != nil || !privateDestinations && validateLocator(req.URL) != nil {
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
	if login, ok := req.Context().Value(originLoginKey{}).(*originLogin); ok {
		login.authorize(req)
	}
	// Do not drain redirect bodies outside the bounded final-body reader.
	if req.Response != nil && req.Response.Body != nil {
		if req.Response.Body.Close() != nil {
			return errOutboundFetch
		}
	}
	return nil
}

type checkedClient struct {
	ctx                 context.Context
	http                *http.Client
	budget              *passBudget
	privateDestinations bool
	budgets             resourceBudgets
	feedSlots           chan struct{}
	wireLimit           int64 // optional narrower per-new-acquisition wire bound, including detection byte
	plainHTTP           bool  // per-podcast operator opt-in, see allowPlainHTTP
	login               *originLogin
}

func newCatalogueCheckedClientWithBudgets(ctx context.Context, c *catalogue, budgets resourceBudgets) *checkedClient {
	client := newPolicyCheckedClient(ctx, func(ctx context.Context) (trustedNetworkPolicy, error) { return loadTrustedNetworkPolicy(ctx, c) })
	client.budgets = budgets
	client.feedSlots = make(chan struct{}, budgets.FeedWorkers)
	return client
}

func newPolicyCheckedClient(ctx context.Context, load networkPolicyLoader) *checkedClient {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		DialContext:         checkedPolicyDial(net.DefaultResolver.LookupNetIP, dialer.DialContext, load),
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 15 * time.Second,
		MaxResponseHeaderBytes: 32 << 10, MaxIdleConns: 8, MaxIdleConnsPerHost: 2,
		MaxConnsPerHost: 2, IdleConnTimeout: 30 * time.Second,
		DisableCompression: true, // media must never be transparently decompressed
	}
	private := load != nil
	if private {
		// Every request and redirect needs a new admission. Avoid both idle
		// HTTP/1 reuse and multiplexed HTTP/2 streams under a stale policy.
		// Retain the shared transport and its per-host connection bound.
		tr.DisableKeepAlives = true
		tr.Protocols = new(http.Protocols)
		tr.Protocols.SetHTTP1(true)
	}
	return &checkedClient{ctx: ctx, privateDestinations: private, http: &http.Client{Transport: tr, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return checkedPolicyRedirect(req, via, private)
	}}}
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
	declared := req.URL
	req.URL = httpsLocator(req.URL)
	if req.Method != http.MethodGet || validateAcquisitionLocator(req.URL) != nil || !c.privateDestinations && validateLocator(req.URL) != nil {
		return nil, errOutboundPolicy
	}
	wireMax := maxEpisodeBytes + 1
	if total == 2*time.Minute {
		wireMax = int64(c.feedBudget().FeedBytes) + 1 + (64 << 10)
	} else if total == time.Minute {
		wireMax = maxArtworkInputBytes + 1 // ancillary wire bound; cover reads retain their smaller cap
	} else if total == largeCompanionTimeout {
		wireMax = maxLargeCompanionBytes + 1
	}
	if c.wireLimit > 0 {
		wireMax = min(wireMax, c.wireLimit)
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
	if c.login != nil {
		ctx = context.WithValue(ctx, originLoginKey{}, c.login)
	}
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
	c.login.authorize(req)
	resp, err := c.http.Do(req)
	if err != nil && c.plainHTTP && ctx.Err() == nil && !errors.Is(err, errOutboundPolicy) && plainHTTPLocator(declared) {
		plain := req.Clone(context.WithValue(ctx, plainHTTPRequest{}, true))
		plain.URL = declared
		plain.Header.Del("Authorization")
		resp, err = c.http.Do(plain)
	}
	if err != nil {
		cancel()
		if release != nil {
			release(0)
		}
		return nil, safeFetchFailure(err)
	}
	resp.Body = &boundedBody{ReadCloser: resp.Body, ctx: ctx, cancel: cancel, remaining: wireMax, release: release, idle: 30 * time.Second, began: time.Now()}
	observeAcquisitionResponse(c.ctx, resp)
	return resp, nil
}

// Far below what any recording needs to be heard while it loads. Only after
// some minutes, so that a server may begin slowly or pause.
const (
	slowBodyGrace = 5 * time.Minute
	slowBodyRate  = 4 << 10 // Bytes per second, on average
)

// Each blocked read has an idle deadline, a body has to keep up a low average
// speed, and the overall context limits the rest.
// Closing a body releases its request context on every exit path.
type boundedBody struct {
	io.ReadCloser
	ctx             context.Context
	cancel          context.CancelFunc
	remaining, used int64
	release         func(int64)
	idle            time.Duration
	began           time.Time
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
	if d := time.Since(b.began); err == nil && !b.began.IsZero() && d > slowBodyGrace && b.used < int64(d.Seconds()*slowBodyRate) {
		b.cancel()
		slog.Warn("a transfer was too slow and was stopped", "bytes", b.used, "after", d.Round(time.Second).String())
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

// Only new incoming object transfers use narrower deployment bounds.
// A repair of an already retained object keeps the supported format limit.
func limitAcquisitionWire(client HTTPClient, limit int64) HTTPClient {
	if c, ok := client.(*checkedClient); ok {
		copy := *c
		copy.wireLimit = limit + 1
		return &copy
	}
	return client
}

func scopedClient(ctx context.Context, client HTTPClient, budget *passBudget) HTTPClient {
	if c, ok := client.(*checkedClient); ok {
		copy := *c
		copy.ctx, copy.budget = ctx, budget
		return &copy
	}
	return &testableContextClient{ctx: ctx, base: client, budget: budget}
}

// The interface allows deterministic loopback fixtures without weakening the
// production destination policy.
type testableContextClient struct {
	ctx       context.Context
	base      HTTPClient
	budget    *passBudget
	plainHTTP bool
	login     *originLogin
}

// Fixtures observe the plain-HTTP choice as the request context mark.
func (c *testableContextClient) requestContext() context.Context {
	if c.plainHTTP {
		return context.WithValue(c.ctx, plainHTTPRequest{}, true)
	}
	return c.ctx
}

func (c *testableContextClient) Do(req *http.Request) (*http.Response, error) {
	req = req.Clone(c.requestContext())
	c.login.authorize(req)
	resp, e := c.base.Do(req)
	if e == nil {
		observeAcquisitionResponse(c.ctx, resp)
	}
	return resp, e
}
func (c *testableContextClient) Get(raw string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(c.requestContext(), http.MethodGet, raw, nil)
	if err != nil {
		return nil, errOutboundPolicy
	}
	c.login.authorize(req)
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
		if errors.Is(err, errBodyLimit) {
			return nil, errBodyLimit
		}
		return nil, errBodyRead
	}
	if int64(len(data)) > max {
		return nil, errBodyLimit
	}
	return data, nil
}

// podcastClient scopes client like scopedClient and applies the podcast's
// plain-HTTP choice and feed login. If they cannot be read, no server is asked:
// its answer to a request without them would not be about the podcast.
func podcastClient(ctx context.Context, c *catalogue, client HTTPClient, budget *passBudget, podcast string) HTTPClient {
	scoped := scopedClient(ctx, client, budget)
	var plain bool
	var source string
	var login *feedLogin
	if c == nil {
		return scoped
	}
	if e := c.read(ctx, func(q *sql.Conn) error {
		e := q.QueryRowContext(ctx, `SELECT plain_http,source_url FROM podcasts WHERE podcast_id=?`, podcast).Scan(&plain, &source)
		if e == nil {
			login, e = loadFeedLogin(ctx, q, podcast)
		}
		return e
	}); e != nil {
		return unreadyClient{errors.Join(errOutboundFetch, e)}
	}
	if plain {
		scoped = allowPlainHTTP(scoped)
	}
	return withFeedLogin(scoped, source, login)
}

// unreadyClient stands for a client whose settings could not be read.
type unreadyClient struct{ e error }

func (c unreadyClient) Get(string) (*http.Response, error)       { return nil, c.e }
func (c unreadyClient) Do(*http.Request) (*http.Response, error) { return nil, c.e }
