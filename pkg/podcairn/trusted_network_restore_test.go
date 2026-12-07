package podcairn

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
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
	ctx := t.Context()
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
	var redirectAssets atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		v, ok := resources[req.Host+req.URL.Path]
		if !ok || req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" {
			t.Error("unexpected synthetic publisher request")
			w.WriteHeader(404)
			return
		}
		mode := redirectAssets.Load()
		if req.Host == "assets.example:8443" && (mode == 1 || mode == 2 && req.URL.Path == "/chapter.png") {
			http.Redirect(w, req, "https://denied.example:8443/other?token=synthetic-denial", http.StatusFound)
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
	catMust(t, changeTrustedNetworkRule(ctx, r.catalogue, p.revision(), "add", trustedNetworkRule{CIDR: "10.0.0.1", Ports: "443,8443", Enabled: true}))
	p, e = loadTrustedNetworkPolicy(ctx, r.catalogue)
	catMust(t, e)
	// The public directory transport uses the public-only checked dialer,
	// even when the acquisition policy permits the same private DNS answer.
	// Substitute only DNS and connection attempts; no live directory request.
	if !p.allows("itunes.apple.com", "443", netip.MustParseAddr("10.0.0.1")) {
		t.Fatal("directory negative control does not have acquisition authority")
	}
	directory := newDirectoryLookup(Config{DirectoryApple: "true"})
	directory.client.Transport.(*http.Transport).DialContext = checkedDial(func(_ context.Context, _, host string) ([]netip.Addr, error) {
		if host != "itunes.apple.com." {
			t.Error("unexpected directory resolver target")
		}
		return []netip.Addr{netip.MustParseAddr("10.0.0.1")}, nil
	}, func(context.Context, string, string) (net.Conn, error) {
		t.Error("directory dialed private address permitted only for acquisition")
		return nil, errOutboundPolicy
	})
	report, e := directory.search(ctx, "Synthetic recording", "DE", "all")
	catMust(t, e)
	if len(report.Results) != 0 || !reflect.DeepEqual(report.Unavailable, []string{"Apple Podcasts"}) {
		t.Fatal("directory private answer not refused")
	}
	// An authenticated OPML import queues ordinary subscription work. One
	// allowed and one denied source must not introduce additional trust.
	client := clientFor(r.catalogue)
	app := &App{Roots: r, DataDir: media, Client: client, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat(), coverSlots: make(chan struct{}, 2)}
	app.scheduler = newScheduler(ctx, app)
	gate := testGate(t, app)
	beforeImport := requests.Load()
	const deniedSource = "https://denied.example:8443/feed?token=synthetic-import"
	w := request(gate.middleware(app.routes()), importRequest(t, sessionFor(t, gate), source, deniedSource))
	if w.Code != 202 || requests.Load() != beforeImport {
		t.Fatal("unexpected OPML admission", w.Code)
	}
	for _, want := range []struct{ locator, state string }{{source, "complete"}, {deniedSource, "failed"}} {
		job, ok := app.scheduler.pop()
		if !ok || job.locator != want.locator {
			t.Fatal("missing import job")
		}
		app.scheduler.runJob(job)
		if app.scheduler.jobStatus(job.id) != want.state {
			t.Fatal("wrong import outcome", want.state)
		}
	}
	if requests.Load() != beforeImport+1 {
		t.Fatal("OPML contacted unauthorized source")
	}
	saved, e := loadTrustedNetworkPolicy(ctx, r.catalogue)
	catMust(t, e)
	if saved.revision() != p.revision() {
		t.Fatal("directory or import changed network authority")
	}
	ids, e := catalogueIDs(ctx, r.catalogue)
	catMust(t, e)
	if len(ids) != 1 {
		t.Fatal("OPML retained wrong subscription count")
	}
	id := ids[0]
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	// Even an intentionally global rule cannot authorize another address.
	// Exercise denial at the redirect hop for each original companion role,
	// and prove that only retry state, not retained objects, is published.
	assertDenied := func(e error, before int32) {
		t.Helper()
		if !errors.Is(e, errOutboundPolicy) || e.Error() != errOutboundPolicy.Error() || requests.Load() != before+1 {
			t.Fatal("companion redirect denial lost or disclosed context", e)
		}
		catalogueCount(t, r.catalogue, "companion_file_intents", 0)
		catalogueCount(t, r.catalogue, "artwork_intents", 0)
	}
	advancePending := func(want int) {
		t.Helper()
		// Simulate expiry of the already recorded deadline, without waiting
		// five minutes or bypassing the actual refusal/retry transaction.
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			var n int
			if e := tx.QueryRowContext(ctx, `SELECT count(*) FROM companion_assets WHERE podcast_id=? AND state='pending' AND retry_at>? AND storage_kind='none'`, id, time.Now().UnixMilli()).Scan(&n); e != nil {
				return e
			}
			if n != want {
				return fmt.Errorf("pending retry roles=%d, want %d", n, want)
			}
			_, e := tx.ExecContext(ctx, `UPDATE companion_assets SET retry_at=0 WHERE podcast_id=? AND state='pending'`, id)
			return e
		}))
	}
	redirectAssets.Store(1)
	count := requests.Load()
	_, e = acquireCatalogueCover(ctx, r, client, id, newPassBudget(media))
	assertDenied(e, count)
	for range 5 {
		count = requests.Load()
		_, e = acquireCompanion(ctx, r, client, id, newPassBudget(media))
		assertDenied(e, count)
	}
	count = requests.Load()
	done, e := acquireCompanion(ctx, r, client, id, newPassBudget(media))
	catMust(t, e)
	if !done || requests.Load() != count {
		t.Fatal("denied companions retried before deadline")
	}
	advancePending(5)
	redirectAssets.Store(2)
	_, e = acquireCatalogueCover(ctx, r, client, id, newPassBudget(media))
	catMust(t, e)
	chapterDenied := false
	for i := 0; ; i++ {
		if i == 16 {
			t.Fatal("companion queue did not converge")
		}
		count = requests.Load()
		done, e := acquireCompanion(ctx, r, client, id, newPassBudget(media))
		if errors.Is(e, errOutboundPolicy) && !chapterDenied {
			assertDenied(e, count)
			chapterDenied = true
			advancePending(1)
			redirectAssets.Store(0)
			continue
		}
		catMust(t, e)
		if done {
			break
		}
	}
	if !chapterDenied {
		t.Fatal("chapter image denial was not exercised")
	}
	originalMedia, e := loadVerificationTarget(ctx, r.catalogue, id, j.id)
	catMust(t, e)
	// Capture the original identity once, then compare every restored archive to it.
	var originalCompanionIDs map[string]string
	checkOriginals := func(t *testing.T, rr *archiveRoots, mediaDir string) {
		t.Helper()
		target, e := loadVerificationTarget(ctx, rr.catalogue, id, j.id)
		catMust(t, e)
		if target.folder != originalMedia.folder || target.name != originalMedia.name || target.hash != originalMedia.hash {
			t.Fatal("restored media identity changed")
		}
		assertUpgradeBytes(t, filepath.Join(mediaDir, originalMedia.folder, originalMedia.name), audio)
		actualCompanionIDs := map[string]string{}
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
					actualCompanionIDs[key] = asset
				}
			}
			return rows.Err()
		}))
		if len(actualCompanionIDs) != 6 {
			t.Fatalf("retained original roles=%d, want 6", len(actualCompanionIDs))
		}
		if originalCompanionIDs == nil {
			originalCompanionIDs = actualCompanionIDs
		} else if !reflect.DeepEqual(originalCompanionIDs, actualCompanionIDs) {
			t.Fatal("restored companion identities changed")
		}
		catMust(t, rr.catalogue.fullIntegrity(ctx))
	}
	// Source acquisition is complete. Establish the pre-backup original identities.
	checkOriginals(t, r, media)
	manage := "/podcasts/" + publicID(id) + "/distribution"
	var originalRSS []byte
	var originalResourcePaths map[string]string
	checkRSS := func(t *testing.T, g *rssTestGateway, cred rssTestCredential) {
		t.Helper()
		count := requests.Load()
		code, _, body := g.exchange(t, "GET", "/archive/"+id+"/feed.xml", cred, nil, nil)
		if code != 200 || bytes.Contains(body, []byte(".example")) || bytes.Contains(body, []byte("synthetic-source-marker")) {
			t.Fatal("local feed unavailable or private context disclosed", code)
		}
		actualRSS := bytes.ReplaceAll(body, []byte(g.server.URL), []byte("ARCHIVE"))
		if originalRSS == nil {
			originalRSS = actualRSS
		} else if !bytes.Equal(originalRSS, actualRSS) {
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
		actualResourcePaths := map[string]string{}
		fetch := func(role, link string, want []byte) []byte {
			t.Helper()
			path, ok := strings.CutPrefix(link, g.server.URL)
			if !ok || !strings.HasPrefix(path, "/archive/"+id+"/") {
				t.Fatal("nonlocal resource", role)
			}
			for _, prior := range actualResourcePaths {
				if prior == path {
					t.Fatal("resource roles collapsed")
				}
			}
			actualResourcePaths[role] = path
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
		if originalResourcePaths == nil {
			originalResourcePaths = actualResourcePaths
		} else if !reflect.DeepEqual(originalResourcePaths, actualResourcePaths) {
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
	notificationNow := time.Now().UTC()
	catMust(t, saveNotificationSettings(ctx, r.catalogue, notificationSettingsChange{Provider: "gotify", Endpoint: "https://notify.example.invalid/message", Token: "synthetic-notification-restore", CredentialAction: "replace", Enabled: true, Recovery: true}))
	notificationSaved, e := loadNotificationSettings(ctx, r.catalogue)
	catMust(t, e)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return observeNotification(ctx, tx, notificationSaved, id, "identity", notificationImpaired(1, 1), notificationNow)
	}))
	var occurrence notificationIncident
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var e error
		occurrence, e = nextNotification(ctx, q, notificationSaved, notificationNow)
		return e
	}))
	snapshot := snapshotRecoveryCopy(t, r)
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "bundle"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	assertVisibleOwnedTree(t, backup)
	// Restore verification phase: compare preserved bytes and identity, then
	// prove that network and notification authority remain sealed until reviewed.
	checkRestore := func(t *testing.T, dst Config, rr *archiveRoots) {
		t.Helper()
		defer rr.Close()
		checkOriginals(t, rr, dst.MediaDir)
		ns, e := loadNotificationSettings(ctx, rr.catalogue)
		catMust(t, e)
		if ns.Enabled || !ns.ReviewRequired || ns.Destination.Token != "" || ns.Revision == notificationSaved.Revision || ns.Destination.Endpoint != notificationSaved.Destination.Endpoint {
			t.Fatal("restored notification authority not sealed")
		}
		catMust(t, rr.catalogue.read(ctx, func(q *sql.Conn) error {
			v, e := scanNotificationIncident(q.QueryRowContext(ctx, `SELECT `+notificationIncidentColumns+` FROM notification_incidents WHERE scope=? AND rule='identity'`, id))
			if e == nil && (v.occurrence != occurrence.occurrence || v.pending != "" || v.revision != "" || v.delivered != 0) {
				t.Fatal("restored incident retained delivery authority or lost occurrence")
			}
			return e
		}))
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
	for _, logical := range []bool{false, true} {
		t.Run(fmt.Sprintf("remap-logical=%t", logical), func(t *testing.T) {
			dst := emptyRestoreTargets(t, remapConfig("", "", "private"))
			catMust(t, restoreArchiveWithOptions(ctx, dst, backup, archiveRestoreOptions{logical: logical, remapPermissions: true}, nil))
			rr, e := acquireArchiveRoots(ctx, dst.ConfigDir, dst.MediaDir, false)
			catMust(t, e)
			if rr.permissions.profile != "private" {
				t.Fatal("restore did not remap profile")
			}
			st, e := os.Stat(filepath.Join(dst.MediaDir, originalMedia.folder, originalMedia.name))
			catMust(t, e)
			if st.Mode().Perm() != privateFileMode {
				t.Fatal("remapped audio permissions changed unexpectedly")
			}
			checkRestore(t, dst, rr)
		})
		t.Run(fmt.Sprintf("interrupted-remap-logical=%t", logical), func(t *testing.T) {
			dst := emptyRestoreTargets(t, remapConfig("", "", "private"))
			stop := errors.New("synthetic interruption")
			e := restoreArchiveWithOptions(ctx, dst, backup, archiveRestoreOptions{logical: logical, remapPermissions: true}, func(step string) error {
				if step == "restore-validated" {
					return stop
				}
				return nil
			})
			if !errors.Is(e, stop) {
				t.Fatal("remap interruption not exercised", e)
			}
			if _, e = os.Stat(filepath.Join(dst.ConfigDir, restoreMarker)); e != nil {
				t.Fatal("missing restore marker", e)
			}
			if opened, e := acquireArchiveRoots(ctx, dst.ConfigDir, dst.MediaDir, false); e == nil {
				opened.Close()
				t.Fatal("interrupted remap started acquisition")
			}
			if e = restoreArchiveWithOptions(ctx, dst, backup, archiveRestoreOptions{logical: logical, remapPermissions: true}, nil); e == nil {
				t.Fatal("interrupted remap overwritten")
			}
			assertUpgradeBytes(t, filepath.Join(dst.MediaDir, originalMedia.folder, originalMedia.name), audio)
			assertVisibleOwnedTree(t, dst.ConfigDir)
			assertVisibleOwnedTree(t, dst.MediaDir)
		})
	}
	t.Run("interrupted-catalogue-only", func(t *testing.T) {
		dst := emptyRestoreTargets(t, cfg)
		catMust(t, restoreArchiveMode(ctx, dst, backup, false, false))
		rr, e := acquireArchiveRoots(ctx, dst.ConfigDir, dst.MediaDir, false)
		catMust(t, e)
		binding := rr.id
		snapshotRemoveSyntheticDB(t, rr, dst)
		// A foreign hidden file is evidence, not an owned path that recovery
		// may ignore, adopt, or remove to make the snapshot fit.
		foreign := filepath.Join(dst.MediaDir, ".foreign")
		catMust(t, os.WriteFile(foreign, []byte("synthetic foreign evidence"), 0600))
		if e = restoreCatalogueSnapshot(ctx, dst, snapshot, false, nil); !errors.Is(e, errSnapshotMediaMismatch) {
			t.Fatal("foreign path admitted to catalogue-only recovery", e)
		}
		assertUpgradeBytes(t, foreign, []byte("synthetic foreign evidence"))
		if _, e = os.Stat(filepath.Join(dst.ConfigDir, restoreMarker)); !errors.Is(e, os.ErrNotExist) {
			t.Fatal("failed snapshot preflight wrote a marker", e)
		}
		catMust(t, os.Rename(foreign, filepath.Join(t.TempDir(), "foreign-evidence")))
		stop := errors.New("synthetic interruption")
		e = restoreCatalogueSnapshot(ctx, dst, snapshot, false, func(step string) error {
			if step == "snapshot-restore-sealed" {
				return stop
			}
			return nil
		})
		if !errors.Is(e, stop) {
			t.Fatal("snapshot interruption not exercised", e)
		}
		assertUpgradeBytes(t, filepath.Join(dst.ConfigDir, restoreMarker), []byte(binding))
		if opened, e := acquireArchiveRoots(ctx, dst.ConfigDir, dst.MediaDir, false); e == nil {
			opened.Close()
			t.Fatal("interrupted snapshot started acquisition")
		}
		if e = restoreCatalogueSnapshot(ctx, dst, snapshot, false, nil); e == nil {
			t.Fatal("interrupted snapshot overwritten")
		}
		assertUpgradeBytes(t, filepath.Join(dst.MediaDir, originalMedia.folder, originalMedia.name), audio)
		assertVisibleOwnedTree(t, dst.ConfigDir)
		assertVisibleOwnedTree(t, dst.MediaDir)
	})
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
