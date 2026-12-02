package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// Only synthetic credentials are used. Assertions never report a capability
// URL or one-time response in failure diagnostics.
func issueURLGrant(t *testing.T, g *rssTestGateway, podcast, rotate string) rssCredential {
	t.Helper()
	manage := "/podcasts/" + publicID(podcast) + "/distribution"
	form := url.Values{"action": {"create"}, "credential_type": {"url"}, "label": {"Synthetic URL client"}}
	if rotate != "" {
		code, _, b := g.exchange(t, "POST", manage, rssTestCredential{}, nil, url.Values{"action": {"prepare-rotate"}, "grant": {rotate}})
		if code != 200 {
			t.Fatalf("prepare URL rotation: %d", code)
		}
		form = url.Values{"action": {"rotate"}, "grant": {rotate}, "confirmation": {managementHidden(t, string(b), "confirmation")}, "activation": {managementHidden(t, string(b), "activation")}}
	}
	code, h, b := g.exchange(t, "POST", manage, rssTestCredential{}, nil, form)
	if code != 200 || h.Get("Cache-Control") != "no-store" {
		t.Fatalf("issue URL: %d", code)
	}
	match := regexp.MustCompile(`Private URL: <code class="wrap-value">([^<]+)</code>`).FindSubmatch(b)
	if len(match) != 2 {
		t.Fatal("one-time URL absent")
	}
	prefix := g.server.URL + "/archive/" + podcast + "/url/"
	text := string(match[1])
	if !strings.HasPrefix(text, prefix) || !strings.HasSuffix(text, "/feed.xml") {
		t.Fatal("wrong URL scope")
	}
	id, secret, ok := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(text, prefix), "/feed.xml"), ".")
	c := rssCredential{rssURL, id, secret}
	if !ok || !c.valid() || bytes.Contains(b, []byte("Password: <code>")) {
		t.Fatal("wrong one-time URL credential")
	}
	return c
}

func rssURLPath(c rssCredential, podcast, resource string) string {
	return c.base("", podcast) + resource
}

func fetchURLResource(t *testing.T, g *rssTestGateway, path string, headers http.Header) (int, http.Header, []byte) {
	t.Helper()
	return rssProofExchange(t, g, "GET", path, rssTestCredential{}, headers)
}

// Large projected assets exceed the ordinary feed-test response buffer.
// Do not follow redirects or print URL-bearing transport errors.
func fetchLargeURLResource(t *testing.T, g *rssTestGateway, path string, limit int64) (int, http.Header, []byte) {
	t.Helper()
	client := *g.server.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client.Timeout = time.Minute
	res, e := client.Get(g.server.URL + path)
	if e != nil {
		t.Fatal("large resource transport failed")
	}
	defer res.Body.Close()
	data, e := io.ReadAll(io.LimitReader(res.Body, limit))
	catMust(t, e)
	return res.StatusCode, res.Header, data
}

func requireURLPrivate(t *testing.T, h http.Header) {
	t.Helper()
	if h.Get("Cache-Control") != "private, no-store" || h.Get("Referrer-Policy") != "no-referrer" || h.Get("Location") != "" || h.Get("Set-Cookie") != "" || h.Get("WWW-Authenticate") != "" {
		t.Fatal("incorrect URL response privacy headers")
	}
}

