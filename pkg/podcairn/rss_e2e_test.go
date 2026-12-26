package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/xml"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type rssTestCredential struct{ user, secret string }

type rssTestGateway struct {
	server   *httptest.Server
	cookie   *http.Cookie
	csrf     string
	delivery *rssDelivery
}

// Real TLS, not an asserted X-Forwarded-Proto header. The fixture trusts
// only httptest's local test certificate and has no external destinations.
func newRSSNativeTLS(t *testing.T, r *archiveRoots) *rssTestGateway {
	t.Helper()
	return newRSSNativeTLSConfigured(t, r, nil)
}
func newRSSNativeTLSConfigured(t *testing.T, r *archiveRoots, configure func(*httptest.Server, *App)) *rssTestGateway {
	t.Helper()
	return newRSSNativeTLSWithBudgets(t, r, defaultResourceBudgets(), configure)
}

func newRSSNativeTLSWithBudgets(t *testing.T, r *archiveRoots, budgets resourceBudgets, configure func(*httptest.Server, *App)) *rssTestGateway {
	t.Helper()
	ctx := t.Context()
	app := &App{Roots: r, DataDir: anchorDir(r.media), Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat(), budgets: budgets, coverSlots: make(chan struct{}, 2)}
	hash := testGate(t, app).password
	s := httptest.NewUnstartedServer(nil)
	origin := "https://" + s.Listener.Addr().String()
	g, e := managementGate(Config{ManagementMode: "basic", AuthUser: "test", authPasswordHash: &hash, PublicOrigin: origin, TLSCertFile: "test-only", TLSKeyFile: "test-only", budgets: budgets})
	catMust(t, e)
	app.rss = newRSSDeliveryWithBudgets(ctx, r, origin, budgets)
	app.rss.feedPatience, app.rss.grantWait = time.Second, 200*time.Millisecond
	g.rss = app.rss
	s.Config.Handler = g.middleware(app.routes())
	if configure != nil {
		configure(s, app)
	}
	s.StartTLS()
	t.Cleanup(func() { s.Close(); app.rss.stopAndWait() })
	cookie, token, e := g.newSession(netip.MustParseAddr("127.0.0.1"), time.Now())
	catMust(t, e)
	return &rssTestGateway{s, cookie, token, app.rss}
}

func (g *rssTestGateway) exchange(t *testing.T, method, path string, cred rssTestCredential, headers http.Header, form url.Values) (int, http.Header, []byte) {
	t.Helper()
	return g.exchangeWithin(t, method, path, cred, headers, form, 15*time.Second)
}

