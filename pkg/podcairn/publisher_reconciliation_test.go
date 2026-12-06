package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func reconciliationFixture(t *testing.T, n int) (*archiveRoots, []RSSItem) {
	t.Helper()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	ctx := context.Background()
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`DELETE FROM episodes WHERE podcast_id=?`, testPodcastID)
		return e
	}))
	items := make([]RSSItem, n)
	for i := range items {
		items[i] = sampleItem(fmt.Sprintf("original-%d", i), fmt.Sprintf("Recording %d", i), time.Date(2026, 1, 1, 0, 0, i, 0, time.UTC).Format(time.RFC1123Z), fmt.Sprintf("https://example.invalid/original/%d.mp3", i))
		items[i].Enclosure.Length = fmt.Sprint(1000 + i%31)
	}
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(items...)))
	return r, items
}

func regeneratedItems(items []RSSItem, prefix string, changedLocator bool) []RSSItem {
	out := append([]RSSItem(nil), items...)
	for i := range out {
		out[i].GUID = fmt.Sprintf("%s-%d", prefix, i)
		if changedLocator {
			out[i].Enclosure.URL = fmt.Sprintf("https://example.invalid/%s/%d.mp3", prefix, i)
		}
	}
	return out
}

func reconciliationProposal(t *testing.T, r *archiveRoots, podcast, locator string, feed *RSSFeed) (feedScope, reconciliationPlan, *reconciliationConfirmation) {
	t.Helper()
	ctx := context.Background()
	var scope feedScope
	var plan reconciliationPlan
	var confirmation reconciliationConfirmation
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		p, e := loadFeedControl(ctx, q, podcast)
		if e != nil {
			return e
		}
		scope = feedScope{requested: locator, effective: locator, source: p.source, generation: p.generation}
		if p.locator != locator {
			scope.source++
			scope.generation++
		}
		var hash string
		plan, hash, e = publisherReconciliationPlan(ctx, q, podcast, p, scope, feed)
		confirmation = reconciliationConfirmation{original: p.locator, source: p.source, generation: p.generation, snapshot: hash, proposal: reconciliationDigest(plan), mappings: true}
		return e
	}))
	return scope, plan, &confirmation
}

