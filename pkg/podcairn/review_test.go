package podcairn

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCredentialCrossFieldAndSlugRedaction(t *testing.T) {
	m := &PodcastMeta{FeedURL: "https://example.invalid/feed", Title: "synthetic-path-token", Author: "synthetic%2Dpath%2Dtoken"}
	ep := EpisodeEntry{GUID: "synthetic-guid", Title: "synthetic-query-token", EnclosureURL: "https://media.invalid/one.mp3"}
	other := EpisodeEntry{GUID: "another-id", Title: "Other", EnclosureURL: "https://media.invalid/synthetic-path-token/audio?key=synthetic-query-token"}
	idx := &EpisodeIndex{Episodes: []EpisodeEntry{ep, other}}
	classifyMetadata(m, idx)
	if podcastLabel(m) != "Podcast" || episodeLabel(m, &ep) != "Episode" || publicText(m, m.Author, "") != "" || publicFolderName(m) != "podcast" {
		t.Fatal("cross-field secret label survived")
	}
	m.Title = "Synthetic Path Token"
	if publicFolderName(m) != "podcast" {
		t.Fatal("slug transformed private path component")
	}
	const feed = `<rss xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel><title>synthetic-path-token</title><itunes:author>synthetic-query-token</itunes:author><item><guid>synthetic-guid</guid><title>synthetic-query-token</title><enclosure url="https://media.invalid/one.mp3" type="audio/mpeg"/></item><item><guid>another-id</guid><title>Other</title><enclosure url="https://media.invalid/synthetic-path-token/audio?key=synthetic-query-token" type="audio/mpeg"/></item></channel></rss>`
	// Strict mode protects arbitrary path components as the former legacy
	// classifier did. Descriptive mode deliberately permits ordinary path
	// words, but recognizes explicit credential markers and query secrets.
	for _, tc := range []struct {
		name   string
		strict bool
		feed   string
	}{
		{"strict", true, feed},
		{"descriptive", false, strings.Replace(feed, "/synthetic-path-token/audio", "/token/synthetic-path-token/audio", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, id := nativeManagementAppWithPrivacy(t, tc.feed, tc.strict)
			meta, e := loadCatalogueMeta(t.Context(), app.Roots.catalogue, id)
			catMust(t, e)
			if meta.descriptiveMetadata == tc.strict {
				t.Fatal("privacy mode not persisted")
			}
			g := testGate(t, app)
			h := g.middleware(app.routes())
			for _, path := range []string{"/", "/podcasts/" + publicID(id)} {
				w := request(h, protectedRequest("GET", path, nil))
				if w.Code != 200 || strings.Contains(w.Body.String(), "synthetic-path-token") || strings.Contains(w.Body.String(), "synthetic-query-token") {
					t.Fatal("view leaks or unavailable", path, w.Code)
				}
			}
			w := request(h, postRequest("/opml/export", sessionFor(t, g), nil))
			if w.Code != 200 || strings.Contains(w.Body.String(), "synthetic-path-token") || strings.Contains(w.Body.String(), "synthetic-query-token") {
				t.Fatal("export label leaks or unavailable", w.Code)
			}
		})
	}
}

