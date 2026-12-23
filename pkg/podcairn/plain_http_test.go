package podcairn

import (
	"context"
	"crypto/x509"
	"database/sql"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// plainHTTPFixture resolves every host to a public address. Port 443 dials
// the TLS server when https is true and fails otherwise; port 80 dials the
// cleartext server.
func plainHTTPFixture(t *testing.T, https bool, plain http.Handler) (*checkedClient, *atomic.Int64) {
	t.Helper()
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "secure")
	}))
	t.Cleanup(tlsSrv.Close)
	var cleartext atomic.Int64
	plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cleartext.Add(1)
		plain.ServeHTTP(w, r)
	}))
	t.Cleanup(plainSrv.Close)
	client := newCheckedClient(t.Context())
	tr := client.http.Transport.(*http.Transport)
	roots := x509.NewCertPool()
	roots.AddCert(tlsSrv.Certificate())
	tr.TLSClientConfig.RootCAs = roots
	tr.DialContext = checkedDial(func(_ context.Context, _, _ string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}, func(ctx context.Context, network, addr string) (net.Conn, error) {
		target, port := plainSrv.Listener.Addr().String(), 80
		switch addr {
		case "8.8.8.8:443":
			if !https {
				return nil, errors.New("synthetic connection refused")
			}
			target, port = tlsSrv.Listener.Addr().String(), 443
		case "8.8.8.8:80":
		default:
			t.Errorf("dial %s", addr)
			return nil, errors.New("unexpected dial")
		}
		d := net.Dialer{}
		c, err := d.DialContext(ctx, network, target)
		if err != nil {
			return nil, err
		}
		return fixturePeer{c, &net.TCPAddr{IP: net.ParseIP("8.8.8.8"), Port: port}}, nil
	})
	return client, &cleartext
}

func plainFetch(client HTTPClient, raw string) (string, error) {
	resp, err := fetchURL(client, raw, time.Minute)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return string(b), err
}

// The cleartext retry needs the podcast's opt-in, a declared http:// locator
// without credential-named parameters, and a failed HTTPS connection.
// Redirects from the cleartext response must still lead to HTTPS.
func TestPlainHTTPFallback(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/http-redirect":
			http.Redirect(w, r, "http://example.com/plain", http.StatusFound)
		case "/https-redirect":
			http.Redirect(w, r, "https://example.com/plain", http.StatusFound)
		default:
			io.WriteString(w, "cleartext")
		}
	})
	client, cleartext := plainHTTPFixture(t, false, handler)
	allowed := allowPlainHTTP(client)
	if client.plainHTTP || !allowed.(*checkedClient).plainHTTP {
		t.Fatal("opt-in changed the shared client")
	}
	if _, err := plainFetch(client, "http://example.com/episode.mp3"); err == nil || cleartext.Load() != 0 {
		t.Fatal("cleartext sent without the podcast's opt-in")
	}
	if body, err := plainFetch(allowed, "http://example.com/episode.mp3"); err != nil || body != "cleartext" || cleartext.Load() != 1 {
		t.Fatalf("opted-in fallback: %q %v", body, err)
	}
	for _, raw := range []string{
		"https://example.com/episode.mp3",               // declared HTTPS is never downgraded
		"http://example.com/feed?token=synthetic-value", // credential-named parameter
		"http://example.com/feed?a=1&Access_Token=x",
		"http://example.com:8080/episode.mp3", // nonstandard port stays refused
		"http://user:pw@example.com/episode.mp3",
	} {
		if _, err := plainFetch(allowed, raw); err == nil {
			t.Fatalf("%s fetched", raw)
		}
	}
	if cleartext.Load() != 1 {
		t.Fatalf("refused locators sent cleartext requests: %d", cleartext.Load())
	}
	if _, err := plainFetch(allowed, "http://example.com/http-redirect"); err == nil {
		t.Fatal("cleartext redirect to http:// followed")
	}
	if _, err := plainFetch(allowed, "http://example.com/https-redirect"); err == nil {
		t.Fatal("redirect to unreachable HTTPS succeeded")
	}
	if cleartext.Load() != 3 {
		t.Fatalf("redirect hops: %d cleartext requests", cleartext.Load())
	}
	// Without the retry mark, the dialer refuses port 80 like any other
	// non-HTTPS port.
	dial := client.http.Transport.(*http.Transport).DialContext
	if _, err := dial(t.Context(), "tcp", "example.com:80"); !errors.Is(err, errOutboundPolicy) {
		t.Fatalf("unmarked port-80 dial: %v", err)
	}

	// A working HTTPS endpoint is always used; nothing is sent in cleartext.
	secure, plainCount := plainHTTPFixture(t, true, handler)
	if body, err := plainFetch(allowPlainHTTP(secure), "http://example.com/episode.mp3"); err != nil || body != "secure" || plainCount.Load() != 0 {
		t.Fatalf("HTTPS bypassed: %q %v %d", body, err, plainCount.Load())
	}
}

func TestPlainHTTPLocator(t *testing.T) {
	for raw, ok := range map[string]bool{
		"http://example.com/a.mp3":          true,
		"http://example.com:80/a.mp3?x=1":   true,
		"http://example.com/a?sig=1":        false,
		"http://example.com/a?x=%zz":        false,
		"https://example.com/a.mp3":         false,
		"http://127.0.0.1/a.mp3":            false,
		"http://example.com:8080/a.mp3":     false,
		"http://example.com/a.mp3#fragment": false,
	} {
		u, _ := url.Parse(raw)
		if plainHTTPLocator(u) != ok {
			t.Fatalf("%s admitted = %v", raw, !ok)
		}
	}
}

