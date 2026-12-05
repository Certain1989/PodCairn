package podcairn

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWriterLockAndRoot(t *testing.T) {
	if dir := os.Getenv("PODCAIRN_LOCK_TEST_ROOT"); dir != "" {
		r, err := acquireLegacyRoot(dir, false, os.Getenv("PODCAIRN_LOCK_TEST_ID"))
		if err != nil {
			if errors.Is(err, errWriterBusy) {
				os.Exit(42)
			}
			os.Exit(43)
		}
		r.Close()
		os.Exit(0)
	}
	dir := t.TempDir()
	if _, err := provisionLegacyRoot(dir, false); err == nil {
		t.Fatal("unprovisioned root accepted")
	}
	if err := os.Mkdir(filepath.Join(dir, podcastsDir), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := provisionLegacyRoot(dir, true); err == nil {
		t.Fatal("unmounted root accepted")
	}
	binding, err := provisionLegacyRoot(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	r, err := acquireLegacyRoot(dir, false, binding)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestWriterLockAndRoot$")
	cmd.Env = append(os.Environ(), "PODCAIRN_LOCK_TEST_ROOT="+dir, "PODCAIRN_LOCK_TEST_ID="+binding)
	e := cmd.Run()
	var exit *exec.ExitError
	if !errors.As(e, &exit) || exit.ExitCode() != 42 {
		t.Fatalf("second process lock result %v", e)
	}
	if err := CheckDataDirWritable(r.anchor()); err != nil {
		t.Fatal(err)
	}
	before := fileIdentity(t, filepath.Join(dir, legacyLockName))
	r.Close()
	r2, err := acquireLegacyRoot(dir, false, binding)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	if after := fileIdentity(t, filepath.Join(dir, legacyLockName)); after != before {
		t.Fatal("lock recreated")
	}
}
func TestArchivePathAliases(t *testing.T) {
	dir := t.TempDir()
	other := t.TempDir()
	if err := os.Symlink(other, filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadIndex(filepath.Join(dir, "alias")); err == nil {
		t.Fatal("symlink followed")
	}
	if err := SaveIndex(dir, &EpisodeIndex{}); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(dir, indexFilename), filepath.Join(dir, "alias.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadIndex(dir); err == nil {
		t.Fatal("hardlink metadata accepted")
	}
	if err := SaveIndex(dir, &EpisodeIndex{}); err == nil {
		t.Fatal("hardlink overwritten")
	}
}
func TestForeignOccupantsNeverAdopted(t *testing.T) {
	for _, kind := range []string{"directory", "symlink", "case-alias", "extension-alias"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			ep := EpisodeEntry{GUID: "id", Title: "Synthetic title", EnclosureURL: "https://example.invalid/episode.mp3"}
			name := EpisodeFilename(&ep)
			path := filepath.Join(dir, name)
			switch kind {
			case "directory":
				os.Mkdir(path, 0700)
			case "symlink":
				os.Symlink("missing-target", path)
			case "case-alias":
				path = filepath.Join(dir, strings.ToUpper(name))
				os.WriteFile(path, []byte("foreign"), 0600)
			case "extension-alias":
				path = strings.TrimSuffix(path, ".mp3") + ".m4a"
				os.WriteFile(path, []byte("foreign"), 0600)
			}
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Error("network contacted for occupied path")
				return nil, errors.New("unexpected")
			})}
			if err := downloadScratchEpisode(client, dir, &ep, nil); !errors.Is(err, errOccupied) || ep.Filename != "" {
				t.Fatalf("foreign occupant: %v", err)
			}
			if _, err := os.Lstat(path); err != nil {
				t.Fatal("foreign occupant removed")
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestCheckedDNSRejectsMixedAndPrivate(t *testing.T) {
	for _, bad := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254", "100.64.0.1", "192.0.2.1", "::ffff:127.0.0.1", "fc00::1", "fe80::1", "2001:db8::1", "2002::1", "64:ff9b::a00:1", "224.0.0.1", "3fff::1"} {
		t.Run(bad, func(t *testing.T) {
			dial := checkedDial(func(context.Context, string, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr(bad)}, nil
			}, func(context.Context, string, string) (net.Conn, error) {
				t.Error("forbidden DNS answer reached dial")
				return nil, io.EOF
			})
			if _, err := dial(context.Background(), "tcp", "example.invalid:443"); !errors.Is(err, errOutboundPolicy) {
				t.Fatalf("got %v", err)
			}
		})
	}
}
func TestCheckedDNSDialsVettedLiteralOnce(t *testing.T) {
	calls := 0
	dial := checkedDial(func(_ context.Context, network, host string) ([]netip.Addr, error) {
		calls++
		if host != "example.invalid." {
			t.Fatal("nonabsolute lookup")
		}
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}, func(_ context.Context, network, addr string) (net.Conn, error) {
		if addr != "8.8.8.8:443" {
			t.Fatal("dial not literal")
		}
		return nil, io.EOF
	})
	_, _ = dial(context.Background(), "tcp", "example.invalid:443")
	if calls != 1 {
		t.Fatal("DNS resolved more than once")
	}
}
func TestRedirectAndTransportPolicy(t *testing.T) {
	for _, raw := range []string{"http://example.invalid/", "https://127.0.0.1/", "https://[::1]/", "https://user:secret@example.invalid/", "https://example.invalid:444/", "https://example.invalid/#x", "https://localhost/"} {
		u, _ := url.Parse(raw)
		if validateLocator(u) == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	req, _ := http.NewRequest("GET", "https://other.invalid/episode", nil)
	for _, name := range []string{"Authorization", "Cookie", "Referer", "Proxy-Authorization", "If-None-Match", "If-Modified-Since"} {
		req.Header.Set(name, "synthetic-secret")
	}
	if err := checkedRedirect(req, []*http.Request{req}); err != nil || len(req.Header) != 0 {
		t.Fatal("redirect carries private headers")
	}
	if checkedRedirect(req, make([]*http.Request, 6)) == nil {
		t.Fatal("redirect limit bypass")
	}
	c := newCheckedClient(context.Background())
	tr := c.http.Transport.(*http.Transport)
	if tr.Proxy != nil || !tr.DisableCompression || tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("unsafe default transport")
	}
}
func TestBoundedParsers(t *testing.T) {
	valid := `<rss><channel><title>Synthetic</title></channel></rss>`
	for _, input := range []string{valid + `<other/>`, `<!DOCTYPE rss [<!ENTITY x "x">]>` + valid, `<rss><channel><title>broken</channel></rss>`, "<rss>" + strings.Repeat("<x>", 64) + strings.Repeat("</x>", 64) + "</rss>", "<rss><channel><title>" + strings.Repeat("x", maxXMLField+1) + "</title></channel></rss>", "<rss><channel>" + strings.Repeat("<item/>", maxFeedItems+1) + "</channel></rss>"} {
		if _, err := ParseFeed([]byte(input)); err == nil {
			t.Fatal("malformed or excessive XML accepted")
		}
	}
	if _, err := ParseFeed([]byte(valid)); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseOPML(strings.NewReader("<opml><body>" + strings.Repeat(`<outline xmlUrl="https://example.invalid/f"/>`, 201) + "</body></opml>")); err == nil {
		t.Fatal("OPML feed count exceeded")
	}
	if _, err := readBounded(strings.NewReader("1234"), 4); err != nil {
		t.Fatal(err)
	}
	if _, err := readBounded(strings.NewReader("12345"), 4); !errors.Is(err, errBodyLimit) {
		t.Fatal("cap+1 accepted")
	}
}
func TestGzipValidPrefixOverCap(t *testing.T) {
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	io.WriteString(z, "<rss><channel/></rss>")
	io.CopyN(z, strings.NewReader(strings.Repeat(" ", maxFeedSize+1)), maxFeedSize+1)
	z.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Write(b.Bytes())
	}))
	defer srv.Close()
	if _, err := FetchFeed(srv.Client(), srv.URL); !errors.Is(err, errBodyLimit) {
		t.Fatalf("oversized decoded feed: %v", err)
	}
}
func TestLegacyMissingIndexAndUnsolicited304(t *testing.T) {
	_, dir := testApp(t)
	seedPodcast(t, dir, "test")
	pd := PodcastDir(dir, "test")
	m, _ := LoadMeta(pd)
	m.ETag = `"legacy"`
	SaveMeta(pd, m)
	calls := 0
	c := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Header.Get("If-None-Match") != "" {
			t.Fatal("legacy validator reused")
		}
		return &http.Response{StatusCode: 304, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	if _, err := RefreshPodcast(c, dir, "test"); err == nil {
		t.Fatal("unsolicited 304 accepted")
	}
	os.Remove(filepath.Join(pd, indexFilename))
	if _, err := RefreshPodcast(c, dir, "test"); err == nil || calls != 1 {
		t.Fatal("missing index caused upstream reconstruction")
	}
	if _, err := os.Stat(filepath.Join(pd, indexFilename)); !os.IsNotExist(err) {
		t.Fatal("index recreated")
	}
}

// A rejected response cannot manufacture a successful scheduler heartbeat.
// Exercise the real scoped validator and native catalogue path after rotation.
func TestNativeUnsolicited304Heartbeat(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	id, e := createCatalogueSubscription(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, []byte(`<rss><channel><title>Synthetic</title><item><guid>synthetic-first</guid><title>Recording</title><enclosure url="https://example.invalid/audio" type="audio/mpeg"/></item></channel></rss>`), "application/rss+xml"), nil
	}), "https://example.invalid/feed")
	catMust(t, e)
	catMust(t, rotateCatalogueSource(ctx, r.catalogue, id, "https://example.invalid/rotated"))
	calls := 0
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Header.Get("If-None-Match") != "" || req.Header.Get("If-Modified-Since") != "" {
			t.Fatal("stale validator reused")
		}
		return &http.Response{StatusCode: 304, Request: req, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	app := &App{Roots: r, DataDir: anchorDir(r.media), Client: client, Heartbeat: NewPollHeartbeat()}
	app.scheduler = newScheduler(ctx, app)
	if app.scheduler.refreshArchive(id, newPassBudget(media), nil) || !app.Heartbeat.Failed(id) || calls != 1 {
		t.Fatal("failed refresh reported successful")
	}
	if _, ok := app.Heartbeat.LastPolled(id); ok {
		t.Fatal("unsolicited 304 created successful heartbeat")
	}
	catalogueCount(t, r.catalogue, "episodes", 1)
	catalogueCount(t, r.catalogue, "accepted_items", 0)
	catalogueCount(t, r.catalogue, "path_claims", 0)
}
func TestStalePreparedEpisodeCannotPublish(t *testing.T) {
	app, dir := testApp(t)
	seedPodcast(t, dir, "test")
	pd := PodcastDir(dir, "test")
	g := uint64(0)
	content, err := os.ReadFile("testdata/episode.mp3")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Write(content)
	}))
	defer srv.Close()
	ep := EpisodeEntry{GUID: "id", Title: "Fresh", EnclosureURL: srv.URL + "/ep.mp3", ConfirmedGeneration: &g}
	SaveIndex(pd, &EpisodeIndex{Episodes: []EpisodeEntry{ep}})
	m, _ := LoadMeta(pd)
	p, err := prepareEpisode(context.Background(), srv.Client(), pd, &ep, m)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	updated := *m
	updated.Generation++
	updated.SourceGeneration++
	updated.FeedURL = "https://rotated.invalid/feed"
	SaveMeta(pd, &updated)
	if err := commitPrepared(context.Background(), app.DataDir, "test", m, &ep, p); err == nil {
		t.Fatal("stale generation committed")
	}
	if _, err := os.Stat(filepath.Join(pd, p.filename)); !os.IsNotExist(err) {
		t.Fatal("stale bytes published")
	}
	_, pending, err := pendingSnapshot(dir, "test")
	if err != nil || pending != nil {
		t.Fatal("stale locator eligible after reload")
	}
}
func TestParallelResourceReservations(t *testing.T) {
	b := &passBudget{space: func() (int64, int64, error) { return 16 << 30, 32 << 30, nil }}
	release, err := b.reserveDisk(6 << 30)
	if err != nil {
		t.Fatal(err)
	}
	other, err := b.reserveDisk(6 << 30)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.reserveDisk(3 << 30); err == nil {
		t.Fatal("disk overreserved")
	}
	release()
	other()
	r, err := b.reserveTransfer(maxPassBytes - 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.reserveTransfer(2); err == nil {
		t.Fatal("wire overreserved")
	}
	r(1)
	r2, err := b.reserveTransfer(maxPassBytes - 1)
	if err != nil {
		t.Fatal(err)
	}
	r2(0)
	for i := 0; i < maxPassAttempts; i++ {
		if !b.attempt() {
			t.Fatal("attempt rejected early")
		}
	}
	if b.attempt() {
		t.Fatal("attempt limit bypass")
	}
}
func TestAuthBoundedBurst(t *testing.T) {
	app, _ := nativeManagementApp(t, nativeManagementFeed)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	for i := 0; i < 20; i++ {
		if w := request(h, protectedRequest("GET", "/healthz", nil)); w.Code != 200 {
			t.Fatalf("legitimate request %d failed: %d", i, w.Code)
		}
	}
	// Model a burst with no refill between attempts. Actual Argon2 work
	// can take several seconds under -race or CPU contention; elapsed
	// wall time must not turn a burst assertion into a refill test.
	for i := 0; i < 7; i++ {
		g.mu.Lock()
		future := time.Now().Add(time.Hour)
		g.hashes.last = future
		g.clients[netip.MustParseAddr("192.0.2.1")].hashes.last = future
		g.mu.Unlock()
		r := protectedRequest("GET", "/healthz", nil)
		r.SetBasicAuth("test", fmt.Sprintf("synthetic-wrong-%d", i))
		w := request(h, r)
		if i < 5 && w.Code != 401 {
			t.Fatalf("wrong auth %d: %d", i, w.Code)
		}
		if i >= 5 && w.Code != 429 {
			t.Fatalf("hash attempt cap not enforced: %d", w.Code)
		}
	}
	// Independently check the real bucket's refill at an explicit clock.
	var bucket tokenBucket
	now := time.Now()
	for range 6 {
		if !bucket.take(now, 6, 0.5) {
			t.Fatal("burst capacity rejected")
		}
	}
	if bucket.take(now, 6, 0.5) || !bucket.take(now.Add(2*time.Second), 6, 0.5) || bucket.take(now.Add(2*time.Second), 6, 0.5) {
		t.Fatal("incorrect bucket refill")
	}
	if len(g.clients) > maxAuthClients {
		t.Fatal("unbounded client map")
	}
}
func TestQuietLegacyBytesPreserved(t *testing.T) {
	data, err := os.ReadFile("testdata/feed_simple.xml")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != "" {
			t.Error("unexpected validator")
		}
		w.Write(data)
	}))
	defer srv.Close()
	_, root := testApp(t)
	seedPodcast(t, root, "test")
	pd := PodcastDir(root, "test")
	m, _ := LoadMeta(pd)
	m.FeedURL = srv.URL
	SaveMeta(pd, m)
	SaveIndex(pd, &EpisodeIndex{})
	if _, err := RefreshPodcast(srv.Client(), root, "test"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(pd, metaFilename)
	raw, _ := os.ReadFile(path)
	raw = append([]byte("\n"), raw...)
	os.WriteFile(path, raw, 0600)
	before := fileIdentity(t, path)
	if _, err := RefreshPodcast(srv.Client(), root, "test"); err != nil {
		t.Fatal(err)
	}
	after := fileIdentity(t, path)
	if before != after {
		t.Fatal("quiet legacy metadata rewritten")
	}
}

