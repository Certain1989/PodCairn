package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRSSPublisherMetadataSemanticProjection(t *testing.T) {
	ctx := context.Background()
	r, media := companionPendingFixture(t, "")
	f, e := ParseFeed([]byte(`<rss xmlns:i="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:p="https://podcastindex.org/namespace/1.0" xmlns:x="urn:synthetic:extension" xmlns:dc="http://purl.org/dc/elements/1.1/"><channel><title>Example</title><link>https://public.example/show</link><language>en-GB</language><copyright>Example Publisher</copyright><i:author>Publisher Name</i:author><i:category text="History"><i:category text="Ancient History"/></i:category><p:medium>podcast</p:medium><i:title>Publisher Show Title</i:title><p:location rel="creator" geo="geo:52.1,9.2" osm="R123" country="DE">Example City</p:location><p:location rel="unknown" geo="geo:91,9">Unknown Role</p:location><p:funding url="https://public.example/support">Support</p:funding><x:title>Not the show title</x:title><x:custom flag="1">Unknown <x:part>source</x:part> value</x:custom><item><title>Episode</title><guid>synthetic-episode</guid><enclosure url="https://example.invalid/audio.mp3" type="audio/mpeg"/><description>Available description</description><dc:creator>Example Creator</dc:creator><dc:subject>Ordinary history</dc:subject><dc:date>2030-01-01T00:00:00Z</dc:date><dc:rights>https://public.example/account?token=syntheticprivatevalue</dc:rights><i:duration>00:09:10</i:duration><i:episode>7</i:episode><i:season>2</i:season><i:episodeType>full</i:episodeType><i:explicit>false</i:explicit><category>History</category><p:person role="host" group="cast" href="https://public.example/person" img="https://tracking.example/person.png">Presenter</p:person><p:soundbite startTime="3" duration="20">Preview</p:soundbite><p:funding url="https://public.example/account?token=syntheticprivatevalue">Unsafe funding</p:funding><p:txt purpose="verify">Private verification challenge</p:txt><x:description>Not the episode description</x:description></item></channel></rss>`))
	catMust(t, e)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), f))
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, "audio/mpeg"), nil }), j))
	var showID string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var body []byte
		e := q.QueryRowContext(ctx, "SELECT asset_id,body FROM companion_assets WHERE mime=? AND episode_id IS NULL", publisherMetadataMIME).Scan(&showID, &body)
		if e != nil {
			return e
		}
		if string(body) != f.Channel.PublisherMetadata {
			t.Fatal("publisher source metadata changed")
		}
		return nil
	}))
	g := newRSSNativeTLS(t, r)
	g.action(t, "/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	code, _, body := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
	if code != 200 {
		t.Fatalf("feed %d", code)
	}
	delivered, e := ParseFeed(body)
	catMust(t, e)
	if delivered.Channel.Title != "Example" || delivered.Channel.Link != "https://public.example/show" || delivered.Channel.Language != "en-GB" || delivered.Channel.ITunesAuthor != "Publisher Name" || len(delivered.Channel.Items) != 1 {
		t.Fatal("channel semantics lost")
	}
	item := delivered.Channel.Items[0]
	if item.Description != "Available description" || item.ITunesDuration != "00:09:10" || item.Title != "Episode" || !strings.HasPrefix(item.GUID, "urn:podcairn:") {
		t.Fatal("item semantics lost")
	}
	for _, want := range []string{`<itunes:category text="History"><itunes:category text="Ancient History"`, "<podcast:medium>podcast", "<itunes:title>Publisher Show Title", `<podcast:location rel="creator" geo="geo:52.1,9.2" osm="R123" country="DE">Example City`, "<dc:creator>Example Creator</dc:creator>", "<dc:subject>Ordinary history</dc:subject>", "<itunes:episode>7", "<itunes:season>2", "<itunes:episodeType>full", "<itunes:explicit>false", `<podcast:person role="host" group="cast" href="https://public.example/person">Presenter`, `<podcast:soundbite startTime="3" duration="20">Preview`, "<copyright>Example Publisher", `<podcast:funding url="https://public.example/support">Support`} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("missing qualified semantic field: %s", want)
		}
	}
	for _, bad := range []string{"Unknown Role", "tracking.example", "syntheticprivatevalue", "Unsafe funding", "Private verification challenge", "urn:synthetic:extension", "Not the show title", "Not the episode description", "example.invalid", "<dc:date>", "2030-01-01T00:00:00Z"} {
		if strings.Contains(string(body), bad) {
			t.Fatalf("unsafe or unqualified field: %s", bad)
		}
	}
	inspection, e := readEpisodeInspection(ctx, r.catalogue, testPodcastID, j.id, "")
	catMust(t, e)
	var projected string
	for _, a := range inspection.Materials {
		if a.Role == "metadata" {
			projected = a.Note
			if !strings.Contains(a.NoteState, "Qualified metadata fields") {
				t.Fatal("metadata not marked as projection")
			}
		}
	}
	for _, want := range []string{"dc:creator: Example Creator", "itunes:duration: 00:09:10"} {
		if !strings.Contains(projected, want) {
			t.Fatalf("missing inspection field %q", want)
		}
	}
	for _, bad := range []string{"syntheticprivatevalue", "Private verification challenge", "https://", "urn:synthetic:extension"} {
		if strings.Contains(projected, bad) {
			t.Fatalf("unqualified inspection field %q", bad)
		}
	}
	// The private source is not an asset endpoint for raw publisher XML/JSON.
	code, _, _ = g.exchange(t, "GET", "/archive/"+testPodcastID+"/asset/"+showID, cred, nil, nil)
	if code != 404 {
		t.Fatalf("private metadata asset %d", code)
	}
	// Same-length corruption must invalidate a cached projection.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec("UPDATE companion_assets SET body=? WHERE asset_id=?", []byte(strings.Repeat("x", len(f.Channel.PublisherMetadata))), showID)
		return e
	}))
	_, _, body = g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
	if strings.Contains(string(body), "Example Publisher") || !strings.Contains(string(body), "<itunes:episode>7") {
		t.Fatal("metadata corruption was not isolated")
	}
	// The parser preserves an extension even when it cannot project it.
	var nodes []publisherElement
	catMust(t, json.Unmarshal([]byte(f.Channel.PublisherMetadata), &nodes))
	found := false
	for _, n := range nodes {
		if n.Name.Space == "urn:synthetic:extension" && n.Name.Local == "custom" {
			found = len(n.Parts) == 3 && n.Parts[1].Element != nil
		}
	}
	if !found {
		t.Fatal("unknown mixed-content source lost")
	}
	// Restore exact source bytes, then prove a corrected publisher observation
	// does not replace the original or the archive's enclosure identity.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec("UPDATE companion_assets SET body=? WHERE asset_id=?", []byte(f.Channel.PublisherMetadata), showID)
		return e
	}))
	code, _, body = g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
	if code != 200 || !strings.Contains(string(body), "Example Publisher") {
		t.Fatal("restored source not qualified")
	}
	corrected, e := ParseFeed([]byte(`<rss xmlns:i="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel><title>Example</title><copyright>Corrected Publisher</copyright><item><title>Episode</title><guid>synthetic-episode</guid><enclosure url="https://example.invalid/audio.mp3" type="audio/mpeg"/><i:duration>00:09:11</i:duration><i:episode>7</i:episode></item></channel></rss>`))
	catMust(t, e)
	m, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(int64(m.Generation)), corrected))
	assertCurrent := func(g *rssTestGateway) {
		t.Helper()
		code, _, b := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
		if code != 200 || !strings.Contains(string(b), "Corrected Publisher") || strings.Contains(string(b), "Example Publisher") || strings.Contains(string(b), "tracking.example") {
			t.Fatal("current publisher observation lost", code)
		}
		doc, e := ParseFeed(b)
		catMust(t, e)
		if len(doc.Channel.Items) != 1 || doc.Channel.Items[0].GUID != item.GUID || doc.Channel.Items[0].ITunesDuration != "00:09:11" || doc.Channel.Items[0].Description != "Available description" {
			t.Fatal("archived semantic history changed")
		}
	}
	assertCurrent(g)
	withdrawn, e := ParseFeed([]byte(`<rss><channel><title>Example</title></channel></rss>`))
	catMust(t, e)
	m, e = loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(int64(m.Generation)), withdrawn))
	assertCurrent(g)
	var original []byte
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, "SELECT body FROM companion_assets WHERE asset_id=?", showID).Scan(&original)
	}))
	if string(original) != f.Channel.PublisherMetadata {
		t.Fatal("historical source changed")
	}
	config, e := os.Readlink(anchorDir(r.config))
	catMust(t, e)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
	catMust(t, writeArchiveConfig(r, cfg, true))
	g.server.Close()
	g.delivery.stopAndWait()
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	for _, logical := range []bool{false, true} {
		base := t.TempDir()
		restCfg := cfg
		restCfg.ConfigDir = privateTestDir(t, filepath.Join(base, "config"))
		restCfg.MediaDir = testRestoreMediaDir(t, filepath.Join(base, "media"), restCfg.MediaPermissionProfile)
		catMust(t, restoreArchiveMode(ctx, restCfg, backup, false, logical))
		rest, e := acquireArchiveRoots(ctx, restCfg.ConfigDir, restCfg.MediaDir, false)
		catMust(t, e)
		defer rest.Close()
		catMust(t, rest.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, "SELECT body FROM companion_assets WHERE asset_id=?", showID).Scan(&original)
		}))
		if string(original) != f.Channel.PublisherMetadata {
			t.Fatal("backup changed original metadata")
		}
		gateway := newRSSNativeTLS(t, rest)
		// Restores intentionally revoke copied credentials. Requalify through
		// the ordinary scoped management operation; no authorization bypass.
		gateway.action(t, "/distribution", "enable", "", 303)
		gateway.action(t, path, "enable", "", 303)
		cred = gateway.action(t, path, "create", "", 200)
		assertCurrent(gateway)
		gateway.server.Close()
		gateway.delivery.stopAndWait()
	}

}
