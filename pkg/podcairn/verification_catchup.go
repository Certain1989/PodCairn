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
	for at.class < verificationClassCount {
		var query string
		switch at.class {
		case verificationClassAudio:
			query = `SELECT podcast_id,episode_id FROM episodes INDEXED BY episode_operational_unchecked WHERE phase='archived' AND (verification_status!='verified' OR checked_at IS NULL) AND (checked_at IS NULL OR verification_status ` + unreadStatusSQL + ` AND checked_at NOT BETWEEN ?2 AND ?3) AND ` + unheldSQL("episodes.podcast_id") + ` AND episode_id>?1 ORDER BY episode_id LIMIT 1`
		case verificationClassCover:
			query = `SELECT podcast_id,podcast_id FROM artwork_evidence WHERE (checked_at IS NULL OR verification_status ` + unreadStatusSQL + ` AND checked_at NOT BETWEEN ?2 AND ?3) AND ` + unheldSQL("artwork_evidence.podcast_id") + ` AND podcast_id>?1 ORDER BY podcast_id LIMIT 1`
		case verificationClassCompanion:
			query = `SELECT podcast_id,asset_id FROM companion_assets a WHERE state='retained' AND asset_id>?1 AND NOT EXISTS(SELECT 1 FROM companion_verifications v WHERE v.asset_id=a.asset_id) AND NOT EXISTS(SELECT 1 FROM companion_file_observations f WHERE f.asset_id=a.asset_id AND NOT (f.status ` + unreadStatusSQL + ` AND f.checked_at NOT BETWEEN ?2 AND ?3)) ORDER BY asset_id LIMIT 1`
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
		if r.rechecks.waits(key, now) {
			continue
		}
		var status string
		var n int64
		switch at.class {
		case verificationClassAudio:
			status, n, e = verifyCatalogueEpisode(ctx, r, podcast, id, maxEpisodeBytes)
		case verificationClassCover:
			status, n, e = verifyOwnedCover(ctx, r, podcast, maxCoverBytes)
		case verificationClassCompanion:
			status, n, e = verifyCompanion(ctx, r, podcast, id, maxRetainedCompanionBytes)
		}
		switch {
		case ctx.Err() != nil || errors.Is(e, errWriterBusy):
		case e != nil:
			slog.Warn("a file could not be verified", "reason", failureReason(e), "podcast", publicID(podcast), "kind", verificationKinds[at.class])
			r.rechecks.add(key, time.Now())
		case status == "held" && n > 0:
			r.rechecks.add(key, time.Now())
		default:
			r.rechecks.end(key)
		}
		return at, e
	}
	at.done = true
	return at, nil
}
