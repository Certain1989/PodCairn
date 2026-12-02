package podcairn

import (
	"context"
	"database/sql"
	"testing"
)

// The historical production ceiling is now a regression boundary only.
const maxCompactIdentities = 200000

func TestCompactIdentityBeyondHistoricalLimit(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	first := sampleItem("synthetic-identity-scale", "Original title", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/first")
	conflict := first
	conflict.Title = "Conflicting title"
	third := first
	third.Title = "Third observation"
	other := sampleItem("synthetic-distinct-identity", "Unrelated episode", "Tue, 06 Jan 2026 00:00:00 GMT", "https://example.invalid/other")
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		// Fill the former compact-record capacity with actual persisted rows.
		if _, e := tx.Exec(`WITH RECURSIVE seq(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM seq WHERE x<?) INSERT INTO identity_overflow SELECT ?,printf('%064x',x),printf('%064x',x),'','',0,0,0,1 FROM seq`, maxCompactIdentities, testPodcastID); e != nil {
			return e
		}
		for _, item := range []RSSItem{first, conflict} {
			if e := insertFeedObservation(ctx, tx, testPodcastID, "", 0, "conflict", "identity-conflict", item); e != nil {
				return e
			}
		}
		return nil
	}))
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(first, third, other)))
	catalogueCount(t, r.catalogue, "identity_overflow", maxCompactIdentities+1)
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var held, unrelated, retained bool
		var rawCount int
		if e := q.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM episodes WHERE podcast_id=? AND guid=?), EXISTS(SELECT 1 FROM episodes WHERE podcast_id=? AND guid=? AND phase='pending'), EXISTS(SELECT 1 FROM identity_overflow WHERE podcast_id=? AND identity_sha256=?), (SELECT count(*) FROM observations WHERE podcast_id=? AND identity_guid=?)`, testPodcastID, first.GUID, testPodcastID, other.GUID, testPodcastID, compactIdentity(first.GUID, "", false), testPodcastID, first.GUID).Scan(&held, &unrelated, &retained, &rawCount); e != nil {
			return e
		}
		if !held || !unrelated || !retained || rawCount != 2 {
			t.Fatalf("compact growth lost conflict evidence or blocked unrelated work: held=%v unrelated=%v retained=%v raw=%d", held, unrelated, retained, rawCount)
		}
		return nil
	}))
	// Even a subsequent singleton matching one witness cannot discard the
	// conflicting raw evidence or allocate the historically ambiguous identity.
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), feedWith(first, other)))
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var held bool
		if e := q.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM episodes WHERE podcast_id=? AND guid=?)`, testPodcastID, first.GUID).Scan(&held); e != nil {
			return e
		}
		if !held {
			t.Fatal("singleton bypassed historical conflict")
		}
		return nil
	}))
}
