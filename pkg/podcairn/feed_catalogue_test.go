package podcairn

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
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
	// Advisory size errors are deliberately nonfatal; violate the bounded
	// identity contract instead, after an otherwise valid item.
	bad := a
	bad.GUID = strings.Repeat("x", maxLocatorBytes+1)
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

func TestCatalogueRSSStructureAndLegacyEncoding(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	body := []byte(`<rss/>`)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, body, "application/rss+xml"), nil
	})
	locator := "https://example.invalid/legacy-feed"
	if id, e := createCatalogueSubscriptionWithPrivacy(ctx, r, client, locator, false); e == nil || id != "" {
		t.Fatal("malformed subscription accepted")
	}
	catalogueCount(t, r.catalogue, "podcasts", 0)
	body = []byte(`<?xml version="1.0" encoding="ISO-8859-1"?><rss><channel><title>Caf` + "\xe9" + `</title><item><title>Premier</title><guid>synthetic-first</guid><pubDate>Mon, 05 Jan 2026 00:00:00 GMT</pubDate><enclosure url="https://example.invalid/audio.mp3"/></item></channel></rss>`)
	id, e := createCatalogueSubscriptionWithPrivacy(ctx, r, client, locator, false)
	catMust(t, e)
	m, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	if m.Title != "Café" {
		t.Fatal("wrong decoded title", m.Title)
	}
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	body = []byte(`<rss><channel/><channel/></rss>`)
	if e = refreshCatalogue(ctx, r, client, id, nil); e == nil {
		t.Fatal("invalid refresh accepted")
	}
	after, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	if after.id != j.id || after.generation != j.generation {
		t.Fatal("invalid refresh changed accepted identity")
	}
	body = []byte(`<?xml version="1.0" encoding="ISO-8859-1"?><rss><channel><title>Caf` + "\xe9" + `</title><item><title>Premier</title><guid>synthetic-first</guid><pubDate>Mon, 05 Jan 2026 00:00:00 GMT</pubDate><enclosure url="https://example.invalid/audio.mp3"/></item></channel></rss>`)
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	after, e = nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	if after.id != j.id {
		t.Fatal("legacy refresh changed identity")
	}
	body = []byte(`<rss><channel><title>Empty</title></channel></rss>`)
	if _, e = createCatalogueSubscriptionWithPrivacy(ctx, r, client, "https://example.invalid/empty-feed", false); e != nil {
		t.Fatal("valid empty channel rejected", e)
	}
}

func TestCatalogueAdvisorySizeCorrection(t *testing.T) {
	ctx := context.Background()
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	for _, length := range []int64{0, 1, maxEpisodeBytes + 1} {
		for _, archiveFirst := range []bool{false, true} {
			t.Run(strconv.FormatInt(length, 10)+"/"+strconv.FormatBool(archiveFirst), func(t *testing.T) {
				r, config, media := syntheticArchive(t)
				seedCatalogue(t, r.catalogue)
				catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
				catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
				item := sampleItem("size-correction", "Episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio.mp3")
				item.Enclosure.Length = strconv.FormatInt(length, 10)
				catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
				j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
				catMust(t, e)
				client := fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, "audio/mpeg"), nil })
				var initial verificationTarget
				var initialFile os.FileInfo
				if archiveFirst {
					catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
					initial, e = loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
					catMust(t, e)
					initialFile, e = os.Stat(filepath.Join(media, initial.folder, initial.name))
					catMust(t, e)
				}
				item.Enclosure.Length = strconv.Itoa(len(raw))
				catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), feedWith(item)))
				if !archiveFirst {
					next, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
					catMust(t, e)
					if next.id != j.id || next.ep.EnclosureLength != int64(len(raw)) {
						t.Fatal("advisory not corrected")
					}
					catMust(t, ingestCatalogueEpisode(ctx, r, client, next))
				}
				v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
				catMust(t, e)
				if v.held || v.protected || v.hash == "" {
					t.Fatal("stable original no longer qualified", v)
				}
				retained := filepath.Join(media, v.folder, v.name)
				repairBytes(t, retained, raw)
				before, e := os.Stat(retained)
				catMust(t, e)
				if archiveFirst && (!os.SameFile(initialFile, before) || initial.name != v.name || initial.hash != v.hash || initial.origin != v.origin) {
					t.Fatal("advisory correction replaced archival identity")
				}
				var advisory int64
				catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
					return q.QueryRowContext(ctx, `SELECT advisory_length FROM episodes WHERE episode_id=?`, j.id).Scan(&advisory)
				}))
				if advisory != int64(len(raw)) {
					t.Fatal("stale advisory", advisory)
				}
				catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(2), feedWith(item)))
				catMust(t, r.Close())
				r, e = acquireArchiveRoots(ctx, config, media, false)
				catMust(t, e)
				defer r.Close()
				catMust(t, recoverAcquisitions(ctx, r))
				current, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
				catMust(t, e)
				after, e := os.Stat(retained)
				catMust(t, e)
				if current.held || current.protected || current.hash != v.hash || current.name != v.name || current.origin != v.origin || !os.SameFile(before, after) {
					t.Fatal("restart changed corrected archive")
				}
				repairBytes(t, retained, raw)
				catalogueCount(t, r.catalogue, "episodes", 1)
				g := newRSSNativeTLS(t, r)
				g.action(t, "/distribution", "enable", "", 303)
				path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
				g.action(t, path, "enable", "", 303)
				cred := g.action(t, path, "create", "", 200)
				code, _, body := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
				if code != 200 || !bytes.Contains(body, []byte(j.id)) {
					t.Fatal("corrected episode missing from RSS", code)
				}
			})
		}
	}
}

