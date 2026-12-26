package podcairn

import (
	"database/sql"
	"fmt"
	"slices"
	"testing"
	"time"
)

// The indexed joins must preserve the union view's selection, including
// NULL (never checked), timestamp zero, ties, strict cutoffs and the extra
// row used to detect partial coverage. Include audio and both observation
// kinds, show-level material, unrelated history and an unretained asset.
func TestVerificationQueueObservationJoins(t *testing.T) {
	ctx := t.Context()
	r, _ := rssScaleArchive(t, 3, 1)
	c := r.catalogue
	episode := fmt.Sprintf("%032x", 1)
	other := fmt.Sprintf("%032x", 99)
	body := []byte("Synthetic note")
	hash := catalogueDigest(body)
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`INSERT INTO podcasts(podcast_id,folder_name,folder_claim_key,source_url) VALUES(?,'Second','second','https://example.invalid/second')`, other); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO folder_claims VALUES('second','Second',?,'owned')`, other); e != nil {
			return e
		}
		if _, e := tx.Exec(`UPDATE episodes SET checked_at=10 WHERE ordinal=2`); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO companion_file_observations SELECT asset_id,sha256,'verified',0 FROM companion_assets WHERE asset_id=?`, fmt.Sprintf("%064x", 1001)); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO companion_file_observations VALUES(?,NULL,'missing',10)`, fmt.Sprintf("%064x", 2001)); e != nil {
			return e
		}
		for i := 0; i < maxVerificationRows+5; i++ {
			id := fmt.Sprintf("%064x", 10000+i)
			podcast := testPodcastID
			var ep any = episode
			if i%7 == 0 {
				ep = nil
			}
			if i%11 == 0 {
				podcast, ep = other, nil
			}
			if _, e := tx.Exec(`INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,source_generation,generation,state,storage_kind,body,sha256) VALUES(?,?,?,'notes','inline:synthetic','text/plain','',0,0,'retained','inline',?,?)`, id, podcast, ep, body, hash); e != nil {
				return e
			}
			if i%4 != 0 {
				if _, e := tx.Exec(`INSERT INTO companion_verifications VALUES(?,?,?,'verified',?)`, id, hash, hash, 10*(i%3)); e != nil {
					return e
				}
			}
		}
		_, e := tx.Exec(`INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,source_generation,generation,state) VALUES(?,?,?,'transcript','https://example.invalid/pending','text/plain','',0,0,'pending')`, fmt.Sprintf("%064x", 99999), testPodcastID, episode)
		return e
	}))
	catMust(t, c.fullIntegrity(ctx))
	for _, scope := range []struct{ podcast, episode string }{{"", ""}, {testPodcastID, ""}, {testPodcastID, episode}, {other, ""}, {other, episode}, {testPodcastID, fmt.Sprintf("%032x", 3)}, {testPodcastID, fmt.Sprintf("%032x", 99)}} {
		var want []mixedVerificationRow
		catMust(t, c.read(ctx, func(q *sql.Conn) error {
			rows, e := q.QueryContext(ctx, `SELECT kind,id FROM (SELECT 'audio' AS kind,episode_id AS id,checked_at FROM episodes WHERE podcast_id=? AND phase='archived' AND (?='' OR episode_id=?) UNION ALL SELECT 'companion',a.asset_id,v.checked_at FROM companion_assets a LEFT JOIN companion_all_verifications v ON v.asset_id=a.asset_id WHERE a.podcast_id=? AND a.state='retained' AND (?='' OR a.episode_id=?)) ORDER BY checked_at IS NOT NULL,checked_at,id,kind LIMIT ?`, scope.podcast, scope.episode, scope.episode, scope.podcast, scope.episode, scope.episode, maxVerificationRows+1)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var v mixedVerificationRow
				if e = rows.Scan(&v.kind, &v.id); e != nil {
					return e
				}
				want = append(want, v)
			}
			return rows.Err()
		}))
		got, e := mixedVerificationRows(ctx, c, scope.podcast, scope.episode, time.Time{})
		catMust(t, e)
		if !slices.Equal(got, want) {
			t.Fatalf("manual scope=%+v: got %v want %v", scope, got, want)
		}
	}
	all, e := mixedVerificationRows(ctx, c, testPodcastID, "", time.Time{})
	catMust(t, e)
	if len(all) != maxVerificationRows+1 || all[0] != (mixedVerificationRow{"companion", fmt.Sprintf("%064x", 3001)}) || !slices.Contains(all, mixedVerificationRow{"audio", episode}) {
		t.Fatalf("manual partial or oldest-first control: %v", all)
	}
}