func (g *rssTestGateway) exchangeWithin(t *testing.T, method, path string, cred rssTestCredential, headers http.Header, form url.Values, timeout time.Duration) (int, http.Header, []byte) {
	t.Helper()
	var body io.Reader
	if form != nil {
		form.Set("csrf", g.csrf)
		body = strings.NewReader(form.Encode())
	}
	req, e := http.NewRequest(method, g.server.URL+path, body)
	if e != nil {
		t.Fatal("local request construction failed")
	}
	for k, v := range headers {
		req.Header[k] = v
	}
	if cred.user != "" {
		req.SetBasicAuth(cred.user, cred.secret)
	}
	if form != nil {
		req.SetBasicAuth("test", "synthetic-password-long")
		req.AddCookie(g.cookie)
		req.Header.Set("Origin", g.server.URL)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	client := *g.server.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client.Timeout = patience(timeout)
	res, e := client.Do(req)
	if e != nil {
		t.Fatal("local HTTPS request failed")
	}
	defer res.Body.Close()
	b, e := io.ReadAll(io.LimitReader(res.Body, maxFeedSize+1))
	catMust(t, e)
	return res.StatusCode, res.Header, b
}
func (g *rssTestGateway) action(t *testing.T, path, action, grant string, status int) rssTestCredential {
	t.Helper()
	// Tests name a Basic credential by its user name; forms use its identity.
	if grant != "" && !rssID(grant) {
		catMust(t, g.delivery.roots.catalogue.read(t.Context(), func(q *sql.Conn) error {
			return q.QueryRowContext(t.Context(), `SELECT grant_id FROM rss_grants WHERE login_name=? AND instr(?,podcast_id)>0`, grant, path).Scan(&grant)
		}))
	}
	form := url.Values{"action": {action}, "grant": {grant}}
	if action == "rotate" || action == "revoke" || action == "disable" || action == "reactivate" {
		code, _, b := g.exchange(t, "POST", path, rssTestCredential{}, nil, url.Values{"action": {"prepare-" + action}, "grant": {grant}})
		if code != 200 {
			t.Fatalf("prepare %s: %d", action, code)
		}
		form.Set("confirmation", managementHidden(t, string(b), "confirmation"))
		form.Set("activation", managementHidden(t, string(b), "activation"))
	}
	code, _, b := g.exchange(t, "POST", path, rssTestCredential{}, nil, form)
	if code != status {
		t.Fatalf("action %s: %d, expected %d", action, code, status)
	}
	if action != "create" && action != "rotate" {
		return rssTestCredential{}
	}
	match := regexp.MustCompile(`Username: <code>([A-Za-z0-9._-]{1,32})</code>.*Password: <code>([A-Za-z0-9_-]{43})</code>`).FindSubmatch(b)
	if len(match) != 3 {
		t.Fatal("no one-time generated credential")
	}
	return rssTestCredential{string(match[1]), string(match[2])}
}
func (g *rssTestGateway) feed(t *testing.T, id string, cred rssTestCredential, count int) rssDocument {
	t.Helper()
	code, h, b := g.exchange(t, "GET", "/archive/"+id+"/feed.xml", cred, nil, nil)
	if code != 200 || h.Get("Cache-Control") != "private, no-store" || h.Get("X-Robots-Tag") == "" {
		t.Fatalf("feed %d", code)
	}
	if bytes.Contains(b, []byte("example.com")) || bytes.Contains(b, []byte("SyntheticLocatorSecret")) || bytes.Contains(b, []byte(cred.user)) || bytes.Contains(b, []byte(cred.secret)) {
		t.Fatal("private source or credential propagated")
	}
	var doc rssDocument
	catMust(t, xml.Unmarshal(b, &doc))
	if len(doc.Channel.Items) != count {
		t.Fatalf("feed count %d, want %d", len(doc.Channel.Items), count)
	}
	return doc
}

// Exercise the ordinary add/refresh scheduler against actual HTTPS framing,
// then the archive HTTPS server against every qualified container. Only the
// upstream DNS/dial path is replaced by a closed, synthetic loopback route.
func TestRSSPlayableArchiveTLSLifecycle(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
	fixtures := []struct {
		name, mime, format string
		data               []byte
	}{
		{name: "plain.mp3", mime: "audio/x-mp3", format: "mp3"},
		{name: "aac.m4a", mime: "audio/mp4", format: "m4a"},
		{name: "alac.m4a", mime: "audio/x-m4a", format: "m4a"},
		{name: "chapters.m4b", mime: "audio/mp4", format: "m4b"},
		{name: "chapters-cover.m4b", mime: "audio/mp4", format: "m4b"},
		{name: "audio.mp4", mime: "video/mp4", format: "mp4"},
		{name: "audio.flac", mime: "audio/x-flac", format: "flac"},
		{name: "vorbis.ogg", mime: "application/ogg", format: "ogg"},
		{name: "audio.opus", mime: "audio/opus", format: "opus"},
	}
	for i := range fixtures {
		b, e := os.ReadFile("testdata/media/" + fixtures[i].name)
		catMust(t, e)
		fixtures[i].data = b
	}
	var pngBytes bytes.Buffer
	catMust(t, png.Encode(&pngBytes, image.NewRGBA(image.Rect(0, 0, 16, 16))))
	var available atomic.Int32
	available.Store(int32(len(fixtures) - 1))
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Host != "example.com" {
			http.Error(w, "unexpected fixture host", 400)
			return
		}
		if req.URL.Path == "/feed" {
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprint(w, `<rss version="2.0"><channel><title>Synthetic archive &amp; library</title><image><url>https://example.com/art.png</url></image>`)
			for i, f := range fixtures[:available.Load()] {
				fmt.Fprintf(w, `<item><guid>synthetic-%d</guid><title>Episode %d &amp; music</title><pubDate>%s</pubDate><enclosure url="https://example.com/media/%s?token=SyntheticLocatorSecret%d" length="%d" type="%s"/></item>`, i, i, time.Date(2026, 1, i+1, 0, 0, 0, 0, time.UTC).Format(time.RFC1123Z), f.name, i, len(f.data), f.mime)
			}
			fmt.Fprint(w, `</channel></rss>`)
			return
		}
		if req.URL.Path == "/art.png" {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes.Bytes())
			return
		}
		for _, f := range fixtures {
			if req.URL.Path == "/media/"+f.name {
				w.Header().Set("Content-Type", f.mime)
				w.Header().Set("Content-Length", fmt.Sprint(len(f.data)))
				_, _ = w.Write(f.data)
				return
			}
		}
		http.NotFound(w, req)
	}))
	defer upstream.Close()
	transport := upstream.Client().Transport.(*http.Transport).Clone()
	defer transport.CloseIdleConnections()
	transport.DisableCompression = true
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "example.com:443" {
			return nil, errOutboundPolicy
		}
		return (&net.Dialer{}).DialContext(ctx, network, upstream.Listener.Addr().String())
	}
	sctx, cancel := context.WithCancel(ctx)
	client := &checkedClient{ctx: sctx, http: &http.Client{Transport: transport, CheckRedirect: checkedRedirect}}
	app := &App{Roots: r, DataDir: media, Client: client, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat()}
	s := newScheduler(sctx, app)
	app.scheduler = s
	finished := make(chan struct{})
	go func() { defer close(finished); s.run(time.Hour) }()
	defer func() { cancel(); <-finished }()
	_, e := s.enqueue([]schedulerJob{{kind: "add", locator: "https://example.com/feed"}})
	catMust(t, e)
	wait := func(want int) {
		t.Helper()
		// Race instrumentation and slower runners increase catalogue and
		// filesystem work. Keep a bounded test-only completion deadline;
		// this does not change any scheduler or publication timeout.
		deadline := time.Now().Add(90 * time.Second)
		var n, intents, covers, roleCovers int
		var lastErr error
		for time.Now().Before(deadline) {
			e := r.catalogue.read(ctx, func(c *sql.Conn) error {
				return c.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM episodes WHERE phase='archived'),(SELECT count(*) FROM intents),(SELECT count(*) FROM artwork_evidence),(SELECT count(*) FROM companion_assets WHERE kind='artwork' AND episode_id IS NULL AND state='retained')`).Scan(&n, &intents, &covers, &roleCovers)
			})
			lastErr = e
			if e == nil && n == want && intents == 0 && covers == 1 && roleCovers == 1 {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("native scheduler: archived=%d/%d intents=%d covers=%d roleCovers=%d last read=%v", n, want, intents, covers, roleCovers, lastErr)
	}
	wait(len(fixtures) - 1)
	// The archived count does not mean the native coordinator has stopped
	// taking catalogue turns. Queue these fixture-only reads with a bounded
	// deadline; ordinary HTTP admission and scheduler locking stay unchanged.
	readCtx, stopRead := context.WithTimeout(context.WithValue(ctx, catalogueQueuedContext{}, true), 10*time.Second)
	defer stopRead()
	ids, e := catalogueIDs(readCtx, r.catalogue)
	catMust(t, e)
	if len(ids) != 1 {
		t.Fatal("wrong podcast count")
	}
	id := ids[0]
	available.Store(int32(len(fixtures)))
	m, e := loadCatalogueMeta(readCtx, r.catalogue, id)
	stopRead()
	catMust(t, e)
	_, e = s.enqueue([]schedulerJob{{kind: "refresh", podcastID: id, generation: m.Generation, sourceGeneration: m.SourceGeneration}})
	catMust(t, e)
	wait(len(fixtures))
	cancel()
	<-finished
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	catMust(t, e)
	type archived struct {
		id, name, format, hash string
		size                   int64
	}
	var archive []archived
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		rows, e := c.QueryContext(ctx, `SELECT e.episode_id,n.exact_name,e.format,e.final_sha256,e.final_size FROM episodes e JOIN path_claims n ON e.episode_id=n.episode_id ORDER BY e.ordinal`)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var v archived
			if e = rows.Scan(&v.id, &v.name, &v.format, &v.hash, &v.size); e != nil {
				return e
			}
			archive = append(archive, v)
		}
		return rows.Err()
	}))
	if len(archive) != len(fixtures) {
		t.Fatal("missing archival claims")
	}
	byID := map[string]archived{}
	for _, v := range archive {
		byID[v.id] = v
	}
	g := newRSSNativeTLS(t, r)
	manage := "/podcasts/" + publicID(id) + "/distribution"
	cred := g.action(t, manage, "create", "", 200)
	g.action(t, "/settings/distribution", "enable", "", 303)
	g.action(t, manage, "enable", "", 303)
	first := g.feed(t, id, cred, len(fixtures))
	if first.Channel.Title != "Synthetic archive & library" || first.Channel.Image == nil || first.Channel.ITunesImage != nil {
		t.Fatal("feed title/image missing")
	}
	imageURL, e := url.Parse(first.Channel.Image.URL)
	catMust(t, e)
	code, h, b := g.exchange(t, "GET", imageURL.Path, cred, nil, nil)
	if code != 200 || h.Get("Content-Type") != "image/jpeg" {
		t.Fatalf("cover %d", code)
	}
	_, e = jpeg.Decode(bytes.NewReader(b))
	catMust(t, e)
	for _, item := range first.Channel.Items {
		v, ok := byID[strings.TrimPrefix(item.GUID.Value, "urn:podcairn:")]
		if !ok || item.GUID.Permanent || item.Enclosure.Length != v.size || item.Enclosure.Type != rssMIME(v.format) {
			t.Fatal("wrong enclosure identity/type/size")
		}
		mediaURL, e := url.Parse(item.Enclosure.URL)
		catMust(t, e)
		if mediaURL.Host != strings.TrimPrefix(g.server.URL, "https://") {
			t.Fatal("untrusted enclosure origin")
		}
		code, h, b = g.exchange(t, "GET", mediaURL.Path, cred, nil, nil)
		if code != 200 || catalogueDigest(b) != v.hash || h.Get("Content-Type") != rssMIME(v.format) {
			t.Fatalf("media %s: %d", v.format, code)
		}
		code, h, part := g.exchange(t, "GET", mediaURL.Path, cred, http.Header{"Range": {"bytes=3-17"}}, nil)
		if code != 206 || !bytes.Equal(part, b[3:18]) || h.Get("Cache-Control") != "private, no-store" {
			t.Fatalf("range %s: %d", v.format, code)
		}
	}
	firstURL, e := url.Parse(first.Channel.Items[0].Enclosure.URL)
	catMust(t, e)
	code, h, _ = g.exchange(t, "HEAD", firstURL.Path, cred, nil, nil)
	if code != 200 {
		t.Fatal("HEAD", code)
	}
	etag := h.Get("ETag")
	code, _, _ = g.exchange(t, "GET", firstURL.Path, rssTestCredential{}, http.Header{"If-None-Match": {etag}}, nil)
	if code != 401 {
		t.Fatal("conditional auth bypass", code)
	}
	code, _, _ = g.exchange(t, "GET", firstURL.Path, cred, http.Header{"If-None-Match": {etag}}, nil)
	if code != 304 {
		t.Fatal("conditional request", code)
	}
	code, _, b = g.exchange(t, "POST", "/distribution/opml", rssTestCredential{}, nil, url.Values{})
	if code != 200 || !bytes.Contains(b, []byte("/archive/"+id+"/feed.xml")) || bytes.Contains(b, []byte(cred.secret)) || bytes.Contains(b, []byte(cred.user)) || bytes.Contains(b, []byte("example.com")) {
		t.Fatal("archive OPML not credential-free", code)
	}
	// Warm-cache same-size mutation must be absent from RSS and refused as media.
	v := byID[strings.TrimPrefix(first.Channel.Items[0].GUID.Value, "urn:podcairn:")]
	file := filepath.Join(media, folder, v.name)
	original, e := os.ReadFile(file)
	catMust(t, e)
	bad := bytes.Clone(original)
	bad[len(bad)-1] ^= 1
	catMust(t, os.WriteFile(file, bad, 0640))
	filtered := g.feed(t, id, cred, len(fixtures)-1)
	for _, i := range filtered.Channel.Items {
		if i.GUID.Value == "urn:podcairn:"+v.id {
			t.Fatal("mismatched file listed")
		}
	}
	code, _, _ = g.exchange(t, "GET", firstURL.Path, cred, nil, nil)
	if code != 503 {
		t.Fatal("mismatched media served", code)
	}
	catMust(t, os.WriteFile(file, original, 0640))
	_ = g.feed(t, id, cred, len(fixtures))
	urlGrant := issueURLGrant(t, g, id, "")
	assertURLFeedResources(t, g, id, cred, urlGrant, len(fixtures)+1)
	g.action(t, manage, "revoke", urlGrant.id, 303)
	g.server.Close()
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	g = newRSSNativeTLS(t, r)
	_ = g.feed(t, id, cred, len(fixtures))
	rotated := g.action(t, manage, "rotate", cred.user, 200)
	code, _, _ = g.exchange(t, "GET", "/archive/"+id+"/feed.xml", cred, nil, nil)
	if code != 401 {
		t.Fatal("old credential after rotation", code)
	}
	second := g.feed(t, id, rotated, len(fixtures))
	for i, item := range second.Channel.Items {
		if item.GUID != first.Channel.Items[i].GUID || item.Enclosure.Length != first.Channel.Items[i].Enclosure.Length {
			t.Fatal("rotation changed identity")
		}
		a, _ := url.Parse(item.Enclosure.URL)
		b, _ := url.Parse(first.Channel.Items[i].Enclosure.URL)
		if a.Path != b.Path {
			t.Fatal("rotation changed enclosure path")
		}
	}
	g.action(t, manage, "revoke", rotated.user, 303)
	code, _, _ = g.exchange(t, "GET", firstURL.Path, rotated, nil, nil)
	if code != 401 {
		t.Fatal("revoked media", code)
	}
	g.server.Close()
	catMust(t, r.Close())
	// Restore a backup taken before revocation. Both native and logical
	// restores must deny old grants even after explicit re-enablement.
	for _, logical := range []bool{false, true} {
		t.Run(fmt.Sprintf("restore-logical-%t", logical), func(t *testing.T) {
			base := t.TempDir()
			rcfg := cfg
			rcfg.ConfigDir = privateTestDir(t, filepath.Join(base, "config"))
			rcfg.MediaDir = testRestoreMediaDir(t, filepath.Join(base, "media"), rcfg.MediaPermissionProfile)
			catMust(t, restoreArchiveMode(ctx, rcfg, backup, false, logical))
			rest, e := acquireArchiveRoots(ctx, rcfg.ConfigDir, rcfg.MediaDir, false)
			catMust(t, e)
			defer rest.Close()
			for _, table := range []string{"rss_global", "rss_podcasts"} {
				catalogueCount(t, rest.catalogue, table, 0)
			}
			catalogueCount(t, rest.catalogue, "rss_grants", 1)
			for _, v := range archive {
				b, e := os.ReadFile(filepath.Join(rcfg.MediaDir, folder, v.name))
				catMust(t, e)
				if catalogueDigest(b) != v.hash {
					t.Fatal("archive changed on restore")
				}
			}
			g := newRSSNativeTLS(t, rest)
			g.action(t, "/settings/distribution", "enable", "", 303)
			g.action(t, manage, "enable", "", 303)
			code, _, _ = g.exchange(t, "GET", "/archive/"+id+"/feed.xml", cred, nil, nil)
			if code != 401 {
				t.Fatal("historical grant restored", code)
			}
			fresh := g.action(t, manage, "create", "", 200)
			third := g.feed(t, id, fresh, len(fixtures))
			for i := range third.Channel.Items {
				if third.Channel.Items[i].GUID != first.Channel.Items[i].GUID {
					t.Fatal("restore changed episode identity")
				}
			}
		})
	}
}

// Block only the test response writer, after the archive FD has been admitted.
// This exercises the slot and lock boundary without relying on TCP buffering.
type blockedArchiveWriter struct {
	*httptest.ResponseRecorder
	entered chan struct{}
	release <-chan struct{}
}

func (w *blockedArchiveWriter) SetWriteDeadline(time.Time) error { return nil }
func (w *blockedArchiveWriter) Write(b []byte) (int, error) {
	select {
	case <-w.entered:
	default:
		close(w.entered)
	}
	<-w.release
	return w.ResponseRecorder.Write(b)
}

func TestRSSConcurrentDeletionAdmission(t *testing.T) {
	ctx := t.Context()
	r, _, media, id, gen := deletionFixture(t)
	app := &App{Roots: r, DataDir: media, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat()}
	gate := testGate(t, app)
	budgets := defaultResourceBudgets()
	budgets.RSSStreams = 2
	app.rss = newRSSDeliveryWithBudgets(ctx, r, gate.origin, budgets)
	app.rss.feedPatience, app.rss.grantWait = time.Second, 200*time.Millisecond
	gate.rss = app.rss
	h := gate.middleware(app.routes())
	session := sessionFor(t, gate)
	manage := "/podcasts/" + publicID(id) + "/distribution"
	post := func(path, action string) *httptest.ResponseRecorder {
		return request(h, postRequest(path, session, url.Values{"action": {action}}))
	}
	w := post(manage, "create")
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	m := regexp.MustCompile(`Username: <code>([A-Za-z0-9._-]{1,32})</code>.*Password: <code>([A-Za-z0-9_-]{43})</code>`).FindStringSubmatch(w.Body.String())
	if len(m) != 3 {
		t.Fatal("grant not created")
	}
	if post("/settings/distribution", "enable").Code != 303 || post(manage, "enable").Code != 303 {
		t.Fatal("enable failed")
	}
	var episode, folder, name string
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT e.episode_id,p.folder_name,c.exact_name FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id JOIN path_claims c ON c.episode_id=e.episode_id WHERE e.podcast_id=? LIMIT 1`, id).Scan(&episode, &folder, &name)
	}))
	full, e := os.ReadFile(filepath.Join(media, folder, name))
	catMust(t, e)
	path := "/archive/" + id + "/media/" + episode
	get := func(path string) *http.Request {
		q := protectedRequest("GET", path, nil)
		q.SetBasicAuth(m[1], m[2])
		return q
	}
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	var writers []*blockedArchiveWriter
	var done []chan struct{}
	for range 2 {
		bw := &blockedArchiveWriter{httptest.NewRecorder(), make(chan struct{}), release}
		finished := make(chan struct{})
		writers = append(writers, bw)
		done = append(done, finished)
		go func() { defer close(finished); h.ServeHTTP(bw, get(path)) }()
		select {
		case <-bw.entered:
		case <-finished:
			t.Fatal("stream not admitted", bw.Code)
		case <-time.After(5 * time.Second):
			t.Fatal("stream did not start")
		}
	}
	if w := request(h, get(path)); w.Code != 429 || w.Header().Get("Retry-After") != "1" {
		t.Fatal("third stream", w.Code, w.Header().Get("Retry-After"))
	}
	if w := request(h, protectedRequest("GET", "/", nil)); w.Code != 200 {
		t.Fatal("management starved", w.Code)
	}
	catMust(t, beginDeletion(ctx, r, id, gen, 2))
	if w := request(h, get("/archive/"+id+"/feed.xml")); w.Code != 401 {
		t.Fatal("deletion exposed feed", w.Code)
	}
	if w := request(h, get(path)); w.Code != 401 {
		t.Fatal("deletion exposed media", w.Code)
	}
	complete, e := processDeletion(ctx, r, id, nil)
	catMust(t, e)
	if !complete {
		t.Fatal("deletion did not complete")
	}
	close(release)
	for i, ch := range done {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal("admitted stream did not finish")
		}
		if writers[i].Code != 200 || !bytes.Equal(writers[i].Body.Bytes(), full) {
			t.Fatal("admitted inode changed")
		}
	}
	if len(app.rss.streams) != 0 {
		t.Fatal("stream slots leaked")
	}
}