// Compare two independently retrieved complete feeds. Walk all local URL
// attributes and element values, then every qualified referenced resource,
// including child chapter artwork. This verifies the actual TLS HTTP contract
// without cookies or authorization headers, not only URL generation.
func assertURLFeedResources(t *testing.T, g *rssTestGateway, podcast string, basic rssTestCredential, c rssCredential, minResources int) []byte {
	t.Helper()
	base := g.server.URL + "/archive/" + podcast
	private := c.base(g.server.URL, podcast)
	var feed, reference []byte
	deadline := time.Now().Add(time.Minute)
	for {
		code, h, b := fetchURLResource(t, g, rssURLPath(c, podcast, "/feed.xml"), nil)
		if code == 200 {
			requireURLPrivate(t, h)
			feed = b
			break
		}
		if code != 503 || time.Now().After(deadline) {
			t.Fatalf("URL feed response %d", code)
		}
		time.Sleep(250 * time.Millisecond)
	}
	code, _, reference := rssProofExchange(t, g, "GET", "/archive/"+podcast+"/feed.xml", basic, nil)
	if code != 200 || !bytes.Equal(bytes.ReplaceAll(feed, []byte(private), []byte(base)), reference) {
		t.Fatal("URL feed differs from Basic projection")
	}
	links := map[string]bool{}
	add := func(v string) {
		v = strings.TrimSpace(v)
		if !strings.HasPrefix(v, g.server.URL+"/archive/") {
			return
		}
		if !strings.HasPrefix(v, private+"/") {
			t.Fatal("local URL missing its scoped capability")
		}
		path := strings.TrimPrefix(v, g.server.URL)
		if path != rssURLPath(c, podcast, "/feed.xml") {
			links[path] = true
		}
	}
	dec := xml.NewDecoder(bytes.NewReader(feed))
	for {
		tok, e := dec.Token()
		if e == io.EOF {
			break
		}
		catMust(t, e)
		switch v := tok.(type) {
		case xml.StartElement:
			for _, a := range v.Attr {
				add(a.Value)
			}
		case xml.CharData:
			add(string(v))
		}
	}
	if len(links) < minResources {
		t.Fatalf("too few resources: %d want at least %d", len(links), minResources)
	}
	done := map[string]bool{}
	for len(done) < len(links) {
		for path := range links {
			if done[path] {
				continue
			}
			done[path] = true
			code, h, b := fetchURLResource(t, g, path, nil)
			if code != 200 {
				t.Fatalf("independent resource: %d", code)
			}
			requireURLPrivate(t, h)
			basicPath := strings.Replace(path, rssURLPath(c, podcast, ""), "/archive/"+podcast, 1)
			// Independently verify the same resource cannot be fetched without
			// credentials or using a different syntactically valid secret.
			if dc, _, _ := rssProofExchange(t, g, "GET", basicPath, rssTestCredential{}, nil); dc != 401 {
				t.Fatalf("resource missing credential: %d", dc)
			}
			wrong := strings.Replace(path, c.secret, strings.Repeat("A", 43), 1)
			if dc, dh, _ := fetchURLResource(t, g, wrong, nil); dc != 401 {
				t.Fatalf("resource wrong URL secret: %d", dc)
			} else {
				requireURLPrivate(t, dh)
			}
			bc, bh, bb := rssProofExchange(t, g, "GET", basicPath, basic, nil)
			if bc != 200 || h.Get("Content-Type") != bh.Get("Content-Type") {
				t.Fatalf("resource type mismatch: %d", bc)
			}
			if h.Get("Content-Length") != "" && h.Get("Content-Length") != fmt.Sprint(len(b)) {
				t.Fatal("resource length mismatch")
			}
			if h.Get("Content-Type") == "application/json+chapters" {
				var doc podcastChapters
				catMust(t, json.Unmarshal(b, &doc))
				for _, ch := range doc.Chapters {
					if ch.Image != "" {
						add(ch.Image)
					}
				}
				b = bytes.ReplaceAll(b, []byte(private), []byte(base))
			}
			if !bytes.Equal(b, bb) {
				t.Fatal("resource bytes or qualified projection changed")
			}
		}
	}
	return feed
}

// Capture the application's normal structured diagnostics without logging
// requests or inspecting a real client or proxy's external log configuration.
type rssDiagnosticBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *rssDiagnosticBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}
func (b *rssDiagnosticBuffer) contains(s string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Contains(b.b.Bytes(), []byte(s))
}