func TestPublisherReconciliationBulkLifecycle(t *testing.T) {
	ctx := context.Background()
	r, items := reconciliationFixture(t, 100)
	migrated := regeneratedItems(items, "replacement", true)
	fresh := sampleItem("genuinely-new", "New recording", "Mon, 02 Feb 2026 00:00:00 GMT", "https://example.invalid/new.mp3")
	feed := feedWith(append(migrated, fresh)...)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), feed))
	catalogueCount(t, r.catalogue, "episodes", 101)
	catalogueCount(t, r.catalogue, "publisher_deferrals", 100)
	catalogueCount(t, r.catalogue, "publisher_identity_links", 0)
	job, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	if job.ep.EnclosureURL != fresh.Enclosure.URL {
		t.Fatal("old absent work escaped deferral")
	}
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(2), feed))
	catalogueCount(t, r.catalogue, "publisher_deferral_witnesses", 100)
	scope, plan, confirm := reconciliationProposal(t, r, testPodcastID, "https://example.invalid/feed", feed)
	if plan.proposed != 100 || plan.ambiguous != 0 {
		t.Fatalf("unexpected plan %+v", plan)
	}
	bad := *confirm
	bad.proposal = catalogueDigest([]byte("synthetic stale proposal"))
	if e = commitCatalogueFeedReconciled(ctx, r.catalogue, testPodcastID, scope, feed, nil, &bad); !errors.Is(e, errStaleReconciliation) {
		t.Fatal("tampered preview accepted", e)
	}
	catalogueCount(t, r.catalogue, "publisher_identity_links", 0)
	catalogueCount(t, r.catalogue, "publisher_deferrals", 100)
	catMust(t, commitCatalogueFeedReconciled(ctx, r.catalogue, testPodcastID, scope, feed, nil, confirm))
	catalogueCount(t, r.catalogue, "episodes", 101)
	catalogueCount(t, r.catalogue, "publisher_identity_links", 100)
	catalogueCount(t, r.catalogue, "publisher_deferrals", 0)
	if e = commitCatalogueFeedReconciled(ctx, r.catalogue, testPodcastID, scope, feed, nil, confirm); !errors.Is(e, errStaleReconciliation) {
		t.Fatal("replay accepted", e)
	}
	job, e = nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	if job.ep.EnclosureURL != migrated[0].Enclosure.URL {
		t.Fatal("confirmed pending locator not updated")
	}
	// Reversion to the original keys keeps the same IDs and original evidence.
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(3), feedWith(items...)))
	catalogueCount(t, r.catalogue, "episodes", 101)
	// Simultaneous old/new keys cannot both authorize the same local episode.
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(4), feedWith(items[0], migrated[0])))
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var n int
		return q.QueryRowContext(ctx, `SELECT count(*) FROM episodes WHERE guid=? AND phase='held' AND error_code='identity-conflict'`, items[0].GUID).Scan(&n)
	}))
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(5), feedWith(items[0], migrated[0])))
	var held int
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT count(*) FROM episodes WHERE guid=? AND phase='held' AND error_code='identity-conflict'`, items[0].GUID).Scan(&held)
	}))
	if held != 1 {
		t.Fatal("quiet poll cleared competing identity")
	}
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(5), feedWith(items[0])))
	catMust(t, r.catalogue.fullIntegrity(ctx))
	// Logical stream contains confirmed associations, not a reconstruction
	// from the latest publisher snapshot.
	var stream, roundtrip bytes.Buffer
	catMust(t, exportLogical(ctx, r.catalogue, &stream))
	d, err := openAbsoluteDir(privateTestDir(t, filepath.Join(t.TempDir(), "config")))
	catMust(t, err)
	defer d.Close()
	c, err := initCatalogueVersion(ctx, d, r.id, r.permissions, catalogueVersion)
	catMust(t, err)
	defer c.Close()
	catMust(t, importLogical(ctx, c, bytes.NewReader(stream.Bytes())))
	catMust(t, exportLogical(ctx, c, &roundtrip))
	if !bytes.Equal(stream.Bytes(), roundtrip.Bytes()) {
		t.Fatal("logical restore lost reconciliation evidence")
	}
}

func TestPublisherReconciliationContradictionAndDistinct(t *testing.T) {
	ctx := context.Background()
	r, items := reconciliationFixture(t, 1)
	alias := regeneratedItems(items, "replacement", false)[0]
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), feedWith(alias)))
	catalogueCount(t, r.catalogue, "publisher_deferrals", 1)
	if _, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID); !errors.Is(e, sql.ErrNoRows) {
		t.Fatal("deferred old work selectable", e)
	}
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(2), feedWith()))
	catalogueCount(t, r.catalogue, "publisher_deferrals", 1)
	if _, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID); !errors.Is(e, sql.ErrNoRows) {
		t.Fatal("withdrawal released disputed job", e)
	}
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(3), feedWith(items[0])))
	_, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	contradiction := alias
	contradiction.Title = "Different recording"
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(4), feedWith(contradiction)))
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(5), feedWith(alias)))
	feed := feedWith(alias)
	scope, plan, confirm := reconciliationProposal(t, r, testPodcastID, "https://example.invalid/feed", feed)
	if plan.proposed != 0 || plan.ambiguous != 1 {
		t.Fatal("prior contradictory witness forgotten")
	}
	confirm.mappings = false
	confirm.distinct = map[string]bool{reconciliationEntryID(plan.entries[plan.order[0]]): true}
	catMust(t, commitCatalogueFeedReconciled(ctx, r.catalogue, testPodcastID, scope, feed, nil, confirm))
	catalogueCount(t, r.catalogue, "episodes", 2)
	catalogueCount(t, r.catalogue, "publisher_deferrals", 0)
	catalogueCount(t, r.catalogue, "publisher_identity_links", 0)
}

func TestPublisherReconciliationProspectiveRotation(t *testing.T) {
	ctx := context.Background()
	r, items := reconciliationFixture(t, 12)
	feed := feedWith(regeneratedItems(items, "relocated", true)...)
	const target = "https://example.invalid/relocated-feed"
	scope, plan, confirm := reconciliationProposal(t, r, testPodcastID, target, feed)
	if plan.proposed != 12 {
		t.Fatal("missing prospective mappings", plan.proposed)
	}
	before, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	bad := *confirm
	bad.proposal = catalogueDigest([]byte("wrong proposal"))
	if e = commitCatalogueFeedReconciled(ctx, r.catalogue, testPodcastID, scope, feed, nil, &bad); !errors.Is(e, errStaleReconciliation) {
		t.Fatal(e)
	}
	after, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	if before.FeedURL != after.FeedURL || before.Generation != after.Generation || before.SourceGeneration != after.SourceGeneration {
		t.Fatal("failed prospective confirmation changed source")
	}
	catMust(t, commitCatalogueFeedReconciled(ctx, r.catalogue, testPodcastID, scope, feed, nil, confirm))
	catalogueCount(t, r.catalogue, "episodes", 12)
	catalogueCount(t, r.catalogue, "publisher_identity_links", 12)
	after, e = loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	if after.FeedURL != target || after.SourceGeneration != before.SourceGeneration+1 || after.Generation != before.Generation+2 {
		t.Fatal("rotation was not atomic", after.Generation, after.SourceGeneration)
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
}

// Verify the production seeks against the admitted schema, including the
// bounded union of independent witnesses and the scoped historical keys.
func TestPublisherReconciliationScopedPlans(t *testing.T) {
	ctx := context.Background()
	r, items := reconciliationFixture(t, 12)
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		check := func(query string, args []any, indexes ...string) error {
			rows, e := q.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
			if e != nil {
				return e
			}
			defer rows.Close()
			var details []string
			for rows.Next() {
				var id, parent, unused int
				var detail string
				if e = rows.Scan(&id, &parent, &unused, &detail); e != nil {
					return e
				}
				details = append(details, detail)
				t.Log(detail)
				if strings.HasPrefix(detail, "SCAN e") || strings.HasPrefix(detail, "SCAN episodes") || strings.HasPrefix(detail, "SCAN l") || strings.HasPrefix(detail, "SCAN publisher_") {
					t.Fatal("unbounded history scan", detail)
				}
			}
			for _, index := range indexes {
				if !strings.Contains(strings.Join(details, "\n"), index) {
					t.Fatalf("missing scoped seek %q", index)
				}
			}
			return rows.Err()
		}
		if e := check(feedIdentitySeek("guid"), []any{testPodcastID, items[0].GUID, "guid"}, "(podcast_id=? AND guid=?)", "(podcast_id=? AND kind=? AND value=?)"); e != nil {
			return e
		}
		if e := check(feedIdentitySeek("locator"), []any{testPodcastID, items[0].Enclosure.URL, "locator"}, "episode_locator", "(podcast_id=? AND kind=? AND value=?)"); e != nil {
			return e
		}
		return check(reconciliationWitnessSeek, []any{testPodcastID, items[0].Enclosure.URL, dbTime(ParsePubDate(items[0].PubDate)), dbSubms(ParsePubDate(items[0].PubDate)), items[0].Title}, "episode_reconciliation_locator", "episode_reconciliation_current_locator", "publisher_identity_locator", "episode_reconciliation_date", "(podcast_id=? AND locator=? AND episode_id=?)")
	}))
}