func TestRSSConcurrentRepairAdmission(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	raw, e := os.ReadFile("testdata/media/chapters-cover.m4b")
	catMust(t, e)
	changed := bytes.ReplaceAll(raw, []byte("Synthetic tone"), []byte("Synthetic song"))
	if bytes.Equal(raw, changed) {
		t.Fatal("missing fixture tag")
	}
	item := sampleItem("synthetic-rss-repair", "Synthetic episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio/episode.m4b")
	item.Enclosure.Length = fmt.Sprint(len(raw))
	item.Enclosure.Type = "audio/mp4"
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	client := func(data []byte) HTTPClient {
		return fixtureHTTP(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() != item.Enclosure.URL {
				t.Fatal("unexpected fixture locator")
			}
			return &http.Response{StatusCode: 200, Request: req, ContentLength: int64(len(data)), Header: http.Header{"Content-Type": {"audio/mp4"}}, Body: io.NopCloser(bytes.NewReader(data))}, nil
		})
	}
	catMust(t, ingestCatalogueEpisode(ctx, r, client(raw), j))
	var name string
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT exact_name FROM path_claims WHERE episode_id=?`, j.id).Scan(&name)
	}))
	path := filepath.Join(media, j.folder, name)
	app := &App{Roots: r, DataDir: media, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat()}
	gate := testGate(t, app)
	app.rss = newRSSDelivery(ctx, r, gate.origin)
	app.rss.feedPatience, app.rss.grantWait = time.Second, 200*time.Millisecond
	gate.rss = app.rss
	h := gate.middleware(app.routes())
	session := sessionFor(t, gate)
	manage := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	post := func(path, action string) *httptest.ResponseRecorder {
		return request(h, postRequest(path, session, url.Values{"action": {action}}))
	}
	w := post(manage, "create")
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	m := regexp.MustCompile(`Username: <code>([A-Za-z0-9._-]{1,32})</code>.*Password: <code>([A-Za-z0-9_-]{43})</code>`).FindStringSubmatch(w.Body.String())
	if len(m) != 3 {
		t.Fatal("no grant")
	}
	if post("/settings/distribution", "enable").Code != 303 || post(manage, "enable").Code != 303 {
		t.Fatal("enable failed")
	}
	feedPath := "/archive/" + testPodcastID + "/feed.xml"
	mediaPath := "/archive/" + testPodcastID + "/media/" + j.id
	get := func(path string) *http.Request {
		q := protectedRequest("GET", path, nil)
		q.SetBasicAuth(m[1], m[2])
		return q
	}
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	bw := &blockedArchiveWriter{httptest.NewRecorder(), make(chan struct{}), release}
	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(bw, get(mediaPath)) }()
	select {
	case <-bw.entered:
	case <-done:
		t.Fatal("stream not admitted", bw.Code)
	case <-time.After(5 * time.Second):
		t.Fatal("stream not started")
	}
	// Simulate a missing archived name; the admitted read descriptor still pins
	// the original immutable inode. No in-place writes to an open media file.
	catMust(t, os.Remove(path))
	p, e := previewRepair(ctx, r, testPodcastID, j.id, "", "missing-exact", "upstream", localRepairAuthority(), client(changed), qualifiedRepairExchange, nil)
	catMust(t, e)
	if !repairReplacement(p.Mode) || p.Candidate != catalogueDigest(changed) {
		t.Fatal("incorrect repair classification")
	}
	if w := request(h, get(mediaPath)); w.Code != 404 {
		t.Fatal("preview exposed a candidate", w.Code)
	}
	w = request(h, get(feedPath))
	if w.Code != 200 {
		t.Fatal("feed during preview", w.Code)
	}
	var doc rssDocument
	catMust(t, xml.Unmarshal(w.Body.Bytes(), &doc))
	if len(doc.Channel.Items) != 0 {
		t.Fatal("preview listed an uncommitted file")
	}
	catMust(t, confirmExactRepair(ctx, r, testPodcastID, j.id, p.Transaction, p.Token, p.Mode, qualifiedRepairExchange, nil))
	repairBytes(t, path, changed)
	w = request(h, get(mediaPath))
	if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), changed) {
		t.Fatal("committed candidate not served", w.Code)
	}
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("old stream failed to finish")
	}
	if bw.Code != 200 || !bytes.Equal(bw.Body.Bytes(), raw) {
		t.Fatal("previous admission switched inode")
	}
	catalogueCount(t, r.catalogue, "repair_history", 1)
	catalogueCount(t, r.catalogue, "intents", 0)
}