func TestRSSURLCredentialLifecycle(t *testing.T) {
	previousLog := slog.Default()
	var diagnostics rssDiagnosticBuffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&diagnostics, nil)))
	t.Cleanup(func() { slog.SetDefault(previousLog) })
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", DownloadWorkers: 1, PollInterval: time.Hour}
	catMust(t, writeArchiveConfig(r, cfg, true))
	nativeIngestFixture(t, r, media, 1)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(audio), j))
	labelFixtureArchives(t, r.catalogue, 3, 3)
	other := fmt.Sprintf("%032x", 3)
	g := newRSSNativeTLS(t, r)
	manage := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	basic := g.action(t, manage, "create", "", 200)
	a := issueURLGrant(t, g, testPodcastID, "")
	b := issueURLGrant(t, g, testPodcastID, "")
	otherGrant := issueURLGrant(t, g, other, "")
	path := rssURLPath(a, testPodcastID, "/feed.xml")
	mediaPath := rssURLPath(a, testPodcastID, "/media/"+j.id)
	checkDenied := func(method, path string, cred rssTestCredential, headers http.Header, want int) {
		t.Helper()
		code, h, body := rssProofExchange(t, g, method, path, cred, headers)
		if code != want || h.Get("Location") != "" || bytes.Contains(body, []byte(a.secret)) || bytes.Contains(body, []byte(b.secret)) {
			t.Fatalf("credential denial status %d wanted %d", code, want)
		}
		if strings.Contains(path, "/url/") && h.Get("WWW-Authenticate") != "" {
			t.Fatal("URL denial challenged for Basic")
		}
	}
	checkDenied("GET", path, rssTestCredential{}, nil, 401)
	g.action(t, "/distribution", "enable", "", 303)
	checkDenied("GET", path, rssTestCredential{}, nil, 401)
	g.action(t, manage, "enable", "", 303)
	g.action(t, "/podcasts/"+publicID(other)+"/distribution", "enable", "", 303)
	first := assertURLFeedResources(t, g, testPodcastID, basic, a, 1)
	second := assertURLFeedResources(t, g, testPodcastID, basic, b, 1)
	if bytes.Contains(first, []byte(b.secret)) || bytes.Contains(second, []byte(a.secret)) {
		t.Fatal("cross-grant feed reuse")
	}
	code, h, full := fetchURLResource(t, g, mediaPath, nil)
	if code != 200 {
		t.Fatal(code)
	}
	requireURLPrivate(t, h)
	etag := h.Get("ETag")
	if etag == "" {
		t.Fatal("missing media ETag")
	}
	code, h, part := fetchURLResource(t, g, mediaPath, http.Header{"Range": {"bytes=4-19"}})
	if code != 206 || !bytes.Equal(part, full[4:20]) {
		t.Fatal("URL range")
	}
	requireURLPrivate(t, h)
	code, h, empty := rssProofExchange(t, g, "HEAD", mediaPath, rssTestCredential{}, nil)
	if code != 200 || len(empty) != 0 || h.Get("Content-Length") != fmt.Sprint(len(full)) {
		t.Fatal("URL HEAD")
	}
	requireURLPrivate(t, h)
	code, h, _ = fetchURLResource(t, g, mediaPath, http.Header{"If-None-Match": {etag}})
	if code != 304 {
		t.Fatal("URL conditional", code)
	}
	requireURLPrivate(t, h)
	checkDenied("GET", "/archive/"+testPodcastID+"/media/"+j.id, rssTestCredential{}, http.Header{"If-None-Match": {etag}}, 401)
	checkDenied("GET", "/archive/"+testPodcastID+"/feed.xml", rssTestCredential{a.id, a.secret}, nil, 401)
	checkDenied("GET", rssURLPath(rssCredential{rssURL, basic.user, basic.secret}, testPodcastID, "/feed.xml"), rssTestCredential{}, nil, 401)
	checkDenied("GET", rssURLPath(otherGrant, testPodcastID, "/feed.xml"), rssTestCredential{}, nil, 401)
	checkDenied("GET", rssURLPath(a, other, "/feed.xml"), rssTestCredential{}, nil, 401)
	checkDenied("GET", path, basic, nil, 401)
	checkDenied("GET", path, rssTestCredential{}, http.Header{"Authorization": {"Basic invalid", "Basic invalid"}}, 401)
	checkDenied("GET", rssURLPath(rssCredential{rssURL, a.id, b.secret}, testPodcastID, "/feed.xml"), rssTestCredential{}, nil, 401)
	for _, invalid := range []string{path + "?token=a&token=b", strings.Replace(path, ".", "%2E", 1), "/" + path, "/junk/../" + strings.TrimPrefix(path, "/"), strings.Replace(path, "/feed.xml", "/url/duplicate/feed.xml", 1), strings.Replace(path, "/feed.xml", "/../feed.xml", 1), "/junk//" + strings.TrimPrefix(path, "/"), strings.TrimPrefix(path, "/archive/"+testPodcastID)} {
		checkDenied("GET", invalid, rssTestCredential{}, nil, 404)
	}
	checkDenied("GET", "/", rssTestCredential{a.id, a.secret}, nil, 401)
	checkDenied("POST", path, rssTestCredential{}, nil, 405)
	for _, spoof := range []bool{false, true} {
		q := httptest.NewRequest("GET", strings.Replace(g.server.URL, "https://", "http://", 1)+path, nil)
		if spoof {
			q.Header.Set("X-Forwarded-Proto", "https")
			q.Header.Set("X-Forwarded-Host", q.Host)
		}
		w := httptest.NewRecorder()
		g.server.Config.Handler.ServeHTTP(w, q)
		if w.Code != 403 || strings.Contains(w.Body.String(), a.secret) {
			t.Fatal("insecure or forged HTTPS accepted", w.Code)
		}
		requireURLPrivate(t, w.Header())
	}
	// Different grant and Basic resource requests can run simultaneously. Each
	// uses an ordinary HTTP request, without sharing any response cache.
	var wg sync.WaitGroup
	for _, q := range []struct {
		path  string
		basic rssTestCredential
	}{{rssURLPath(b, testPodcastID, "/media/"+j.id), rssTestCredential{}}, {"/archive/" + testPodcastID + "/media/" + j.id, basic}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, e := http.NewRequest("GET", g.server.URL+q.path, nil)
			if e != nil {
				t.Error("request construction")
				return
			}
			if q.basic.user != "" {
				req.SetBasicAuth(q.basic.user, q.basic.secret)
			}
			deadline := time.Now().Add(20 * time.Second)
			for {
				res, e := g.server.Client().Do(req)
				if e != nil {
					t.Error("parallel resource transport")
					return
				}
				data, e := io.ReadAll(res.Body)
				res.Body.Close()
				if e == nil && (res.StatusCode == 503 || res.StatusCode == 429) && time.Now().Before(deadline) {
					time.Sleep(250 * time.Millisecond)
					continue
				}
				if e != nil || res.StatusCode != 200 || !bytes.Equal(data, full) {
					t.Errorf("parallel resource status %d", res.StatusCode)
				}
				return
			}
		}()
	}
	wg.Wait()
	a2 := issueURLGrant(t, g, testPodcastID, a.id)
	checkDenied("GET", path, rssTestCredential{}, nil, 401)
	checkDenied("GET", mediaPath, rssTestCredential{}, http.Header{"If-None-Match": {etag}}, 401)
	after := assertURLFeedResources(t, g, testPodcastID, basic, a2, 1)
	if !bytes.Equal(bytes.ReplaceAll(first, []byte(a.base(g.server.URL, testPodcastID)), []byte("BASE")), bytes.ReplaceAll(after, []byte(a2.base(g.server.URL, testPodcastID)), []byte("BASE"))) {
		t.Fatal("rotation changed archive identity")
	}
	g.action(t, manage, "disable", "", 303)
	checkDenied("GET", rssURLPath(a2, testPodcastID, "/feed.xml"), rssTestCredential{}, nil, 401)
	g.action(t, manage, "enable", "", 303)
	checkDenied("GET", path, rssTestCredential{}, nil, 401)
	g.action(t, "/distribution", "disable", "", 303)
	checkDenied("GET", rssURLPath(b, testPodcastID, "/feed.xml"), rssTestCredential{}, nil, 401)
	g.action(t, "/distribution", "enable", "", 303)
	code, _, _ = fetchURLResource(t, g, rssURLPath(b, testPodcastID, "/feed.xml"), nil)
	if code != 200 {
		t.Fatal("disable/re-enable revoked current grant", code)
	}
	g.action(t, manage, "revoke", b.id, 303)
	checkDenied("GET", rssURLPath(b, testPodcastID, "/media/"+j.id), rssTestCredential{}, nil, 401)
	code, _, body := g.exchange(t, "GET", manage, rssTestCredential{"test", "synthetic-password-long"}, nil, nil)
	if code != 200 {
		t.Fatal(code)
	}
	var logical bytes.Buffer
	catMust(t, exportLogical(ctx, r.catalogue, &logical))
	_, _, opml := g.exchange(t, "POST", "/distribution/opml", rssTestCredential{}, nil, url.Values{})
	for _, c := range []rssCredential{a, b, a2, otherGrant} {
		if bytes.Contains(body, []byte(c.secret)) || bytes.Contains(opml, []byte(c.secret)) || bytes.Contains(opml, []byte(c.id)) || bytes.Contains(logical.Bytes(), []byte(c.secret)) {
			t.Fatal("credential redisplayed or persisted")
		}
	}
	// Exercise the malformed route with valid management authentication too:
	// no canonicalizing redirect or management document may reflect the URL.
	checkDenied("GET", "/junk//"+strings.TrimPrefix(path, "/"), rssTestCredential{"test", "synthetic-password-long"}, nil, 404)
	// Restore the post-revocation snapshot, not an earlier stale snapshot.
	g.server.Close()
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	for _, name := range []string{logicalExportName, filepath.Join("config", catalogueName), backupManifestName} {
		data, e := os.ReadFile(filepath.Join(backup, name))
		catMust(t, e)
		for _, c := range []rssCredential{a, b, a2, otherGrant} {
			if bytes.Contains(data, []byte(c.secret)) {
				t.Fatal("plaintext in backup")
			}
		}
	}
	for _, c := range []rssCredential{a, b, a2, otherGrant} {
		if diagnostics.contains(c.secret) {
			t.Fatal("secret in application diagnostics")
		}
	}
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	g = newRSSNativeTLS(t, r)
	code, _, _ = fetchURLResource(t, g, rssURLPath(a2, testPodcastID, "/media/"+j.id), nil)
	if code != 200 {
		t.Fatal("restart lost URL grant", code)
	}
	g.server.Close()
	catMust(t, r.Close())
	for _, logicalRestore := range []bool{false, true} {
		t.Run(fmt.Sprintf("restore-logical-%t", logicalRestore), func(t *testing.T) {
			base := t.TempDir()
			dest := cfg
			dest.ConfigDir = privateTestDir(t, filepath.Join(base, "config"))
			dest.MediaDir = privateTestDir(t, filepath.Join(base, "media"))
			catMust(t, restoreArchiveMode(ctx, dest, backup, false, logicalRestore))
			rr, e := acquireArchiveRoots(ctx, dest.ConfigDir, dest.MediaDir, false)
			catMust(t, e)
			defer rr.Close()
			gg := newRSSNativeTLS(t, rr)
			defer gg.server.Close()
			gg.action(t, "/distribution", "enable", "", 303)
			gg.action(t, manage, "enable", "", 303)
			code, _, _ := fetchURLResource(t, gg, rssURLPath(a2, testPodcastID, "/feed.xml"), nil)
			if code != 401 {
				t.Fatal("restore bypassed review", code)
			}
			gg.action(t, manage, "reactivate", a2.id, 303)
			gg.action(t, manage, "reactivate", basic.user, 303)
			assertURLFeedResources(t, gg, testPodcastID, basic, a2, 1)
			code, _, data := fetchURLResource(t, gg, rssURLPath(a2, testPodcastID, "/media/"+j.id), nil)
			if code != 200 || !bytes.Equal(data, full) {
				t.Fatal("restored audio changed")
			}
			for _, c := range []rssCredential{a, b} {
				code, _, _ := fetchURLResource(t, gg, rssURLPath(c, testPodcastID, "/feed.xml"), nil)
				if code != 401 {
					t.Fatal("revoked grant in restored snapshot", code)
				}
			}
			db, e := os.ReadFile(filepath.Join(dest.ConfigDir, catalogueName))
			catMust(t, e)
			if bytes.Contains(db, []byte(a2.secret)) {
				t.Fatal("plaintext in restored catalogue")
			}
		})
	}
}

