package podcairn

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
)

func TestPrivateLocatorRetentionBeyondHistoricalLimits(t *testing.T) {
	ctx, closeMetadata := withMetadataScope(context.Background())
	defer closeMetadata()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	// Use real stored rows, beyond both former aggregate boundaries.
	const n = 200001
	const oldBytes = 64 << 20
	prefix := "https://example.invalid/synthetic/" + strings.Repeat("a", 340)
	first := prefix + fmt.Sprintf("%08x", 1)
	late := "https://example.invalid/synthetic/latest?token=synthetic-late-credential"
	afterRestriction := "https://example.invalid/synthetic/after-restriction"
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`WITH RECURSIVE seq(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM seq WHERE x<?) INSERT INTO private_locators SELECT ?,?||printf('%08x',x) FROM seq`, n, testPodcastID, prefix)
		return e
	}))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return retainPrivateLocators(ctx, tx, testPodcastID, map[string]bool{first: true, late: true})
	}))
	catMust(t, r.catalogue.read(ctx, func(conn *sql.Conn) error {
		var count int
		var size int64
		var seen, restricted bool
		if e := conn.QueryRowContext(ctx, `SELECT count(*),sum(length(CAST(value AS BLOB))) FROM private_locators WHERE podcast_id=?`, testPodcastID).Scan(&count, &size); e != nil {
			return e
		}
		if count != n+1 || size <= oldBytes {
			t.Fatalf("history count/bytes: %d / %d", count, size)
		}
		if e := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM private_locators WHERE podcast_id=? AND value=?)`, testPodcastID, late).Scan(&seen); e != nil {
			return e
		}
		restricted, e := contextRestricted(ctx, conn, testPodcastID)
		if e != nil {
			return e
		}
		if !seen || restricted {
			t.Fatal("complete known evidence lost or marked durably incomplete")
		}
		// Complete retained evidence must remain usable for presentation,
		// without missing either early or late private locator components.
		m, e := catalogueMeta(ctx, conn, testPodcastID)
		if e != nil {
			return e
		}
		if e = classifyCatalogue(ctx, conn, testPodcastID, &m); e != nil {
			return e
		}
		if !m.metadataClassified || m.MetadataContextRestricted || m.metadataIndex == nil || publicText(&m, "Publisher", "Podcast") != "Publisher" {
			t.Fatal("complete large history did not qualify")
		}
		for _, secret := range []string{strings.TrimPrefix(first, "https://example.invalid/synthetic/"), "synthetic-late-credential"} {
			if publicText(&m, secret, "held") != "held" {
				t.Fatal("incomplete redaction context")
			}
		}
		if !metadataKnownURL(ctx, &m, "example.invalid/synthetic/latest") {
			t.Fatal("missing private source URL")
		}
		// The fixed-label projection must compare the same complete evidence
		// without constructing a second reusable index.
		candidate := m
		candidate.Title, candidate.Author = "Publisher", "synthetic-late-credential"
		projected, e := cataloguePublicMeta(ctx, conn, testPodcastID, &candidate)
		if e != nil {
			return e
		}
		if projected.Title != "Publisher" || projected.Author != "" || candidate.metadataClassified || candidate.metadataIndex != nil {
			t.Fatal("large-history label projection differs from full classifier")
		}
		return nil
	}))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if e := restrictMediaContext(ctx, tx, testPodcastID, "interrupted-context"); e != nil {
			return e
		}
		return retainPrivateLocators(ctx, tx, testPodcastID, map[string]bool{afterRestriction: true})
	}))
	catMust(t, r.catalogue.read(ctx, func(conn *sql.Conn) error {
		var seen bool
		if e := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM private_locators WHERE podcast_id=? AND value=?)`, testPodcastID, afterRestriction).Scan(&seen); e != nil {
			return e
		}
		restricted, e := contextRestricted(ctx, conn, testPodcastID)
		if e != nil {
			return e
		}
		if seen || !restricted {
			t.Fatal("restricted-context retention policy changed")
		}
		var count int
		if e := conn.QueryRowContext(ctx, `SELECT count(*) FROM private_locators WHERE podcast_id=?`, testPodcastID).Scan(&count); e != nil {
			return e
		}
		if count != n+1 {
			t.Fatal("previously retained history changed", count)
		}
		return nil
	}))
}
