package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const maxCompanionVerificationRows = 16

// Verify retained bytes independently of audio, including material without an
// archived episode. Existing digests are never changed by an observation.
func verifyCompanion(ctx context.Context, r *archiveRoots, podcast, asset string, remaining int64) (string, int64, error) {
	return verifyCompanionWithSchedule(ctx, r, podcast, asset, remaining, false, nil)
}

func verifyCompanionScheduled(ctx context.Context, r *archiveRoots, podcast, asset string, remaining int64, file bool, cursor *verificationScheduleCursor) (string, int64, error) {
	return verifyCompanionWithSchedule(ctx, r, podcast, asset, remaining, file, cursor)
}

func verifyCompanionWithSchedule(ctx context.Context, r *archiveRoots, podcast, asset string, remaining int64, fileOnly bool, cursor *verificationScheduleCursor) (string, int64, error) {
	unlock, ok := tryLockPodcast(podcast)
	if !ok {
		return "", 0, errWriterBusy
	}
	defer unlock()

	v, e := companionClaim(ctx, r.catalogue, podcast, asset)
	if e == nil {
		return verifyCompanionFileWithSchedule(ctx, r, v, remaining, cursor)
	}
	if fileOnly || !errors.Is(e, sql.ErrNoRows) {
		return "", 0, e
	}

	var body []byte
	var hash string
	var size int64
	e = r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT CASE WHEN length(body)<=? THEN body END,sha256,length(body) FROM companion_assets WHERE asset_id=? AND podcast_id=? AND state='retained' AND storage_kind='inline'`, remaining, asset, podcast).Scan(&body, &hash, &size)
	})
	if e != nil {
		return "", 0, e
	}
	if size > remaining {
		return "", 0, errVerificationDeferred
	}
	if size < 0 || size > maxInlineCompanionBytes || int64(len(body)) != size {
		return "", 0, errCatalogue
	}
	observed := catalogueDigest(body)
	if cursor != nil {
		cursor.observed(size)
	}
	if ctx.Err() != nil {
		return "", size, ctx.Err()
	}
	status := "verified"
	if observed != hash {
		status = "mismatch"
	}
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		// The WHERE clause also guards against an unexpected concurrent change
		// between the copied BLOB and the result transaction.
		if err := exactlyOne(tx.ExecContext(ctx, `INSERT INTO companion_verifications(asset_id,baseline_sha256,observed_sha256,status,checked_at) SELECT asset_id,sha256,?,?,? FROM companion_assets WHERE asset_id=? AND podcast_id=? AND state='retained' AND storage_kind='inline' AND sha256=? AND body=? ON CONFLICT(asset_id) DO UPDATE SET baseline_sha256=excluded.baseline_sha256,observed_sha256=excluded.observed_sha256,status=excluded.status,checked_at=excluded.checked_at`, observed, status, time.Now().UnixMilli(), asset, podcast, hash, body)); err != nil {
			return err
		}
		if cursor != nil {
			return advanceScheduledVerificationCursor(ctx, tx, *cursor)
		}
		return nil
	})
	return status, size, e
}

type companionVerificationRow struct{ podcast, asset, kind string }

// The canonical invariants prohibit an inline verification for a retained
// file, and both observation tables have unique asset keys. Joining each
// directly avoids materializing observations from unrelated podcasts.
func companionVerificationRows(ctx context.Context, c *catalogue, podcast, episode string, olderThan time.Time) ([]companionVerificationRow, error) {
	var rows []companionVerificationRow
	e := c.read(ctx, func(q *sql.Conn) error {
		rs, e := q.QueryContext(ctx, `SELECT podcast_id,asset_id,kind FROM (
			SELECT a.podcast_id,a.asset_id,'companion' AS kind,coalesce(v.checked_at,f.checked_at) AS checked_at FROM companion_assets a LEFT JOIN companion_verifications v ON v.asset_id=a.asset_id LEFT JOIN companion_file_observations f ON f.asset_id=a.asset_id WHERE a.state='retained' AND (?1='' OR a.podcast_id=?1) AND (?2='' OR a.episode_id=?2) AND (?3 IS NULL OR coalesce(v.checked_at,f.checked_at) IS NULL OR coalesce(v.checked_at,f.checked_at)<?3)
			UNION ALL SELECT a.podcast_id,a.podcast_id,'cover',a.checked_at FROM artwork_evidence a WHERE (?1='' OR a.podcast_id=?1) AND ?2='' AND (?3 IS NULL OR a.checked_at IS NULL OR a.checked_at<?3)) ORDER BY checked_at IS NOT NULL,checked_at,asset_id,kind LIMIT ?4`, podcast, episode, verificationCutoff(olderThan), maxCompanionVerificationRows+1)
		if e != nil {
			return e
		}
		defer rs.Close()
		for rs.Next() {
			var v companionVerificationRow
			if e = rs.Scan(&v.podcast, &v.asset, &v.kind); e != nil {
				return e
			}
			rows = append(rows, v)
		}
		return rs.Err()
	})
	return rows, e
}
func verificationCutoff(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return catalogueDeadline(t)
}

// A bounded oldest-first pass. Use the same byte budget as audio verification;
// an incomplete pass never marks unchecked assets as verified.
func verifyCompanionPass(ctx context.Context, r *archiveRoots, rows []companionVerificationRow, remaining int64, yield func() bool) (observed, damaged int, consumed int64, partial bool, err error) {
	partial = len(rows) > maxCompanionVerificationRows
	for _, v := range rows[:min(len(rows), maxCompanionVerificationRows)] {
		if yield != nil && yield() {
			return observed, damaged, consumed, true, nil
		}
		var status string
		var n int64
		var e error
		if v.kind == "cover" {
			status, n, e = verifyOwnedCover(ctx, r, v.podcast, remaining-consumed)
		} else {
			status, n, e = verifyCompanion(ctx, r, v.podcast, v.asset, remaining-consumed)
		}
		consumed += n
		if errors.Is(e, errVerificationDeferred) {
			return observed, damaged, consumed, true, nil
		}
		if e != nil {
			return observed, damaged, consumed, true, e
		}
		observed++
		if status != "verified" {
			damaged++
		}
	}
	return
}

type mixedVerificationRow struct{ kind, id string }

const mixedVerificationSQL = `SELECT 'audio' AS kind,episode_id AS id,checked_at,verification_status AS status FROM episodes WHERE podcast_id=?1 AND phase='archived' AND (?2='' OR episode_id=?2)
UNION ALL SELECT 'companion',a.asset_id,coalesce(v.checked_at,f.checked_at),coalesce(v.status,f.status,'') FROM companion_assets a LEFT JOIN companion_verifications v ON v.asset_id=a.asset_id LEFT JOIN companion_file_observations f ON f.asset_id=a.asset_id WHERE a.podcast_id=?1 AND a.state='retained' AND (?2='' OR a.episode_id=?2)
UNION ALL SELECT 'cover',podcast_id,checked_at,verification_status FROM artwork_evidence WHERE podcast_id=?1 AND ?2=''`

// observedSince reports what is recorded for all material of a manual
// verification observed since it started, and how much there is in total. The
// automatic checks go on between its steps and may observe some of it first, so
// the records count, not who made them.
func observedSince(ctx context.Context, c *catalogue, podcast, episode string, since time.Time) (report verificationReport, total int, e error) {
	e = c.read(ctx, func(q *sql.Conn) error {
		rows, e := q.QueryContext(ctx, `SELECT kind,status,coalesce(checked_at>=?3,0),count(*) FROM (`+mixedVerificationSQL+`) GROUP BY 1,2,3`, podcast, episode, verificationCutoff(since))
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var kind, status string
			var observed bool
			var n int
			if e = rows.Scan(&kind, &status, &observed, &n); e != nil {
				return e
			}
			total += n
			if observed {
				report.record(kind, status, n)
			}
		}
		return rows.Err()
	})
	return report, total, e
}

// before limits the selection to material not observed since then; the zero
// time selects everything.
func mixedVerificationRows(ctx context.Context, c *catalogue, podcast, episode string, before time.Time) ([]mixedVerificationRow, error) {
	var rows []mixedVerificationRow
	e := c.read(ctx, func(q *sql.Conn) error {
		rs, e := q.QueryContext(ctx, `SELECT kind,id FROM (`+mixedVerificationSQL+`) WHERE ?4 IS NULL OR checked_at IS NULL OR checked_at<?4 ORDER BY checked_at IS NOT NULL,checked_at,id,kind LIMIT ?3`, podcast, episode, maxVerificationRows+1, verificationCutoff(before))
		if e != nil {
			return e
		}
		defer rs.Close()
		for rs.Next() {
			var v mixedVerificationRow
			if e = rs.Scan(&v.kind, &v.id); e != nil {
				return e
			}
			rows = append(rows, v)
		}
		return rs.Err()
	})
	return rows, e
}

// A manual archive verification selects audio and companions from one oldest-
// first queue. This keeps both kinds progressing within the same byte and row
// budgets, including when a single large audio file needs an isolated pass.
func verifyArchiveMaterial(ctx context.Context, r *archiveRoots, podcast, episode string, before time.Time) (verificationReport, error) {
	report := verificationReport{Status: "complete"}
	if episode != "" && !validRootBinding(episode) {
		return report, errSettings
	}
	rows, e := mixedVerificationRows(ctx, r.catalogue, podcast, episode, before)
	if e != nil {
		return report, e
	}
	if len(rows) == 0 && episode != "" {
		return report, sql.ErrNoRows
	}
	if len(rows) > maxVerificationRows {
		report.Status = "partial"
	}
	for i, v := range rows[:min(len(rows), maxVerificationRows)] {
		remaining := verificationPassBytes - report.Bytes
		var status string
		var n int64
		var e error
		if v.kind == "audio" {
			status, n, e = verifyCatalogueEpisode(ctx, r, podcast, v.id, remaining)
			if errors.Is(e, errVerificationDeferred) && report.Bytes == 0 {
				status, n, e = verifyCatalogueEpisode(ctx, r, podcast, v.id, maxEpisodeBytes)
			}
			if e == nil {
				report.record("audio", status, 1)
			}
		} else if v.kind == "cover" {
			status, n, e = verifyOwnedCover(ctx, r, podcast, remaining)
			if e == nil {
				report.record("cover", status, 1)
			}
		} else {
			status, n, e = verifyCompanion(ctx, r, podcast, v.id, remaining)
			if e == nil {
				report.record("companion", status, 1)
			}
		}
		report.Bytes += n
		if errors.Is(e, errVerificationDeferred) {
			report.Status = "partial"
			break
		}
		if e != nil {
			report.Status = "incomplete"
			return report, e
		}
		if report.Bytes >= verificationPassBytes && i+1 < len(rows) {
			report.Status = "partial"
			break
		}
	}
	if report.Status == "complete" {
		report.settle(episode)
	}
	return report, nil
}