func plainHTTPOf(t *testing.T, c *catalogue, id string) bool {
	t.Helper()
	var v bool
	catMust(t, c.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT plain_http FROM podcasts WHERE podcast_id=?`, id).Scan(&v)
	}))
	return v
}

// The opt-in is chosen at Add or in the podcast settings, is stored per
// podcast, and reaches the acquisition clients of that podcast only.
func TestPlainHTTPSubscriptionChoice(t *testing.T) {
	app, existing := nativeManagementApp(t, nativeManagementFeed)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	var marked, unmarked atomic.Int64
	app.Client = fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.Context().Value(plainHTTPRequest{}) != nil {
			marked.Add(1)
		} else {
			unmarked.Add(1)
		}
		return syntheticResponse(req, []byte(previewFixture), "application/rss+xml"), nil
	})
	if plainHTTPOf(t, app.Roots.catalogue, existing) {
		t.Fatal("plain HTTP enabled by default")
	}
	if c := podcastClient(t.Context(), app.Roots.catalogue, app.Client, nil, existing).(*testableContextClient); c.plainHTTP {
		t.Fatal("default podcast client allows cleartext")
	}

	for _, bad := range []url.Values{
		{"url": {"http://plain.example/feed"}, "plain_http": {"no"}},
		{"url": {"http://plain.example/feed"}, "plain_http": {"yes", "yes"}},
	} {
		if w := request(h, postRequest("/podcasts", s, bad)); w.Code != 400 {
			t.Fatalf("invalid option accepted: %d", w.Code)
		}
	}
	if w := request(h, postRequest("/podcasts", s, url.Values{"url": {"http://plain.example/feed"}, "plain_http": {"yes"}})); w.Code != 202 || len(app.scheduler.queue) != 1 {
		t.Fatalf("add with opt-in: %d", w.Code)
	}
	job := app.scheduler.queue[0]
	if !job.plainHTTP || job.strictMetadata || job.key() == (schedulerJob{kind: "add", locator: job.locator}).key() {
		t.Fatal("opt-in not carried by the add job")
	}
	app.scheduler.runJob(job)
	if marked.Load() == 0 || unmarked.Load() != 0 {
		t.Fatalf("add fetch did not use the opt-in: %d/%d", marked.Load(), unmarked.Load())
	}
	var added string
	catMust(t, app.Roots.catalogue.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT podcast_id FROM podcasts WHERE source_url='http://plain.example/feed'`).Scan(&added)
	}))
	if !plainHTTPOf(t, app.Roots.catalogue, added) || plainHTTPOf(t, app.Roots.catalogue, existing) {
		t.Fatal("opt-in not stored for the new podcast only")
	}
	if c := podcastClient(t.Context(), app.Roots.catalogue, app.Client, nil, added).(*testableContextClient); !c.plainHTTP {
		t.Fatal("opted-in podcast client is HTTPS-only")
	}
	if c := podcastClient(t.Context(), app.Roots.catalogue, app.Client, nil, existing).(*testableContextClient); c.plainHTTP {
		t.Fatal("opt-in leaked to another podcast")
	}

	// The preview carries the choice to its confirmation.
	w := request(h, postRequest("/add/rss-preview", s, url.Values{"url": {"https://publisher.example/other"}, "plain_http": {"yes"}, "strict_metadata": {"yes"}}))
	if w.Code != 200 {
		t.Fatalf("preview with options: %d", w.Code)
	}
	w = request(h, postRequest("/add/confirm", s, url.Values{"choice": {managementHidden(t, w.Body.String(), "choice")}, "confirm": {"yes"}}))
	if w.Code != 202 || !app.scheduler.queue[len(app.scheduler.queue)-1].plainHTTP || !app.scheduler.queue[len(app.scheduler.queue)-1].strictMetadata {
		t.Fatalf("preview lost options: %d", w.Code)
	}

	// Settings: enabling needs acknowledgement; disabling does not.
	settings := "/podcasts/" + publicID(existing) + "/plain-http"
	page := request(h, func() *http.Request {
		r := protectedRequest("GET", "/podcasts/"+publicID(existing), nil)
		r.AddCookie(s.cookie)
		return r
	}())
	if page.Code != 200 || !strings.Contains(page.Body.String(), "Unencrypted connection<span>Never</span>") {
		t.Fatal("settings do not offer the opt-in")
	}
	if w = request(h, postRequest(settings, s, currentPauseForm(t, app.Roots.catalogue, existing, url.Values{"plain_http": {"yes"}}))); w.Code < 400 || plainHTTPOf(t, app.Roots.catalogue, existing) {
		t.Fatalf("enabled without acknowledgement: %d", w.Code)
	}
	if w = request(h, postRequest(settings, s, currentPauseForm(t, app.Roots.catalogue, existing, url.Values{"plain_http": {"maybe"}}))); w.Code < 400 {
		t.Fatalf("invalid choice: %d", w.Code)
	}
	if w = request(h, postRequest(settings, s, currentPauseForm(t, app.Roots.catalogue, existing, url.Values{"plain_http": {"yes"}, "acknowledge": {"yes"}}))); w.Code >= 400 || !plainHTTPOf(t, app.Roots.catalogue, existing) {
		t.Fatalf("enable: %d", w.Code)
	}
	if w = request(h, postRequest(settings, s, currentPauseForm(t, app.Roots.catalogue, existing, url.Values{"plain_http": {"no"}}))); w.Code >= 400 || plainHTTPOf(t, app.Roots.catalogue, existing) {
		t.Fatalf("disable: %d", w.Code)
	}
}
