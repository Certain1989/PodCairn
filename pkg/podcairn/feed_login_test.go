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
	"net/url"
	"strings"
	"sync"
	"testing"
)

// The login goes to the feed's own HTTPS origin only: not to another host, not
// to another port, not along a cross-origin redirect and never in cleartext.
func TestFeedLoginStaysAtItsOrigin(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]string{}
	handler := func(scheme string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seen[scheme+r.Host+r.URL.Path] = r.Header.Get("Authorization")
			mu.Unlock()
			switch r.URL.Path {
			case "/away":
				http.Redirect(w, r, "https://other.example/landing", http.StatusFound)
			case "/within":
				http.Redirect(w, r, "/landing", http.StatusFound)
			case "/port":
				http.Redirect(w, r, "https://feeds.example:8443/landing", http.StatusFound)
			default:
				io.WriteString(w, "ok")
			}
		})
	}
	secure := httptest.NewTLSServer(handler("https://"))
	t.Cleanup(secure.Close)
	plain := httptest.NewServer(handler("http://"))
	t.Cleanup(plain.Close)
	broken := false
	client := newCheckedClient(t.Context())
	tr := client.http.Transport.(*http.Transport)
	tr.TLSClientConfig.InsecureSkipVerify = true // synthetic hosts on a loopback server
	tr.TLSClientConfig.RootCAs = x509.NewCertPool()
	tr.DisableKeepAlives = true // a connection that turns idle late would hide the broken server
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if strings.HasSuffix(addr, ":80") {
			return (&net.Dialer{}).DialContext(ctx, network, plain.Listener.Addr().String())
		}
		if broken {
			return nil, errors.New("synthetic connection refused")
		}
		return (&net.Dialer{}).DialContext(ctx, network, secure.Listener.Addr().String())
	}
	// 8443 needs the private-destination policy, which is not under test.
	client.privateDestinations = true
	redirect := client.http.CheckRedirect
	client.http.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Port() != "" {
			return checkedPolicyRedirect(req, via, true)
		}
		return redirect(req, via)
	}
	login := &feedLogin{"subscriber", "synthetic-pass"}
	c := allowPlainHTTP(withFeedLogin(client, "http://feeds.example/feed", login))
	want := (&http.Request{Header: http.Header{}})
	want.SetBasicAuth(login.username, login.password)
	auth := want.Header.Get("Authorization")
	get := func(raw string) {
		t.Helper()
		if _, e := plainFetch(c, raw); e != nil {
			t.Fatalf("%s: %v", raw, e)
		}
	}
	for _, raw := range []string{"https://feeds.example/feed", "https://feeds.example/away", "https://feeds.example/within", "https://feeds.example/port", "https://other.example/audio.mp3"} {
		get(raw)
	}
	for k, v := range map[string]string{
		"https://feeds.example/feed": auth, "https://feeds.example/away": auth, "https://feeds.example/landing": auth,
		"https://other.example/landing": "", "https://feeds.example:8443/landing": "", "https://other.example/audio.mp3": "",
	} {
		if got, ok := seen[k]; !ok || got != v {
			t.Errorf("%s: requested %v, authorization %q", k, ok, got)
		}
	}
	broken = true
	get("http://feeds.example/audio.mp3")
	if got, ok := seen["http://feeds.example/audio.mp3"]; !ok || got != "" {
		t.Fatalf("cleartext retry: requested %v, authorization %q", ok, got)
	}
}

func storedLogin(t *testing.T, c *catalogue, id string) *feedLogin {
	t.Helper()
	var l *feedLogin
	catMust(t, c.read(t.Context(), func(q *sql.Conn) (e error) { l, e = loadFeedLogin(t.Context(), q, id); return }))
	return l
}