func TestRSSGrantV17UpgradeAndCapacity(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchiveVersion(t, 17)
	seedCatalogue(t, r.catalogue)
	id, e := rssRandom(16)
	catMust(t, e)
	secret, e := rssGrantSecret()
	catMust(t, e)
	salt, e := rssRandom(32)
	catMust(t, e)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`INSERT INTO rss_grants(grant_id,podcast_id,salt,verifier,created_at,client_label) VALUES(?,?,?,?,?,?)`, id, testPodcastID, salt, rssVerifier(salt, secret), time.Now().UTC().Format(time.RFC3339Nano), "Synthetic Basic")
		return e
	}))
	catMust(t, upgradeLockedCatalogue(ctx, r))
	if r.catalogue.version != 18 {
		t.Fatal("wrong schema")
	}
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var typ, hash string
		var pending bool
		e := q.QueryRowContext(ctx, `SELECT credential_type,verifier,restore_pending FROM rss_grants WHERE grant_id=?`, id).Scan(&typ, &hash, &pending)
		if e != nil {
			return e
		}
		if typ != rssBasic || hash != rssVerifier(salt, secret) || pending {
			t.Fatal("migration altered Basic grant")
		}
		return nil
	}))
	// The old aggregate grant limit silently capped usable archive count. The
	// indexed scope and eight-grant UI bound are sufficient for lookup/admission.
	labelFixtureArchives(t, r.catalogue, 3, 132)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		for i := 3; i <= 132; i++ {
			c := rssCredential{rssURL, fmt.Sprintf("%032x", i+1000), secret}
			if _, e := tx.Exec(`INSERT INTO rss_grants(grant_id,podcast_id,salt,verifier,created_at,credential_type) VALUES(?,?,?,?,?,?)`, c.id, fmt.Sprintf("%032x", i), salt, c.verifier(salt), time.Now().UTC().Format(time.RFC3339Nano), c.kind); e != nil {
				return e
			}
		}
		return nil
	}))
	catMust(t, r.catalogue.fullIntegrity(ctx))
	g := newRSSNativeTLS(t, r)
	manage := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	start := time.Now()
	for range 7 {
		issueURLGrant(t, g, testPodcastID, "")
	}
	t.Logf("seven authenticated grant issues with >128 existing grants: %s", time.Since(start))
	code, _, _ := g.exchange(t, "POST", manage, rssTestCredential{}, nil, url.Values{"action": {"create"}, "credential_type": {"url"}})
	if code != 409 {
		t.Fatal("per-archive grant limit", code)
	}
	catalogueCount(t, r.catalogue, "rss_grants", 138)
}

