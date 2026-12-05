package podcairn

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A populated archive acquired over checked HTTPS retains its original
// bytes and local resource identities through every supported restore. The
// range-only rule intentionally covers several hosts, but restored trust and
// consumer credentials require separate review. Only synthetic DNS and peer
// mapping are substituted; the TLS verifier and HTTP exchanges are real.
func TestTrustedNetworkPopulatedRestore(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	cfg := remapConfig(config, media, "shared")
	catMust(t, writeArchiveConfig(r, cfg, true))
	const source = "https://publisher.example:8443/feed?token=synthetic-source-marker"
	const feed = `<rss xmlns:i="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:p="https://podcastindex.org/namespace/1.0"><channel><title>Recording</title><image><url>https://assets.example:8443/rss.png</url><title>Recording</title></image><i:image href="https://assets.example:8443/show.png"/><item><guid>episode-one</guid><title>Episode one</title><pubDate>Mon, 05 Jan 2026 10:00:00 GMT</pubDate><enclosure url="https://media.example:8443/audio.mp3" type="audio/mpeg"/><i:image href="https://assets.example:8443/episode.png"/><p:chapters url="https://assets.example:8443/chapters.json" type="application/json+chapters"/><p:transcript url="https://assets.example:8443/captions.vtt" type="text/vtt"/></item></channel></rss>`
	chapters := []byte(`{"version":"1.2.0","chapters":[{"startTime":0,"title":"Introduction","img":"https://assets.example:8443/chapter.png"}]}`)
	captions := readSemanticFixture(t, "rss-semantics/transcript.vtt")
	audio := readSemanticFixture(t, "media/plain.mp3")
	type resource struct {
		typ  string
		body []byte
	}
	resources := map[string]resource{
		"publisher.example:8443/feed":       {"application/rss+xml", []byte(feed)},
		"media.example:8443/audio.mp3":      {"audio/mpeg", audio},
		"assets.example:8443/chapters.json": {"application/json+chapters", chapters},
		"assets.example:8443/captions.vtt":  {"text/vtt", captions},
	}
	projections := map[string][]byte{}
	for i, name := range []string{"rss.png", "show.png", "episode.png", "chapter.png"} {
		im := image.NewRGBA(image.Rect(0, 0, 16, 16))
		for y := 0; y < 16; y++ {
			for x := 0; x < 16; x++ {
				im.Set(x, y, color.RGBA{R: uint8(50 + i*55), G: 20, B: 100, A: 255})
			}
		}
		var b bytes.Buffer
		catMust(t, png.Encode(&b, im))
		resources["assets.example:8443/"+name] = resource{"image/png", b.Bytes()}
		projection, e := safeCover(b.Bytes())
		catMust(t, e)
		projections[name] = projection
	}
	cert, roots := trustedNetworkTLS(t)
	var requests atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		v, ok := resources[req.Host+req.URL.Path]
		if !ok || req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" {
			t.Error("unexpected synthetic publisher request")
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", v.typ)
		w.Write(v.body)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	defer srv.Close()
	clientFor := func(c *catalogue) *checkedClient {
		client := newCatalogueCheckedClient(ctx, c)
		tr := client.http.Transport.(*http.Transport)
		tr.TLSClientConfig.RootCAs = roots
		tr.DialContext = checkedPolicyDial(func(_ context.Context, _, host string) ([]netip.Addr, error) {
			switch host {
			case "publisher.example.", "media.example.", "assets.example.":
				return []netip.Addr{netip.MustParseAddr("10.0.0.1")}, nil
			default:
				return []netip.Addr{netip.MustParseAddr("10.0.0.2")}, nil
			}
		}, func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != "10.0.0.1:8443" {
				t.Error("unchecked peer selected")
				return nil, errOutboundPolicy
			}
			conn, e := (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
			if e != nil {
				return nil, e
			}
			return fixturePeer{conn, &net.TCPAddr{IP: net.ParseIP("10.0.0.1"), Port: 8443}}, nil
		}, func(ctx context.Context) (trustedNetworkPolicy, error) { return loadTrustedNetworkPolicy(ctx, c) })
		return client
	}
	p, e := loadTrustedNetworkPolicy(ctx, r.catalogue)
	catMust(t, e)
	catMust(t, changeTrustedNetworkRule(ctx, r.catalogue, p.revision(), "add", trustedNetworkRule{CIDR: "10.0.0.1", Ports: "8443", Enabled: true}))
	p, e = loadTrustedNetworkPolicy(ctx, r.catalogue)
	catMust(t, e)
	client := clientFor(r.catalogue)
	id, e := createCatalogueSubscription(ctx, r, client, source)
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	_, e = acquireCatalogueCover(ctx, r, client, id, newPassBudget(media))
	catMust(t, e)
	for i := 0; ; i++ {
		if i == 16 {
			t.Fatal("companion queue did not converge")
		}
		done, e := acquireCompanion(ctx, r, client, id, newPassBudget(media))
		catMust(t, e)
		if done {
			break
		}
	}
	v, e := loadVerificationTarget(ctx, r.catalogue, id, j.id)
	catMust(t, e)
	var originalIDs map[string]string
	checkOriginals := func(t *testing.T, rr *archiveRoots, mediaDir string) {
		t.Helper()
		target, e := loadVerificationTarget(ctx, rr.catalogue, id, j.id)
		catMust(t, e)
		if target.folder != v.folder || target.name != v.name || target.hash != v.hash {
			t.Fatal("restored media identity changed")
		}
		assertUpgradeBytes(t, filepath.Join(mediaDir, v.folder, v.name), audio)
		ids := map[string]string{}
		catMust(t, rr.catalogue.read(ctx, func(q *sql.Conn) error {
			rows, e := q.QueryContext(ctx, `SELECT asset_id,locator,storage_kind,sha256,body FROM companion_assets WHERE podcast_id=? AND state='retained'`, id)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var asset, locator, storage, digest string
				var body []byte
				if e = rows.Scan(&asset, &locator, &storage, &digest, &body); e != nil {
					return e
				}
				if storage == "file" {
					body, e = os.ReadFile(filepath.Join(anchorDir(rr.private), protectedFolder(id), companionFilename(asset)))
					if e != nil {
						return e
					}
				}
				key, ok := strings.CutPrefix(locator, "https://")
				if catalogueDigest(body) != digest {
					return fmt.Errorf("retained companion digest changed")
				}
				if expected, exists := resources[key]; ok && exists {
					if !bytes.Equal(body, expected.body) {
						return fmt.Errorf("retained publisher companion bytes changed")
					}
					ids[key] = asset
				}
			}
			return rows.Err()
		}))
		if len(ids) != 6 {
			t.Fatalf("retained original roles=%d, want 6", len(ids))
		}
		if originalIDs == nil {
			originalIDs = ids
		} else if !reflect.DeepEqual(originalIDs, ids) {
			t.Fatal("restored companion identities changed")
		}
		catMust(t, rr.catalogue.fullIntegrity(ctx))
	}
	checkOriginals(t, r, media)
	manage := "/podcasts/" + publicID(id) + "/distribution"
	var baseline []byte
	var paths map[string]string
	checkRSS := func(t *testing.T, g *rssTestGateway, cred rssTestCredential) {
		t.Helper()
		count := requests.Load()
		code, _, body := g.exchange(t, "GET", "/archive/"+id+"/feed.xml", cred, nil, nil)
		if code != 200 || bytes.Contains(body, []byte(".example")) || bytes.Contains(body, []byte("synthetic-source-marker")) {
			t.Fatal("local feed unavailable or private context disclosed", code)
		}
		normal := bytes.ReplaceAll(body, []byte(g.server.URL), []byte("ARCHIVE"))
		if baseline == nil {
			baseline = normal
		} else if !bytes.Equal(baseline, normal) {
			t.Fatal("restored feed projection changed")
		}
		var doc semanticFixtureDoc
		catMust(t, xml.Unmarshal(body, &doc))
		if len(doc.Channel.Items) != 1 {
			t.Fatal("missing archived episode")
		}
		item := doc.Channel.Items[0]
		if len(item.Chapters) != 1 || len(item.Transcripts) != 1 {
			t.Fatal("missing retained document role")
		}
		seen := map[string]string{}
		fetch := func(role, link string, want []byte) []byte {
			t.Helper()
			path, ok := strings.CutPrefix(link, g.server.URL)
			if !ok || !strings.HasPrefix(path, "/archive/"+id+"/") {
				t.Fatal("nonlocal resource", role)
			}
			for _, prior := range seen {
				if prior == path {
					t.Fatal("resource roles collapsed")
				}
			}
			seen[role] = path
			code, _, b := g.exchange(t, "GET", path, cred, nil, nil)
			if code != 200 || len(b) == 0 || want != nil && !bytes.Equal(b, want) {
				t.Fatal("resource changed", role, code)
			}
			if code, _, _ := g.exchange(t, "GET", path, rssTestCredential{}, nil, nil); code != 401 {
				t.Fatal("unauthenticated resource admitted", role)
			}
			return b
		}
		fetch("rss", doc.Channel.RSSImage.URL, projections["rss.png"])
		fetch("show", doc.Channel.Artwork.Href, projections["show.png"])
		fetch("episode", item.Artwork.Href, projections["episode.png"])
		fetch("audio", item.Enclosure.URL, audio)
		fetch("transcript", item.Transcripts[0].URL, captions)
		var ch struct {
			Chapters []struct {
				Title string `json:"title"`
				Image string `json:"img"`
			} `json:"chapters"`
		}
		catMust(t, json.Unmarshal(fetch("chapters", item.Chapters[0].URL, nil), &ch))
		if len(ch.Chapters) != 1 || ch.Chapters[0].Title != "Introduction" {
			t.Fatal("chapter association changed")
		}
		fetch("chapter image", ch.Chapters[0].Image, projections["chapter.png"])
		if paths == nil {
			paths = seen
		} else if !reflect.DeepEqual(paths, seen) {
			t.Fatal("restored local resource paths changed")
		}
		if requests.Load() != count {
			t.Fatal("local delivery contacted publisher")
		}
	}
	gateway := func(t *testing.T, rr *archiveRoots) (*rssTestGateway, rssTestCredential) {
		t.Helper()
		g := newRSSNativeTLS(t, rr)
		g.action(t, "/distribution", "enable", "", 303)
		g.action(t, manage, "enable", "", 303)
		return g, g.action(t, manage, "create", "", 200)
	}
	g, old := gateway(t, r)
	checkRSS(t, g, old)
	g.server.Close()
	g.delivery.stopAndWait()
	snapshot := snapshotRecoveryCopy(t, r)
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "bundle"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	assertVisibleOwnedTree(t, backup)
	checkRestore := func(t *testing.T, dst Config, rr *archiveRoots) {
		t.Helper()
		defer rr.Close()
		checkOriginals(t, rr, dst.MediaDir)
		q, e := loadTrustedNetworkPolicy(ctx, rr.catalogue)
		catMust(t, e)
		if !q.ReviewRequired || !reflect.DeepEqual(q.Rules, p.Rules) {
			t.Fatal("restored trust not sealed")
		}
		g, cred := gateway(t, rr)
		defer func() { g.server.Close(); g.delivery.stopAndWait() }()
		if code, _, _ := g.exchange(t, "GET", "/archive/"+id+"/feed.xml", old, nil, nil); code != 401 {
			t.Fatal("restored grant unexpectedly active")
		}
		checkRSS(t, g, cred)
		_, e = setCataloguePause(ctx, rr, id, false, nil)
		catMust(t, e)
		client := clientFor(rr.catalogue)
		count := requests.Load()
		app := &App{Roots: rr, DataDir: dst.MediaDir, Client: client, Heartbeat: NewPollHeartbeat()}
		s := newScheduler(ctx, app)
		now := time.Now()
		s.retryClock = func() time.Time { return now }
		if s.refreshArchive(id, newPassBudget(dst.MediaDir), nil) || requests.Load() != count {
			t.Fatal("restored network trust admitted before review")
		}
		state, _, e := nativeRetryPair(ctx, rr.catalogue, id, "feed", now)
		catMust(t, e)
		if state.failures != 1 || !state.next.After(now) {
			t.Fatal("policy failure lacked bounded native retry")
		}
		catMust(t, reviewTrustedNetworkPolicy(ctx, rr.catalogue, q.revision()))
		if s.refreshArchive(id, newPassBudget(dst.MediaDir), nil) || requests.Load() != count {
			t.Fatal("rule review bypassed ordinary retry deadline")
		}
		now = state.next.Add(time.Millisecond)
		if !s.refreshArchive(id, newPassBudget(dst.MediaDir), nil) || requests.Load() != count+1 {
			t.Fatal("native retry did not recover after review")
		}
		state, _, e = nativeRetryPair(ctx, rr.catalogue, id, "feed", now)
		catMust(t, e)
		if state.failures != 0 {
			t.Fatal("successful retry left stale error")
		}
		checkOriginals(t, rr, dst.MediaDir)
		checkRSS(t, g, cred)
		assertVisibleOwnedTree(t, dst.ConfigDir)
		assertVisibleOwnedTree(t, dst.MediaDir)
	}
	for _, logical := range []bool{false, true} {
		t.Run(fmt.Sprintf("logical=%t", logical), func(t *testing.T) {
			dst := emptyRestoreTargets(t, cfg)
			catMust(t, restoreArchiveMode(ctx, dst, backup, false, logical))
			rr, e := acquireArchiveRoots(ctx, dst.ConfigDir, dst.MediaDir, false)
			catMust(t, e)
			checkRestore(t, dst, rr)
		})
	}
	t.Run("catalogue-only", func(t *testing.T) {
		rr, e := acquireArchiveRoots(ctx, config, media, false)
		catMust(t, e)
		snapshotRemoveSyntheticDB(t, rr, cfg)
		catMust(t, restoreCatalogueSnapshot(ctx, cfg, snapshot, false, nil))
		rr, e = acquireArchiveRoots(ctx, config, media, false)
		catMust(t, e)
		checkRestore(t, cfg, rr)
	})
}