func TestSessionContextsAndExpiry(t *testing.T) {
	app, id := nativeManagementApp(t, nativeManagementFeed)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	path := "/podcasts/" + publicID(id) + "/pause"
	w := request(h, protectedRequest("GET", "/add", nil))
	cookies := w.Result().Cookies()
	if w.Code != 200 || len(cookies) != 1 || !cookies[0].HttpOnly || !cookies[0].Secure || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatal("session cookie missing")
	}
	r := protectedRequest("GET", "/add", nil)
	r.AddCookie(cookies[0])
	token := g.sessionToken(r, netip.MustParseAddr("192.0.2.1"), time.Now())
	if token == "" || !strings.Contains(w.Body.String(), token) {
		t.Fatal("render token not bound to cookie")
	}
	a := testSession{cookies[0], token}
	b := sessionFor(t, g)
	if w := request(h, postRequest(path, testSession{a.cookie, b.token}, nil)); w.Code != 403 {
		t.Fatal("foreign session token accepted")
	}
	r = postRequest(path, a, nil)
	r.Header.Set("X-Forwarded-For", "192.0.2.2")
	if w := request(h, r); w.Code != 403 {
		t.Fatal("foreign client accepted")
	}
	expired, oldToken, err := g.newSession(netip.MustParseAddr("192.0.2.1"), time.Now().Add(-sessionTTL-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if w := request(h, postRequest(path, testSession{expired, oldToken}, nil)); w.Code != 403 {
		t.Fatal("expired session accepted")
	}
	if w := request(h, postRequest(path, a, currentPauseForm(t, app.Roots.catalogue, id, nil))); w.Code != 303 {
		t.Fatal("valid session rejected")
	}
}

func TestHeadlessManagementUsesSameState(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
	const old = "https://example.invalid/feed?token=synthetic-secret"
	const rotated = "https://rotated.invalid/feed?token=synthetic-new-secret"
	const body = `<rss><channel><title>Archive synthetic-secret</title><item><guid>synthetic-guid</guid><title>synthetic-guid</title><pubDate>Mon, 05 Jan 2026 00:00:00 GMT</pubDate><enclosure url="https://example.invalid/audio.mp3" type="audio/mpeg"/></item></channel></rss>`
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, []byte(body), "application/rss+xml"), nil
	})
	id, err := createCatalogueSubscriptionWithPrivacy(ctx, r, client, old, false)
	catMust(t, err)
	before, err := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, err)
	j, err := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, err)
	raw, err := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, err)
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
	v, err := loadVerificationTarget(ctx, r.catalogue, id, j.id)
	catMust(t, err)
	if v.protected || v.hash != catalogueDigest(raw) {
		t.Fatal("original fixture did not qualify")
	}
	path := filepath.Join(media, v.folder, v.name)
	repairBytes(t, path, raw)
	stat, err := os.Stat(path)
	catMust(t, err)
	catMust(t, r.Close())

	// Exercise the actual offline JSON entry point with its exclusive root
	// lock, settings and recovery admission. Each command reopens the archive.
	archive := publicID(id)
	if _, err := localFixtureCommand(t, cfg, localRequest{Action: "rotate", Archive: archive, Locator: rotated}); !errors.Is(err, errSettings) {
		t.Fatal("unconfirmed rotation admitted", err)
	}
	for _, req := range []localRequest{
		{Action: "pause", Archive: archive},
		{Action: "filter-add", Archive: archive, Pattern: "synthetic-filter"},
		{Action: "date", Archive: archive, Date: "2025-01-01"},
		{Action: "resume", Archive: archive},
		{Action: "list"},
		{Action: "show", Archive: archive},
	} {
		out, err := localFixtureCommand(t, cfg, req)
		catMust(t, err)
		for _, secret := range []string{"synthetic-secret", "synthetic-new-secret", "synthetic-guid", "synthetic-filter", "rotated.invalid"} {
			if bytes.Contains(out, []byte(secret)) {
				t.Fatal("ordinary local output leaks", req.Action)
			}
		}
		check := func(summary localSummary) {
			if summary.ID != archive || summary.Title != "Podcast" || summary.Recorded != 1 || summary.Paused || summary.FilterCount != 1 || summary.DownloadAfter == nil {
				t.Fatal("ordinary local summary is incorrect", req.Action)
			}
			switch summary.NextActionKind {
			case "inspect-deletion", "inspect-recovery", "review-cover", "verify-integrity", "review-paused-retry", "refresh-if-eligible", "review-paused-policy", "review-retired-policy", "review-skipped-scope", "inspect-status":
			default:
				t.Fatal("local summary omitted or exposed an unknown next action", req.Action, summary.NextActionKind)
			}
			if summary.NextAction == "" {
				t.Fatal("local summary omitted next-step guidance", req.Action)
			}
		}
		switch req.Action {
		case "list":
			var summaries []localSummary
			catMust(t, json.Unmarshal(out, &summaries))
			if len(summaries) != 1 {
				t.Fatal("local list did not enumerate the archive")
			}
			check(summaries[0])
		case "show":
			var summary localSummary
			catMust(t, json.Unmarshal(out, &summary))
			check(summary)
			if len(summary.Episodes) != 1 || summary.Episodes[0].Title != "Episode" {
				t.Fatal("local show did not retain the safely presented episode")
			}
		}
	}
	out, err := localFixtureCommand(t, cfg, localRequest{Action: "export"})
	if !errors.Is(err, errSettings) || len(out) != 0 {
		t.Fatal("unconfirmed export", err)
	}
	out, err = localFixtureCommand(t, cfg, localRequest{Action: "export", Confirm: true})
	catMust(t, err)
	if !bytes.Contains(out, []byte(old)) || bytes.Contains(out, []byte(rotated)) || bytes.Contains(out, []byte("synthetic-guid")) {
		t.Fatal("deliberate export did not preserve current source and hide historical evidence")
	}
	r, err = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, err)
	defer r.Close()
	m, err := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, err)
	if m.Paused || m.Generation != before.Generation+4 || m.SourceGeneration != before.SourceGeneration || len(m.SkipPatterns) != 1 || m.SkipPatterns[0] != "synthetic-filter" || m.DownloadAfter == nil || m.DownloadAfter.Format("2006-01-02") != "2025-01-01" || m.FeedURL != old {
		t.Fatal("local state not durable")
	}
	after, err := loadVerificationTarget(ctx, r.catalogue, id, j.id)
	catMust(t, err)
	if after.hash != v.hash || after.name != v.name || after.folder != v.folder || after.size != v.size {
		t.Fatal("headless settings changed archived identity")
	}
	repairBytes(t, path, raw)
	actual, err := os.Stat(path)
	catMust(t, err)
	if !os.SameFile(stat, actual) {
		t.Fatal("headless settings replaced archived bytes")
	}
}