// A deterministic response-writer gate proves the admission boundary, without
// relying on TCP buffer sizes or an arbitrary race sleep. The normal TLS
// endpoint admits management changes while the already pinned file streams.
func TestRSSURLRotationAdmission(t *testing.T) {
	ctx := context.Background()
	r, _, media, id, _ := deletionFixture(t)
	g := newRSSNativeTLS(t, r)
	manage := "/podcasts/" + publicID(id) + "/distribution"
	g.action(t, "/distribution", "enable", "", 303)
	g.action(t, manage, "enable", "", 303)
	cred := issueURLGrant(t, g, id, "")
	var episode, folder, name string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT e.episode_id,p.folder_name,c.exact_name FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id JOIN path_claims c ON c.episode_id=e.episode_id WHERE e.podcast_id=? LIMIT 1`, id).Scan(&episode, &folder, &name)
	}))
	original, e := os.ReadFile(filepath.Join(media, folder, name))
	catMust(t, e)
	for _, action := range []string{"rotate", "revoke"} {
		t.Run(action, func(t *testing.T) {
			path := rssURLPath(cred, id, "/media/"+episode)
			release, finished := make(chan struct{}), make(chan struct{})
			w := &blockedArchiveWriter{httptest.NewRecorder(), make(chan struct{}), release}
			go func() {
				defer close(finished)
				g.server.Config.Handler.ServeHTTP(w, httptest.NewRequest("GET", g.server.URL+path, nil))
			}()
			defer func() { close(release); <-finished }()
			select {
			case <-w.entered:
			case <-finished:
				t.Fatal("transfer was not admitted")
			case <-time.After(30 * time.Second):
				t.Fatal("transfer admission deadline")
			}
			if action == "rotate" {
				cred = issueURLGrant(t, g, id, cred.id)
			} else {
				g.action(t, manage, "revoke", cred.id, 303)
			}
			code, _, _ := fetchURLResource(t, g, path, nil)
			if code != 401 {
				t.Fatal("old credential admitted after change", code)
			}
			if action == "rotate" {
				code, _, data := fetchURLResource(t, g, rssURLPath(cred, id, "/media/"+episode), nil)
				if code != 200 || !bytes.Equal(data, original) {
					t.Fatal("new grant not admitted", code)
				}
			}
			// Validate the previously admitted stream only after releasing it.
			t.Cleanup(func() {
				if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), original) {
					t.Fatal("admitted transfer changed")
				}
			})
		})
	}
}