// The dial seam connects only to a loopback fixture, but presents the vetted
// literal peer to the production policy. The real TLS handshake must still
// validate the logical hostname rather than the dialed IP.
type fixturePeer struct {
	net.Conn
	peer *net.TCPAddr
}

func (c fixturePeer) RemoteAddr() net.Addr { return c.peer }
func TestCheckedTransportTLSAndRedirect(t *testing.T) {
	var seen atomic.Value
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.Host)
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "https://example.com/final", 302)
		case "/down":
			http.Redirect(w, r, "http://example.com/final", 302)
		case "/private":
			http.Redirect(w, r, "https://127.0.0.1/final", 302)
		case "/loop":
			http.Redirect(w, r, "/loop", 302)
		default:
			if r.Header.Get("Referer") != "" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
				t.Error("credential header sent")
			}
			io.WriteString(w, "<rss><channel/></rss>")
		}
	}))
	defer srv.Close()
	client := newCheckedClient(context.Background())
	tr := client.http.Transport.(*http.Transport)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	tr.TLSClientConfig.RootCAs = roots
	tr.DialContext = checkedDial(func(_ context.Context, _, _ string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}, func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "8.8.8.8:443" {
			t.Error("unvetted dial")
		}
		d := net.Dialer{}
		c, err := d.DialContext(ctx, network, srv.Listener.Addr().String())
		if err != nil {
			return nil, err
		}
		return fixturePeer{c, &net.TCPAddr{IP: net.ParseIP("8.8.8.8"), Port: 443}}, nil
	})
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	req, _ := http.NewRequest("GET", "https://example.com/redirect?token=synthetic-secret", nil)
	req.Header.Set("Authorization", "synthetic-secret")
	req.Header.Set("Cookie", "synthetic-secret")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("TLS/redirect: %v", err)
	}
	data, err := readBounded(resp.Body, maxFeedSize)
	resp.Body.Close()
	if err != nil || !bytes.Contains(data, []byte("<rss>")) || seen.Load() != "example.com" {
		t.Fatal("logical origin not preserved")
	}
	for _, u := range []string{"https://example.com/down", "https://example.com/private", "https://example.com/loop", "https://mismatch.invalid/final"} {
		if _, err := FetchFeed(client, u); err == nil {
			t.Fatal("unsafe redirect or TLS mismatch accepted")
		}
	}
}
func TestCoverBoundsAndNoMetadataPropagation(t *testing.T) {
	if _, err := safeCover([]byte("<html>synthetic-secret</html>")); err == nil {
		t.Fatal("HTML cover accepted")
	}
	var b bytes.Buffer
	img := image.NewGray(image.Rect(0, 0, 4097, 1))
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	if _, err := safeCover(b.Bytes()); err == nil {
		t.Fatal("oversized dimensions accepted")
	}
	b.Reset()
	png.Encode(&b, image.NewGray(image.Rect(0, 0, 8, 8)))
	if data, err := safeCover(b.Bytes()); err != nil || len(data) == 0 {
		t.Fatal("valid cover rejected")
	}
}
func TestTruncatedAndUnqualifiedMediaNeverPublished(t *testing.T) {
	for _, kind := range []string{"truncated", "invalid-tag", "m4a"} {
		t.Run(kind, func(t *testing.T) {
			payload := []byte("not qualified audio")
			ctype := "audio/mpeg"
			if kind == "invalid-tag" {
				payload = []byte("ID3\x04\x00\x00\x7f\x7f\x7f\x7fnot audio")
			}
			if kind == "m4a" {
				ctype = "audio/mp4"
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", ctype)
				if kind == "truncated" {
					w.Header().Set("Content-Length", "1000")
				}
				w.Write(payload)
			}))
			defer srv.Close()
			dir := t.TempDir()
			ep := EpisodeEntry{GUID: "id", Title: "Synthetic", EnclosureURL: srv.URL + "/media"}
			if err := downloadScratchEpisode(srv.Client(), dir, &ep, nil); err == nil || ep.Filename != "" {
				t.Fatal("invalid media falsely published")
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 0 {
				t.Fatal("unexpected final/staging bytes")
			}
		})
	}
}
func TestExplicitNewSubscriptionNeverAdopts(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	foreign := filepath.Join(media, "synthetic")
	catMust(t, os.Mkdir(foreign, 0750))
	path := filepath.Join(foreign, "foreign.mp3")
	catMust(t, os.WriteFile(path, []byte("preserve"), 0600))
	before, e := os.Stat(path)
	catMust(t, e)
	id, e := createCatalogueSubscription(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, []byte(`<rss><channel><title>Synthetic</title></channel></rss>`), "application/rss+xml"), nil
	}), "https://example.invalid/feed")
	catMust(t, e)
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	catMust(t, e)
	if folder == "synthetic" {
		t.Fatal("foreign directory adopted")
	}
	entries, e := os.ReadDir(filepath.Join(media, folder))
	catMust(t, e)
	if len(entries) != 0 {
		t.Fatal("new directory not empty")
	}
	entries, e = os.ReadDir(foreign)
	catMust(t, e)
	if len(entries) != 1 || entries[0].Name() != "foreign.mp3" {
		t.Fatal("foreign directory changed")
	}
	repairBytes(t, path, []byte("preserve"))
	after, e := os.Stat(path)
	catMust(t, e)
	if !os.SameFile(before, after) {
		t.Fatal("foreign file replaced")
	}
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		var reason string
		var owner sql.NullString
		if e := c.QueryRowContext(ctx, `SELECT reason,podcast_id FROM folder_claims WHERE exact_name='synthetic'`).Scan(&reason, &owner); e != nil {
			return e
		}
		if reason != "unknown" || owner.Valid {
			t.Fatal("foreign name acquired an owner")
		}
		return nil
	}))
	catalogueCount(t, r.catalogue, "podcasts", 1)
	catalogueCount(t, r.catalogue, "path_claims", 0)
}
func TestArchiveIndexFailureLeavesUnclaimedFinal(t *testing.T) {
	_, root := testApp(t)
	seedPodcast(t, root, "test")
	dir := PodcastDir(root, "test")
	gen := uint64(0)
	payload, err := os.ReadFile("testdata/episode.mp3")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Write(payload)
	}))
	defer srv.Close()
	ep := EpisodeEntry{GUID: "id", Title: "Synthetic", EnclosureURL: srv.URL + "/audio", ConfirmedGeneration: &gen}
	SaveIndex(dir, &EpisodeIndex{Episodes: []EpisodeEntry{ep}})
	m, _ := LoadMeta(dir)
	p, err := prepareEpisode(context.Background(), srv.Client(), dir, &ep, m)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	if err := p.stage.publish("final.mp3", p.filename); err != nil {
		t.Fatal(err)
	}
	if err := p.close(); err != nil {
		t.Fatal(err)
	} // simulate process interruption after final link but before index commit
	idx, err := LoadIndex(dir)
	if err != nil || idx.Episodes[0].Filename != "" {
		t.Fatal("uncommitted publication claimed")
	}
	if _, err := prepareEpisode(context.Background(), srv.Client(), dir, &ep, m); !errors.Is(err, errOccupied) {
		t.Fatal("orphan not held")
	}
	if _, err := os.Stat(filepath.Join(dir, p.filename)); err != nil {
		t.Fatal("orphan removed")
	}
}
