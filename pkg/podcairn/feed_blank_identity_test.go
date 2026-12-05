package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBlankGUIDFreshAndRestart(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	const date = "Mon, 05 Jan 2026 10:00:00 GMT"
	const blank = "  \t "
	var items strings.Builder
	for i := 0; i < 10; i++ {
		fmt.Fprintf(&items, `<item><guid>%s</guid><title>Recording %d</title><pubDate>%s</pubDate><enclosure url="https://media.example/%d.mp3?edition=1"/></item>`, blank, i, date, i)
	}
	body := `<rss><channel><title>Series</title>` + items.String() + `</channel></rss>`
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, []byte(body), "application/rss+xml"), nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, "https://publisher.example/series.xml")
	catMust(t, e)
	catalogueCount(t, r.catalogue, "episodes", 10)
	check := func(r *archiveRoots) string {
		t.Helper()
		var ids string
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			var n int
			if e := q.QueryRowContext(ctx, `SELECT count(*) FROM episodes WHERE podcast_id=? AND identity_kind='guidless' AND guid IS NULL AND phase='pending'`, id).Scan(&n); e != nil {
				return e
			}
			if n != 10 {
				t.Fatal("blank GUID became identity or lost an episode")
			}
			var raw []byte
			if e := q.QueryRowContext(ctx, `SELECT raw_item FROM accepted_items WHERE podcast_id=? AND item_ordinal=0`, id).Scan(&raw); e != nil {
				return e
			}
			var item RSSItem
			if e := json.Unmarshal(raw, &item); e != nil {
				return e
			}
			if item.GUID != "" || item.RawBlankGUID != blank || item.Enclosure.URL != "https://media.example/0.mp3?edition=1" {
				t.Fatal("raw declaration or exact locator lost")
			}
			return q.QueryRowContext(ctx, `SELECT group_concat(episode_id,',') FROM (SELECT episode_id FROM episodes WHERE podcast_id=? ORDER BY ordinal)`, id).Scan(&ids)
		}))
		return ids
	}
	before := check(r)
	m, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	next, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	if check(r) != before || next.Generation != m.Generation {
		t.Fatal("restart or quiet poll changed normalized identities")
	}
}

func TestBlankGUIDExistingIdentityAndAmbiguity(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	const blank = " \t "
	const loc = "https://example.invalid/old.mp3"
	const date = "Mon, 05 Jan 2026 00:00:00 GMT"
	item := sampleItem(blank, "Old", date, loc)
	// Seed the legal historical identity as it existed before blank GUID
	// normalization. Do not update an immutable GUID to simulate history.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, `DELETE FROM episodes WHERE episode_id=?`, testEpisodeID); e != nil {
			return e
		}
		_, e := tx.ExecContext(ctx, `INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,first_published,exact_locator,current_locator,locator_source_generation,phase,ordinal) VALUES(?,?,1767225600000,'guid',?,?,?,?,?,0,'pending',1)`, testEpisodeID, testPodcastID, blank, item.Title, dbTime(ParsePubDate(date)), loc, loc)
		return e
	}))
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
	catalogueCount(t, r.catalogue, "episodes", 1)
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var guid, kind string
		if e := q.QueryRowContext(ctx, `SELECT guid,identity_kind FROM episodes WHERE episode_id=?`, testEpisodeID).Scan(&guid, &kind); e != nil {
			return e
		}
		if guid != blank || kind != "guid" {
			t.Fatal("established literal GUID reinterpreted")
		}
		return nil
	}))
	other := item
	other.GUID = "  "
	if e := mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), feedWith(other)); !errors.Is(e, errAmbiguousIdentity) {
		t.Fatal("new blank GUID reused historical locator", e)
	}
	catalogueCount(t, r.catalogue, "episodes", 1)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return insertFeedObservation(ctx, tx, testPodcastID, "", 0, "unresolved", "insufficient-identity", sampleItem("   ", "Unresolved", "", "https://example.invalid/unknown.mp3"))
	}))
	unresolved := sampleItem("   ", "Unresolved", date, "https://example.invalid/unknown.mp3")
	if e := mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), feedWith(unresolved)); !errors.Is(e, errAmbiguousIdentity) {
		t.Fatal("historical unresolved GUID reinterpreted", e)
	}
	catalogueCount(t, r.catalogue, "episodes", 1)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), feedWith(item)))
	catalogueCount(t, r.catalogue, "episodes", 1)
}

func TestBlankGUIDConflictingScopeAndLiteral(t *testing.T) {
	ctx := context.Background()
	item := sampleItem(" \t", "Recording", "Mon, 05 Jan 2026 10:00:00 GMT", "https://media.example/recording.mp3")
	other := item
	other.GUID = " actual opaque GUID "
	feed := feedWith(item, other)
	if e := prepareBlankGUIDs(ctx, nil, "", feed, true); !errors.Is(e, errAmbiguousIdentity) {
		t.Fatal("blank identity conflicts with explicit GUID", e)
	}
	feed = feedWith(other)
	catMust(t, prepareBlankGUIDs(ctx, nil, "", feed, true))
	if feed.Channel.Items[0].GUID != other.GUID {
		t.Fatal("nonempty opaque GUID was trimmed")
	}
}

func TestBlankGUIDCapacityRequalificationAndRepair(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	const loc = "https://media.example/recording.mp3"
	const publisher = "https://publisher.example/series.xml"
	body := `<rss><channel><title>Series</title><item><guid>  </guid><title>Recording</title><pubDate>Mon, 05 Jan 2026 10:00:00 GMT</pubDate><enclosure url="` + loc + `"/></item></channel></rss>`
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "media.example" {
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		}
		return syntheticResponse(req, []byte(body), "application/rss+xml"), nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, publisher)
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	var p feedControl
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		var e error
		p, e = loadFeedControl(ctx, tx, id)
		if e != nil {
			return e
		}
		_, e = tx.ExecContext(ctx, `UPDATE episodes SET phase='held',error_code='unqualified-media' WHERE episode_id=?`, j.id)
		return e
	}))
	catMust(t, inventoryPodcastClaims(ctx, r, id))
	scope := feedScope{requested: p.locator, effective: p.effective, source: p.source, generation: p.generation}
	feed, _, _, e := fetchScopedCatalogueSnapshot(client, publisher, FeedValidators{})
	catMust(t, e)
	catMust(t, prepareBlankGUIDs(ctx, r.catalogue, id, feed, false))
	catMust(t, revalidateCapacityLimitedFeed(ctx, r.catalogue, id, scope, feed))
	catMust(t, requalifyCapacityLimited(ctx, r, schedulerJob{slug: id, episode: j.id}, scope, feed))
	next, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	if next.id != j.id || next.ep.EnclosureURL != loc {
		t.Fatal("wrong requalification authority")
	}
	catMust(t, ingestCatalogueEpisode(ctx, r, client, next))
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	v, e := loadVerificationTarget(ctx, r.catalogue, id, j.id)
	catMust(t, e)
	assertUpgradeBytes(t, filepath.Join(media, v.folder, v.name), raw)
	repair, _, e := loadUpstreamRepairJob(ctx, r.catalogue, id, j.id)
	catMust(t, e)
	if repair.id != j.id || repair.ep.IdentityKind != "locator" || repair.ep.EnclosureURL != loc {
		t.Fatal("wrong repair authority")
	}
	catalogueCount(t, r.catalogue, "episodes", 1)
}
