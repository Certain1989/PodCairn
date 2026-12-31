package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"
)

// New material is verified once soon after it was archived, outside the
// budgets of the regular passes. It uses the media lane only while no
// download is ready, one file at a time, so acquisition always goes first.
const catchUpInterval = time.Minute

// A file that could not be read or clearly assigned, or changed at that moment,
// is out of the feeds and on the Problems page. That says nothing for good about
// it, so it does not wait for the next regular round, which can take weeks.
const unreadRecheck = time.Hour

const unreadStatusSQL = `IN ('unreadable','unstable','unknown','ambiguous')`

// Nothing can be found out about the files of a podcast that is held itself.
func unheldSQL(podcast string) string {
	return `NOT EXISTS(SELECT 1 FROM podcasts h WHERE h.podcast_id=` + podcast + ` AND h.held_reason IS NOT NULL)`
}

type catchUpCursor struct {
	class int // verificationClass…
	id    string
	done  bool // the whole archive was looked through
}

type verificationCatchUp struct {
	next  catchUpCursor
	after time.Time
}

func (c *verificationCatchUp) ready(now time.Time) bool { return !now.Before(c.after) }

// apply moves past the attempted file even after a failure, so that one
// unreadable file cannot keep the lane busy. The next round tries it again.
func (c *verificationCatchUp) apply(next catchUpCursor, err error, now time.Time) {
	if err != nil {
		c.after = now.Add(5 * time.Second)
	}
	c.next = next
	if next.done {
		c.next, c.after = catchUpCursor{}, now.Add(catchUpInterval)
	}
}

// verifyCatchUp verifies the next file that was never verified since it was
// archived, or could not be read the last time. It returns where to continue.
func verifyCatchUp(ctx context.Context, r *archiveRoots, at catchUpCursor) (catchUpCursor, error) {
	now := time.Now()
	inUse := map[string]bool{} // their files have their turn in the next round
	for at.class < verificationClassCount {
		var query string
		switch at.class {
		case verificationClassAudio:
			query = `SELECT podcast_id,episode_id FROM episodes INDEXED BY episode_operational_unchecked WHERE phase='archived' AND (verification_status!='verified' OR checked_at IS NULL) AND (checked_at IS NULL OR verification_status ` + unreadStatusSQL + ` AND checked_at NOT BETWEEN ?2 AND ?3) AND ` + unheldSQL("episodes.podcast_id") + ` AND episode_id>?1 ORDER BY episode_id LIMIT 1`
		case verificationClassCover:
			query = `SELECT podcast_id,podcast_id FROM artwork_evidence WHERE (checked_at IS NULL OR verification_status ` + unreadStatusSQL + ` AND checked_at NOT BETWEEN ?2 AND ?3) AND ` + unheldSQL("artwork_evidence.podcast_id") + ` AND podcast_id>?1 ORDER BY podcast_id LIMIT 1`
		case verificationClassCompanion:
			query = `SELECT podcast_id,asset_id FROM companion_assets a WHERE state='retained' AND ` + unheldSQL("a.podcast_id") + ` AND asset_id>?1 AND NOT EXISTS(SELECT 1 FROM companion_verifications v WHERE v.asset_id=a.asset_id) AND NOT EXISTS(SELECT 1 FROM companion_file_observations f WHERE f.asset_id=a.asset_id AND NOT (f.status ` + unreadStatusSQL + ` AND f.checked_at NOT BETWEEN ?2 AND ?3)) ORDER BY asset_id LIMIT 1`
		}
		var podcast, id string
		e := r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, query, at.id, now.Add(-unreadRecheck).UnixMilli(), now.UnixMilli()).Scan(&podcast, &id)
		})
		if errors.Is(e, sql.ErrNoRows) {
			at = catchUpCursor{class: at.class + 1}
			continue
		}
		if e != nil {
			if !errors.Is(e, errWriterBusy) && ctx.Err() == nil {
				slog.Warn("verification of new files incomplete", "reason", failureReason(e))
			}
			return at, e
		}
		at.id = id
		key := verificationKey{at.class, id}
		if inUse[podcast] || r.leftOut.waits(key) || r.rechecks.waits(key, now) {
			continue
		}
		status, n, e := verifyFile(ctx, r, key, podcast, maxEpisodeBytes)
		if ctx.Err() == nil && errors.Is(e, errPodcastInUse) {
			inUse[podcast] = true
			continue
		}
		if ctx.Err() == nil && !errors.Is(e, errWriterBusy) {
			pauseRecheck(r, key, podcast, status, n, e)
		}
		return at, e
	}
	return verifyLeftOut(ctx, r, at, inUse)
}

// pauseRecheck keeps a file that gave no result from being read again at once.
func pauseRecheck(r *archiveRoots, key verificationKey, podcast, status string, n int64, e error) {
	switch {
	case e != nil:
		slog.Warn("a file could not be verified", "reason", failureReason(e), "podcast", publicID(podcast), "kind", verificationKinds[key.class])
		r.rechecks.add(key, time.Now())
	case status == "held" && n > 0:
		r.rechecks.add(key, time.Now())
	default:
		r.rechecks.end(key)
	}
}

func verifyFile(ctx context.Context, r *archiveRoots, key verificationKey, podcast string, limit int64) (string, int64, error) {
	switch key.class {
	case verificationClassAudio:
		return verifyCatalogueEpisode(ctx, r, podcast, key.id, min(limit, maxEpisodeBytes))
	case verificationClassCover:
		return verifyOwnedCover(ctx, r, podcast, min(limit, maxCoverBytes))
	}
	return verifyCompanion(ctx, r, podcast, key.id, min(limit, maxRetainedCompanionBytes))
}

// verifyLeftOut makes up for one file that a scheduled verification passed over
// because its podcast was in use.
func verifyLeftOut(ctx context.Context, r *archiveRoots, at catchUpCursor, inUse map[string]bool) (catchUpCursor, error) {
	for {
		key, file, ok := r.leftOut.next(inUse, &r.rechecks)
		if !ok {
			at.done = true
			return at, nil
		}
		others, marked := r.leftOut.others(key)
		podcast := file.podcast
		status, n, e := verifyFile(ctx, r, key, podcast, file.size)
		mark := false
		switch {
		case ctx.Err() == nil && errors.Is(e, errPodcastInUse):
			inUse[podcast] = true
			continue
		case ctx.Err() != nil || errors.Is(e, errWriterBusy):
			return at, e
		case errors.Is(e, errVerificationDeferred):
			// It is larger than what was paid for. The next pass that comes to it
			// pays for all of it.
			r.leftOut.tooLarge(key)
			return at, nil
		}
		gone := errors.Is(e, sql.ErrNoRows)
		if !gone {
			pauseRecheck(r, key, podcast, status, n, e)
		}
		switch {
		case e != nil && !gone:
			mark = true
		case status == "held":
			r.leftOut.waited(key)
			return at, nil
		case !marked || others:
			r.leftOut.checked(key)
			return at, nil
		}
		// It is the last one that was left out, or one more.
		if we := r.catalogue.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, `UPDATE archive SET verification_failed=? WHERE singleton=1`, mark)
			return e
		}); we != nil {
			return at, we
		}
		if mark {
			r.leftOut.pass(key)
		} else {
			r.leftOut.checked(key)
		}
		return at, e
	}
}