func TestNearCapNativePressureAndAdmission(t *testing.T) {
	var feed strings.Builder
	feed.WriteString(`<rss><channel><title>Archive</title>`)
	for i := range 240 {
		fmt.Fprintf(&feed, `<item><guid>synthetic-%d</guid><title>Recording</title><description>%s</description><enclosure url="https://example.invalid/%d.mp3" type="audio/mpeg"/></item>`, i, strings.Repeat("d", 32<<10), i)
	}
	feed.WriteString(`</channel></rss>`)
	app, id := nativeManagementApp(t, feed.String())
	g := testGate(t, app)
	h := g.middleware(app.routes())
	if w := request(h, protectedRequest("GET", "/healthz", nil)); w.Code != 200 {
		t.Fatal("auth preflight")
	}
	// Hold one real near-limit page admission while other authenticated routes
	// compete. They take turns; static assets and control stay alive meanwhile.
	entered, release := make(chan struct{}), make(chan struct{})
	busy := g.middleware(http.HandlerFunc(app.expensivePage(func(w http.ResponseWriter, r *http.Request) { close(entered); <-release; app.catalogueHomePage(w, r) })))
	done := make(chan int, 1)
	go func() { done <- request(busy, protectedRequest("GET", "/", nil)).Code }()
	<-entered
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if w := request(h, protectedRequest("GET", "/", nil)); w.Code != 200 {
				t.Error("page opened at the same time refused", w.Code)
			}
		})
	}
	for _, path := range []string{"/healthz", "/static/style.css", "/podcasts/" + publicID(id) + "/cover.jpg"} {
		if w := request(h, protectedRequest("GET", path, nil)); w.Code != 200 {
			t.Fatal("lightweight route blocked")
		}
	}
	if w := request(h, postRequest("/podcasts/"+publicID(id)+"/pause", sessionFor(t, g), currentPauseForm(t, app.Roots.catalogue, id, nil))); w.Code != 303 {
		t.Fatal("control blocked by page")
	}
	// More than a few do not queue up, and one that is given up leaves.
	waited := make(chan struct{})
	for app.pageWaiters.Load() < 4 {
		time.Sleep(time.Millisecond)
	}
	app.pageWaiters.Add(app.expensivePageWaiters() - 4)
	if w := request(h, protectedRequest("GET", "/", nil)); w.Code != 429 {
		t.Error("too many waiting pages", w.Code)
	}
	app.pageWaiters.Add(4 - app.expensivePageWaiters())
	gone, leave := context.WithCancel(t.Context())
	go func() { defer close(waited); app.admitPage(gone) }()
	leave()
	<-waited
	close(release)
	wg.Wait()
	if app.pageWaiters.Load() != 0 {
		t.Error("someone still waits")
	}
	if code := <-done; code != 200 {
		t.Fatalf("near-cap page failed: %d", code)
	}
	ledger := &diskLedger{}
	space := func() (int64, int64, error) { return 8 << 30, 32 << 30, nil }
	free, err := ledger.reserve(space, 6<<30)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.reserve(space, 8192); err == nil {
		t.Fatal("metadata reservation crossed floor")
	}
	free()
	free2, err := ledger.reserve(space, 8192)
	if err != nil {
		t.Fatal(err)
	}
	free2()
}

