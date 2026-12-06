package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"image/color"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReconciliationHistoricalProjectionAndCompanions(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	cfg := remapConfig(config, media, "shared")
	catMust(t, writeArchiveConfig(r, cfg, true))
	raw, err := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, err)
	red := independentArt(t, color.RGBA{R: 255, A: 255})
	blue := independentArt(t, color.RGBA{B: 255, A: 255})
	const oldSource = "https://example.invalid/feed"
	const newSource = "https://example.invalid/new-feed"
	makeFeed := func(guid, title, show, base string) []byte {
		return []byte(fmt.Sprintf(`<rss xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>%s</title><description>Show notes</description><itunes:image href="https://example.invalid/%sshow.png"/><item><guid>%s</guid><title>%s</title><description>Episode notes</description><pubDate>Mon, 05 Jan 2026 00:00:00 GMT</pubDate><enclosure url="https://example.invalid/audio.mp3" type="audio/mpeg" length="%d"/><itunes:image href="https://example.invalid/%sepisode.png"/><podcast:transcript url="https://example.invalid/%stranscript.txt" type="text/plain" language="en"/></item></channel></rss>`, show, base, guid, title, len(raw), base, base))
	}
	initial := makeFeed("original", "Recording", "Field recordings", "")
	migrated := makeFeed("relocated", "Recording", "Coastal recordings", "new-")
	seen := map[string]int{}
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		path := req.URL.Path
		seen[path]++
		switch path {
		case "/feed":
			return syntheticResponse(req, initial, "application/rss+xml"), nil
		case "/new-feed":
			return syntheticResponse(req, migrated, "application/rss+xml"), nil
		case "/audio.mp3":
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		case "/show.png", "/episode.png":
			return syntheticResponse(req, red, "image/png"), nil
		case "/new-show.png", "/new-episode.png":
			return syntheticResponse(req, blue, "image/png"), nil
		case "/transcript.txt":
			return syntheticResponse(req, []byte("An opening discussion of coastal birds."), "text/plain"), nil
		case "/new-transcript.txt":
			return syntheticResponse(req, []byte("A revised discussion of coastal birds."), "text/plain"), nil
		}
		t.Fatalf("unexpected fetch: %s", path)
		return nil, nil
	})
	podcast, err := createCatalogueSubscription(ctx, r, client, oldSource)
	catMust(t, err)
	j, err := nextCatalogueJob(ctx, r.catalogue, podcast)
	catMust(t, err)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	drain := func() {
		t.Helper()
		for i := 0; i < 10; i++ {
			done, e := acquireCompanion(ctx, r, client, podcast, newPassBudget(media))
			catMust(t, e)
			if done {
				return
			}
		}
		t.Fatal("companion queue not exhausted")
	}
	drain()
	count := func(sqlText string, want int) {
		t.Helper()
		var n int
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error { return q.QueryRowContext(ctx, sqlText).Scan(&n) }))
		if n != want {
			t.Fatalf("%s: %d want %d", sqlText, n, want)
		}
	}
	count("SELECT count(*) FROM companion_assets WHERE state='retained' AND kind IN ('artwork','transcript')", 3)
	g := newRSSNativeTLS(t, r)
	g.action(t, "/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(podcast) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	read := func() string {
		t.Helper()
		code, _, b := rssProofExchange(t, g, "GET", "/archive/"+podcast+"/feed.xml", cred, nil)
		if code != 200 {
			t.Fatal("feed", code)
		}
		return string(b)
	}
	original := read()
	if !strings.Contains(original, "Recording") || !strings.Contains(original, "itunes:image") || !strings.Contains(original, "podcast:transcript") {
		t.Fatal("original resources not emitted", original)
	}
	f, err := ParseFeed(migrated)
	catMust(t, err)
	scope, plan, confirm := reconciliationProposal(t, r, podcast, newSource, f)
	if plan.proposed != 1 {
		t.Fatal("missing mapping", plan.proposed)
	}
	catMust(t, commitCatalogueFeedReconciled(ctx, r.catalogue, podcast, scope, f, nil, confirm))
	drain()
	count("SELECT count(*) FROM episodes", 1)
	count("SELECT count(*) FROM publisher_identity_links", 1)
	count("SELECT count(*) FROM companion_declarations WHERE migration_deferred=1", 3)
	for _, p := range []string{"/new-show.png", "/new-episode.png", "/new-transcript.txt"} {
		if seen[p] != 0 {
			t.Fatal("unapproved fetch", p)
		}
	}
	if seen["/audio.mp3"] != 1 {
		t.Fatal("recording redownloaded")
	}
	after := read()
	if !strings.Contains(after, "Coastal recordings") || !strings.Contains(after, "itunes:image") || !strings.Contains(after, "podcast:transcript") {
		t.Fatal("qualified historical roles lost", after)
	}
	var first, origin string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT e.title,o.title FROM episodes e JOIN publisher_show_origin o ON o.podcast_id=e.podcast_id WHERE e.podcast_id=?`, podcast).Scan(&first, &origin)
	}))
	if first != "Recording" || origin != "Field recordings" {
		t.Fatal("first publisher provenance changed", first, origin)
	}
	m, err := loadCatalogueMeta(ctx, r.catalogue, podcast)
	catMust(t, err)
	n, err := releaseMigratedCompanions(ctx, r.catalogue, podcast, m.Generation, m.SourceGeneration)
	catMust(t, err)
	if n != 3 {
		t.Fatal("unexpected release", n)
	}
	drain()
	count("SELECT count(*) FROM companion_assets WHERE state='retained' AND kind IN ('artwork','transcript')", 6)
	for _, p := range []string{"/new-show.png", "/new-episode.png", "/new-transcript.txt"} {
		if seen[p] != 1 {
			t.Fatal("new resource not qualified exactly once", p, seen[p])
		}
	}
	if read() == after {
		t.Fatal("qualified current artwork did not replace projection")
	}
	// Descriptive changes to an explicitly confirmed identity do not rewrite
	// the original title, digest, path, GUID or date.
	m, err = loadCatalogueMeta(ctx, r.catalogue, podcast)
	catMust(t, err)
	corrected := strings.Replace(string(makeFeed("relocated", "Bird migration survey", "Coastal recordings", "new-")), "Episode notes", "Updated observations", 1)
	f, err = ParseFeed([]byte(corrected))
	catMust(t, err)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, podcast, feedScope{requested: newSource, effective: newSource, source: int64(m.SourceGeneration), generation: int64(m.Generation)}, f))
	updated := read()
	if !strings.Contains(updated, "Bird migration survey") || !strings.Contains(updated, "Updated observations") {
		t.Fatal("descriptive projection did not change", updated)
	}
	var title, firstTitle, digest string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT title,first_title,final_sha256 FROM episodes WHERE episode_id=?`, j.id).Scan(&title, &firstTitle, &digest)
	}))
	if title != "Recording" || firstTitle != "Recording" || digest != catalogueDigest(raw) || !strings.Contains(updated, j.id) {
		t.Fatal("archive provenance changed")
	}
	// Both consumer credential forms must still expose only qualified local
	// resources, and the original associations survive all restore modes.
	urlCred := issueURLGrant(t, g, podcast, "")
	assertURLFeedResources(t, g, podcast, cred, urlCred, 4)
	catMust(t, r.catalogue.fullIntegrity(ctx))
	g.server.Close()
	g.delivery.stopAndWait()
	// Leave a contradictory regenerated identity deferred. It must not be
	// silently re-admitted on restore, even though its old recording is valid.
	f, err = ParseFeed(makeFeed("conflicting", "Different recording", "Coastal recordings", "new-"))
	catMust(t, err)
	m, err = loadCatalogueMeta(ctx, r.catalogue, podcast)
	catMust(t, err)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, podcast, feedScope{requested: newSource, effective: newSource, source: int64(m.SourceGeneration), generation: int64(m.Generation)}, f))
	catalogueCount(t, r.catalogue, "publisher_deferrals", 1)
	proof := func(rr *archiveRoots) []byte {
		t.Helper()
		var buf bytes.Buffer
		catMust(t, rr.catalogue.read(ctx, func(q *sql.Conn) error {
			_, e := exportLogicalRows(ctx, q, &buf, []string{"publisher_show_origin", "publisher_relocation_hints", "publisher_episode_projection", "publisher_identity_links", "publisher_deferrals", "publisher_deferral_witnesses", "episodes", "path_claims", "private_locators", "companion_assets", "companion_declarations", "companion_versions", "companion_version_links", "artwork_roles"})
			return e
		}))
		return buf.Bytes()
	}
	before := proof(r)
	v, err := loadVerificationTarget(ctx, r.catalogue, podcast, j.id)
	catMust(t, err)
	snapshot := snapshotRecoveryCopy(t, r)
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "bundle"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	check := func(t *testing.T, rr *archiveRoots, dst Config) {
		t.Helper()
		defer rr.Close()
		if !bytes.Equal(before, proof(rr)) {
			t.Fatal("restored publisher or companion evidence changed")
		}
		repairBytes(t, filepath.Join(dst.MediaDir, v.folder, v.name), raw)
		catMust(t, rr.catalogue.fullIntegrity(ctx))
		var grants, pending int
		catMust(t, rr.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT count(*),sum(restore_pending) FROM rss_grants`).Scan(&grants, &pending)
		}))
		if grants != 2 || pending != 2 {
			t.Fatal("restored credentials not sealed")
		}
		gateway := newRSSNativeTLS(t, rr)
		defer func() { gateway.server.Close(); gateway.delivery.stopAndWait() }()
		gateway.action(t, "/distribution", "enable", "", 303)
		gateway.action(t, path, "enable", "", 303)
		if code, _, _ := gateway.exchange(t, "GET", "/archive/"+podcast+"/feed.xml", cred, nil, nil); code != 401 {
			t.Fatal("old Basic grant active", code)
		}
		if code, _, _ := gateway.exchange(t, "GET", rssURLPath(urlCred, podcast, "/feed.xml"), rssTestCredential{}, nil, nil); code != 401 {
			t.Fatal("old URL grant active", code)
		}
		newCred := gateway.action(t, path, "create", "", 200)
		newURL := issueURLGrant(t, gateway, podcast, "")
		assertURLFeedResources(t, gateway, podcast, newCred, newURL, 4)
		assertVisibleOwnedTree(t, dst.ConfigDir)
		assertVisibleOwnedTree(t, dst.MediaDir)
	}
	for _, logical := range []bool{false, true} {
		t.Run(fmt.Sprintf("restore-logical=%t", logical), func(t *testing.T) {
			dst := emptyRestoreTargets(t, cfg)
			catMust(t, restoreArchiveMode(ctx, dst, backup, false, logical))
			rr, e := acquireArchiveRoots(ctx, dst.ConfigDir, dst.MediaDir, false)
			catMust(t, e)
			check(t, rr, dst)
		})
	}
	t.Run("catalogue-only", func(t *testing.T) {
		rr, e := acquireArchiveRoots(ctx, config, media, false)
		catMust(t, e)
		snapshotRemoveSyntheticDB(t, rr, cfg)
		catMust(t, restoreCatalogueSnapshot(ctx, cfg, snapshot, false, nil))
		rr, e = acquireArchiveRoots(ctx, config, media, false)
		catMust(t, e)
		check(t, rr, cfg)
	})
}
