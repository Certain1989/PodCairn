package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func testCatalogueFeedScope(gen int64) feedScope {
	return feedScope{requested: "https://example.invalid/feed", effective: "https://example.invalid/feed", generation: gen, validators: FeedValidators{ETag: "synthetic-etag"}}
}
func sampleItem(guid, title, date, loc string) RSSItem {
	return RSSItem{GUID: guid, Title: title, PubDate: date, Enclosure: RSSEnclosure{URL: loc, Length: "100", Type: "audio/mpeg"}}
}
func feedWith(items ...RSSItem) *RSSFeed {
	return &RSSFeed{Channel: RSSChannel{Title: "Example", Items: items}}
}
func TestCatalogueAtomicFeedAndQuietPoll(t *testing.T) {
	ctx := context.Background()
	r, config, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	// Remove the test pending row before testing allocation of a new backlog.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	a := sampleItem("newer", "Later", "Tue, 06 Jan 2026 00:00:00 GMT", "https://example.invalid/newer.mp3")
	b := sampleItem("older", "Earlier", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/older.mp3")
	feed := feedWith(a, b, b)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feed))
	catalogueCount(t, r.catalogue, "episodes", 2)
	catalogueCount(t, r.catalogue, "accepted_items", 3)
	var id string
	var ordinal int
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT episode_id,ordinal FROM episodes WHERE guid='older'`).Scan(&id, &ordinal)
	}))
	if ordinal != 2 {
		t.Fatal(ordinal)
	}
	before, e := os.ReadFile(filepath.Join(config, catalogueName))
	catMust(t, e)
	stat, e := os.Stat(filepath.Join(config, catalogueName))
	catMust(t, e)
	scope := testCatalogueFeedScope(1)
	scope.validators.ETag = "churn"
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, scope, feed))
	catMust(t, acceptCatalogueNotModified(ctx, r.catalogue, testPodcastID, scope, FeedValidators{ETag: "synthetic-etag"}))
	after, e := os.ReadFile(filepath.Join(config, catalogueName))
	catMust(t, e)
	stat2, e := os.Stat(filepath.Join(config, catalogueName))
	catMust(t, e)
	if !bytes.Equal(before, after) || stat.ModTime() != stat2.ModTime() {
		t.Fatal("quiet poll wrote catalogue")
	}
	// Failure must not accept even a valid prefix or its validators.
	bad := a
	bad.Enclosure.Length = "invalid"
	if mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, scope, feedWith(a, bad)) == nil {
		t.Fatal("invalid snapshot accepted")
	}
	if acceptCatalogueNotModified(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(2), FeedValidators{ETag: "churn"}) == nil {
		t.Fatal("uncommitted 304 accepted")
	}
	// Empty accepted feed marks history absent, not deleted.
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, scope, feedWith()))
	catalogueCount(t, r.catalogue, "episodes", 2)
	catalogueCount(t, r.catalogue, "accepted_items", 0)
	var absent int
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT count(*) FROM episodes WHERE availability='absent'`).Scan(&absent)
	}))
	if absent != 2 {
		t.Fatal(absent)
	}
	old := sampleItem("backfill", "Old", "Sun, 04 Jan 2026 00:00:00 GMT", "https://example.invalid/old.mp3")
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(2), feedWith(b, old)))
	var same string
	var n int
	var backfill bool
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		if e := c.QueryRowContext(ctx, `SELECT episode_id FROM episodes WHERE guid='older'`).Scan(&same); e != nil {
			return e
		}
		return c.QueryRowContext(ctx, `SELECT ordinal,backfill FROM episodes WHERE guid='backfill'`).Scan(&n, &backfill)
	}))
	if same != id || n != 4 || !backfill {
		t.Fatal("identity or ordinal changed")
	}
}
func TestCatalogueIdentityConflicts(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	a := sampleItem("collision", "A", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/a.mp3")
	b := a
	b.Enclosure.URL = "https://example.invalid/b.mp3"
	b.Title = "B"
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(a, b)))
	catalogueCount(t, r.catalogue, "episodes", 1)
	catalogueCount(t, r.catalogue, "observations", 2)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), feedWith(a)))
	catalogueCount(t, r.catalogue, "episodes", 1)
	// Distinct GUIDs with the same locator remain distinct owned identities.
	x := a
	x.GUID = "distinct-a"
	x.Enclosure.URL = "https://example.invalid/distinct.mp3"
	y := x
	y.GUID = "distinct-b"
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(2), feedWith(x, y)))
	catalogueCount(t, r.catalogue, "episodes", 3)
}
func TestCatalogueSourceRotationAndScope(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	a := sampleItem("rotation", "A", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/a.mp3?token=old")
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(a)))
	var id string
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT episode_id FROM episodes WHERE guid='rotation'`).Scan(&id)
	}))
	catMust(t, rotateCatalogueSource(ctx, r.catalogue, testPodcastID, "https://example.invalid/new-feed"))
	if _, e := beginAcquisition(ctx, r.catalogue, id, 0, 1); e == nil {
		t.Fatal("stale generation acquired")
	}
	if acceptCatalogueNotModified(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), FeedValidators{ETag: "synthetic-etag"}) == nil {
		t.Fatal("old scoped 304 accepted")
	}
	scope := feedScope{requested: "https://example.invalid/new-feed", effective: "https://example.invalid/effective", source: 1, generation: 2}
	a.Enclosure.URL = "https://example.invalid/a.mp3?token=new"
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, scope, feedWith(a)))
	var actual string
	var gen int64
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT current_locator,locator_source_generation FROM episodes WHERE episode_id=?`, id).Scan(&actual, &gen)
	}))
	if actual != a.Enclosure.URL || gen != 1 {
		t.Fatal("rotation lost identity")
	}
	catalogueCount(t, r.catalogue, "episodes", 2)
}