func TestPublicationChronologyAndIdentity(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	const stamp = "2026-01-02T00:00:00.123456789Z"
	items := []RSSItem{
		sampleItem("exact-second", "Second", "2026-01-02T00:00:00Z", "https://example.invalid/second"),
		sampleItem("subsecond", "Fraction", stamp, "https://example.invalid/fraction"),
		sampleItem("equivalent-zone", "Offset", "2026-01-02T01:00:00.123456789+01:00", "https://example.invalid/offset"),
		sampleItem("before-epoch", "Before epoch", "1969-12-31T23:59:59.999999999Z", "https://example.invalid/old"),
		sampleItem("undated", "Undated", "", "https://example.invalid/undated"),
		sampleItem("invalid", "Invalid date", "not a date", "https://example.invalid/invalid"),
	}
	for i := 0; i < episodePageSize; i++ {
		key := "tie-" + strconv.Itoa(i)
		items = append(items, sampleItem(key, "Tie", stamp, "https://example.invalid/"+key))
	}
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(items...)))
	var expected []string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		// Validate actual persisted precision, including NULL, UTC offsets and negative Unix time.
		for _, item := range items {
			var d, first publicationDate
			if e := q.QueryRowContext(ctx, `SELECT published,published_subms,first_published,first_published_subms FROM episodes WHERE podcast_id=? AND guid=?`, testPodcastID, item.GUID).Scan(&d.ms, &d.subms, &first.ms, &first.subms); e != nil {
				return e
			}
			want := ParsePubDate(item.PubDate)
			if !d.Time().Equal(want) || !first.Time().Equal(want) || d.ms.Valid == want.IsZero() || first.ms.Valid != d.ms.Valid {
				t.Fatalf("incorrect date for %s: %v %v", item.GUID, d, first)
			}
		}
		// Independently derive the required order, rather than duplicate SQL sorting.
		type row struct {
			id   string
			date publicationDate
		}
		var records []row
		rows, e := q.QueryContext(ctx, `SELECT episode_id,published,published_subms FROM episodes WHERE podcast_id=?`, testPodcastID)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var v row
			if e = rows.Scan(&v.id, &v.date.ms, &v.date.subms); e != nil {
				return e
			}
			records = append(records, v)
		}
		if e = rows.Err(); e != nil {
			return e
		}
		rows.Close()
		slices.SortFunc(records, func(a, b row) int {
			if a.date.ms.Valid != b.date.ms.Valid {
				if a.date.ms.Valid {
					return -1
				}
				return 1
			}
			if a.date.ms.Int64 != b.date.ms.Int64 {
				return cmp.Compare(b.date.ms.Int64, a.date.ms.Int64)
			}
			return cmp.Compare(a.id, b.id)
		})
		for _, v := range records {
			expected = append(expected, v.id)
		}
		for _, query := range []struct{ sql, index string }{
			{`EXPLAIN QUERY PLAN SELECT episode_id FROM episodes WHERE podcast_id=? ORDER BY coalesce(published,-62167219200001) DESC,episode_id LIMIT 101`, "episode_detail"},
			{`EXPLAIN QUERY PLAN SELECT first_published,first_published_subms FROM episodes WHERE podcast_id=? AND ordinal IS NOT NULL AND first_published IS NOT NULL ORDER BY first_published DESC,first_published_subms DESC LIMIT 1`, "episode_first_date"},
		} {
			var id, parent, unused int
			var detail string
			if e = q.QueryRowContext(ctx, query.sql, testPodcastID).Scan(&id, &parent, &unused, &detail); e != nil {
				return e
			}
			if !strings.Contains(detail, query.index) {
				t.Fatalf("expected indexed chronology: %s", detail)
			}
		}
		return nil
	}))
	var actual []string
	for after := ""; ; {
		page, e := summarizeCataloguePage(ctx, r.catalogue, testPodcastID, true, after)
		catMust(t, e)
		for _, row := range page.rows {
			actual = append(actual, row.InspectionID)
		}
		if page.next == "" {
			break
		}
		if page.next == after {
			t.Fatal("pagination loop")
		}
		after = page.next
	}
	if compareExplorer(explorerRow{ID: "a", Published: time.Unix(0, 123)}, explorerRow{ID: "b", Published: time.Unix(0, 456)}, "date") >= 0 {
		t.Fatal("explorer did not break millisecond tie by ID")
	}
	if compareExplorer(explorerRow{ID: "a"}, explorerRow{ID: "b", Published: time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC)}, "date") <= 0 {
		t.Fatal("undated row preceded dated row")
	}
	if !slices.Equal(actual, expected) {
		t.Fatal("chronology pagination reordered or omitted episodes")
	}
	// The same millisecond is not sufficient evidence of an identical episode.
	changed := items[1]
	changed.PubDate = "2026-01-02T00:00:00.123456790Z"
	changed.Enclosure.URL = "https://example.invalid/changed"
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), feedWith(changed)))
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var phase string
		if e := q.QueryRowContext(ctx, `SELECT phase FROM episodes WHERE podcast_id=? AND guid=?`, testPodcastID, changed.GUID).Scan(&phase); e != nil {
			return e
		}
		if phase != "held" {
			t.Fatal("distinct submillisecond identity was accepted")
		}
		return nil
	}))
}
