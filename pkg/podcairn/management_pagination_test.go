package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestEpisodeKeysetDateBoundaries(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	other, empty := strings.Repeat("a", 32), strings.Repeat("b", 32)
	foreign := strings.Repeat("c", 32)
	const n = 727
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		for _, id := range []string{other, empty} {
			if _, e := tx.Exec(`INSERT INTO podcasts(podcast_id,folder_name,folder_claim_key,source_url,next_ordinal) VALUES(?,?,?,'https://example.invalid/other',2)`, id, id, id); e != nil {
				return e
			}
			if _, e := tx.Exec(`INSERT INTO folder_claims VALUES(?,?,?,'owned')`, id, id, id); e != nil {
				return e
			}
		}
		if _, e := tx.Exec(`INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,phase,ordinal) VALUES(?,?,1767225600000,'guid','foreign','Foreign','pending',1)`, foreign, other); e != nil {
			return e
		}
		if _, e := tx.Exec(`UPDATE podcasts SET next_ordinal=? WHERE podcast_id=?`, n+2, testPodcastID); e != nil {
			return e
		}
		// Long ties, an exact minimum supported date, and a long undated
		// group. Sub-millisecond data must not change existing ID tie order.
		_, e := tx.Exec(`WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<?) INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,title,published,published_subms,phase,ordinal) SELECT printf('%032x',i+100),?,1767225600000,'guid',printf('episode-%d',i),'Episode','Episode',CASE WHEN i<=87 THEN 1767225600001 WHEN i<=398 THEN 1767225600000 WHEN i<=411 THEN -62167219200000 ELSE NULL END,CASE WHEN i<=411 THEN (i*997)%1000000 ELSE 0 END,CASE WHEN i%4=0 THEN 'skipped' ELSE 'pending' END,i+1 FROM seq`, n, testPodcastID)
		return e
	}))
	var expected []string
	catMust(t, c.read(ctx, func(q *sql.Conn) error {
		rows, e := q.QueryContext(ctx, `SELECT episode_id FROM episodes WHERE podcast_id=? ORDER BY coalesce(published,-62167219200001) DESC,episode_id`, testPodcastID)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if e = rows.Scan(&id); e != nil {
				return e
			}
			expected = append(expected, id)
		}
		return rows.Err()
	}))
	if len(expected) != n+1 {
		t.Fatal("wrong fixture size")
	}
	check := func(start int) {
		t.Helper()
		var after, previous, next string
		if start > 0 {
			after = expected[start-1]
		}
		if start > episodePageSize {
			previous = expected[start-episodePageSize-1]
		}
		end := min(start+episodePageSize, len(expected))
		if end < len(expected) {
			next = expected[end-1]
		}
		page, e := summarizeCataloguePage(ctx, c, testPodcastID, true, after)
		catMust(t, e)
		var ids []string
		for _, row := range page.rows {
			ids = append(ids, row.InspectionID)
		}
		if !slices.Equal(ids, expected[start:end]) || page.previous != previous || page.next != next || page.total != len(expected) {
			t.Fatalf("page at %d: %d rows, previous=%q, next=%q, total=%d", start, len(ids), page.previous, page.next, page.total)
		}
	}
	for start := 0; start < len(expected); start += episodePageSize {
		check(start)
	}
	// Arbitrary valid cursors, exact date boundaries, and end-of-history.
	for _, start := range []int{1, 87, 99, 100, 101, 187, 398, 411, 511, len(expected) - 1, len(expected)} {
		check(start)
	}
	for _, after := range []string{foreign, strings.Repeat("f", 32), "invalid"} {
		if _, e := summarizeCataloguePage(ctx, c, testPodcastID, true, after); !errors.Is(e, errSettings) {
			t.Fatalf("invalid or foreign cursor admitted: %v", e)
		}
	}
	page, e := summarizeCataloguePage(ctx, c, empty, true, "")
	catMust(t, e)
	if page.total != 0 || len(page.rows) != 0 || page.previous != "" || page.next != "" {
		t.Fatal("empty archive has a continuation")
	}
	catMust(t, c.fullIntegrity(ctx))
}