func fixtureCheckedClient(ctx context.Context, srv *httptest.Server) *checkedClient {
	c := newCheckedClient(ctx)
	tr := c.http.Transport.(*http.Transport)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	tr.TLSClientConfig.RootCAs = pool
	tr.DialContext = checkedDial(func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}, func(ctx context.Context, network, addr string) (net.Conn, error) {
		d := net.Dialer{}
		conn, err := d.DialContext(ctx, network, srv.Listener.Addr().String())
		if err != nil {
			return nil, err
		}
		return fixturePeer{conn, &net.TCPAddr{IP: net.ParseIP("8.8.8.8"), Port: 443}}, nil
	})
	return c
}
func TestActualBodyIdleAndTotalDeadlines(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	c := fixtureCheckedClient(t.Context(), srv)
	for _, idle := range []bool{false, true} {
		req, _ := http.NewRequest("GET", "https://example.com/stall", nil)
		total := 100 * time.Millisecond
		if idle {
			total = time.Second
		}
		resp, err := c.do(req, total)
		if err != nil {
			t.Fatal("header failed", err)
		}
		if idle {
			resp.Body.(*boundedBody).idle = 50 * time.Millisecond
		}
		start := time.Now()
		_, err = readBounded(resp.Body, 1024)
		_ = resp.Body.Close()
		if err == nil || time.Since(start) > 800*time.Millisecond {
			t.Fatal("body deadline failed")
		}
	}
}
func TestNativeTLSSessionAndForm(t *testing.T) {
	app, id := nativeManagementApp(t, nativeManagementFeed)
	g := testGate(t, app)
	g.proxy = netip.Addr{}
	srv := httptest.NewTLSServer(g.middleware(app.routes()))
	defer srv.Close()
	get, _ := http.NewRequest("GET", srv.URL+"/add", nil)
	get.Host = g.host
	get.SetBasicAuth("test", "synthetic-password-long")
	resp, err := srv.Client().Do(get)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	cookies := resp.Cookies()
	if err != nil || resp.StatusCode != 200 || len(cookies) != 1 {
		t.Fatal("native TLS session failed")
	}
	r := httptest.NewRequest("GET", "https://podcairn.invalid/add", nil)
	r.AddCookie(cookies[0])
	token := g.sessionToken(r, netip.MustParseAddr("127.0.0.1"), time.Now())
	if token == "" || !bytes.Contains(body, []byte(token)) {
		t.Fatal("native token missing")
	}
	values := currentPauseForm(t, app.Roots.catalogue, id, url.Values{"csrf": {token}})
	post, _ := http.NewRequest("POST", srv.URL+"/podcasts/"+publicID(id)+"/pause", strings.NewReader(values.Encode()))
	post.Host = g.host
	post.SetBasicAuth("test", "synthetic-password-long")
	post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	post.Header.Set("Origin", g.origin)
	post.AddCookie(cookies[0])
	client := srv.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	result, err := client.Do(post)
	if err != nil {
		t.Fatal(err)
	}
	_ = result.Body.Close()
	if result.StatusCode != 303 {
		t.Fatal("native TLS form rejected")
	}
}