func TestFeedLoginSubscription(t *testing.T) {
	app, existing := nativeManagementApp(t, nativeManagementFeed)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	c := app.Roots.catalogue
	app.Client = fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		u, p, ok := req.BasicAuth()
		if !ok || u != "reader@mail.example" || p != "correct-horse" {
			resp := syntheticResponse(req, nil, "text/plain")
			resp.StatusCode = http.StatusUnauthorized
			return resp, nil
		}
		return syntheticResponse(req, []byte(`<rss><channel><title>Members</title><description>For reader@mail.example with correct-horse</description><item><guid>one</guid><title>Pilot for reader@mail.example</title><enclosure url="https://members.example/a.mp3" type="audio/mpeg"/></item></channel></rss>`), "application/rss+xml"), nil
	})
	locator := "https://members.example/feed"
	for _, bad := range []url.Values{
		{"url": {locator}, "feed_username": {"a:b"}, "feed_password": {"x"}},
		{"url": {locator}, "feed_username": {"a\n"}, "feed_password": {"x"}},
		{"url": {locator}, "feed_username": {"a", "b"}},
		{"url": {locator}, "feed_username": {strings.Repeat("a", 256)}},
		{"url": {"https://user:pass@members.example/feed"}},
	} {
		if w := request(h, postRequest("/podcasts", s, bad)); w.Code != 400 {
			t.Fatalf("accepted %v: %d", bad, w.Code)
		}
	}
	form := url.Values{"url": {locator}, "feed_username": {"reader@mail.example"}, "feed_password": {"correct-horse"}}
	if w := request(h, postRequest("/add/rss-preview", s, form)); w.Code != 422 {
		t.Fatalf("preview held a login: %d", w.Code)
	}
	if w := request(h, postRequest("/podcasts", s, form)); w.Code != 202 {
		t.Fatalf("add: %d", w.Code)
	}
	job := app.scheduler.queue[0]
	if strings.Contains(job.key(), "correct-horse") {
		t.Fatal("job key carries the password")
	}
	app.scheduler.runJob(job)
	var id string
	catMust(t, c.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT podcast_id FROM podcasts WHERE source_url=?`, locator).Scan(&id)
	}))
	if l := storedLogin(t, c, id); l == nil || *l != (feedLogin{"reader@mail.example", "correct-horse"}) || storedLogin(t, c, existing) != nil {
		t.Fatal("login not stored for the new podcast only")
	}
	if !app.scheduler.refreshArchive(id, newPassBudget(t.TempDir()), nil) {
		t.Fatal("refresh without the stored login")
	}
	// The login is one of our own private values, like a secret address.
	page := func() string {
		r := protectedRequest("GET", "/podcasts/"+publicID(id), nil)
		r.AddCookie(s.cookie)
		return request(h, r).Body.String()
	}
	body := page()
	for _, v := range []string{"reader@mail.example", "correct-horse"} {
		if strings.Contains(body, v) {
			t.Fatalf("page shows %s", v)
		}
	}
	if !strings.Contains(body, "Feed login<span>Stored</span>") || !strings.Contains(body, "Members") {
		t.Fatal("page does not describe the login")
	}

	path := "/podcasts/" + publicID(id) + "/feed-login"
	post := func(v url.Values) int {
		return request(h, postRequest(path, s, currentPauseForm(t, c, id, v))).Code
	}
	for _, bad := range []url.Values{{"action": {"save"}}, {"action": {"remove"}, "feed_password": {"x"}}, {"feed_password": {"x"}}} {
		if code := post(bad); code != 400 {
			t.Fatalf("settings accepted %v: %d", bad, code)
		}
	}
	if code := post(url.Values{"action": {"save"}, "feed_username": {"reader"}, "feed_password": {"second-pass"}}); code != 303 || *storedLogin(t, c, id) != (feedLogin{"reader", "second-pass"}) {
		t.Fatalf("replace: %d", code)
	}
	// The database refuses what the form refuses, so a restore cannot bring it.
	for _, bad := range []string{"\x00", "a\x00b", "a\nb", "\x1f", "a\x7f"} {
		for _, column := range []string{"username", "password"} {
			if e := c.write(t.Context(), func(tx *sql.Tx) error {
				_, e := tx.ExecContext(t.Context(), `UPDATE feed_credentials SET `+column+`=? WHERE podcast_id=?`, bad, id)
				return e
			}); e == nil {
				t.Fatalf("%s %q stored", column, bad)
			}
		}
	}
	catMust(t, c.write(t.Context(), func(tx *sql.Tx) error {
		_, e := tx.ExecContext(t.Context(), `UPDATE feed_credentials SET password=? WHERE podcast_id=?`, "pä ss]^-~*[", id)
		return e
	}))
	// Same server keeps the login; another server drops it.
	move := func(to string) {
		t.Helper()
		catMust(t, editCatalogueMeta(t.Context(), app.Roots, id, func(m *PodcastMeta) bool { m.FeedURL = to; return true }))
	}
	move("https://members.example/new")
	if storedLogin(t, c, id) == nil {
		t.Fatal("login lost on the same server")
	}
	move("https://elsewhere.example/new")
	if storedLogin(t, c, id) != nil {
		t.Fatal("login kept for another server")
	}
	if code := post(url.Values{"action": {"save"}, "feed_password": {"only-a-password"}}); code != 303 || storedLogin(t, c, id) == nil {
		t.Fatalf("password only: %d", code)
	}
	if code := post(url.Values{"action": {"remove"}}); code != 303 || storedLogin(t, c, id) != nil || strings.Contains(page(), "<span>Stored</span>") {
		t.Fatalf("remove: %d", code)
	}
	var kept int
	catMust(t, c.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT count(*) FROM private_locators WHERE podcast_id=? AND role='feed' AND value LIKE 'https://feed-login.invalid/%'`, id).Scan(&kept)
	}))
	if kept != 3 {
		t.Fatalf("private evidence of earlier logins: %d", kept)
	}
}
