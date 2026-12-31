package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// A cover is a derived owned sidecar, not an audio episode or an independent
// original companion. Its immutable publication evidence is also the scope
// for integrity observations. Never acquire new bytes to clear a local fault.
func verifyOwnedCover(ctx context.Context, r *archiveRoots, podcast string, remaining int64) (string, int64, error) {
	return verifyOwnedCoverWithSchedule(ctx, r, podcast, remaining, nil)
}

func verifyOwnedCoverScheduled(ctx context.Context, r *archiveRoots, podcast string, remaining int64, cursor *verificationScheduleCursor) (string, int64, error) {
	return verifyOwnedCoverWithSchedule(ctx, r, podcast, remaining, cursor)
}

func verifyOwnedCoverWithSchedule(ctx context.Context, r *archiveRoots, podcast string, remaining int64, cursor *verificationScheduleCursor) (string, int64, error) {
	unlock, ok := tryLockPodcast(podcast)
	if !ok {
		return "", 0, errPodcastInUse
	}
	defer unlock()
	return verifyOwnedCoverLockedWithSchedule(ctx, r, podcast, remaining, true, cursor)
}

// The caller holds podcast authority (or is an isolated fixture). A stable
// checked observation is performed outside the catalogue transaction; the
// exact baseline and owned path are rechecked before recording the result.
// Acquisition does not write on every successful check of an unchanged cover.
func verifyOwnedCoverLocked(ctx context.Context, r *archiveRoots, podcast string, remaining int64, explicit bool) (string, int64, error) {
	return verifyOwnedCoverLockedWithSchedule(ctx, r, podcast, remaining, explicit, nil)
}

func verifyOwnedCoverLockedWithSchedule(ctx context.Context, r *archiveRoots, podcast string, remaining int64, explicit bool, cursor *verificationScheduleCursor) (string, int64, error) {
	v := verificationTarget{podcast: podcast, origin: "acquired_final"}
	var claim, previous string
	err := r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT p.folder_name,n.exact_name,a.claim_key,a.sha256,a.size,a.verification_status,
			EXISTS(SELECT 1 FROM path_aliases x WHERE x.podcast_id=p.podcast_id AND (x.claim_key=n.claim_key OR x.stem_key=n.stem_key)),
			coalesce(p.held_reason,'') IN ('folder-alias','folder-unavailable') OR NOT EXISTS(SELECT 1 FROM folder_claims f WHERE f.podcast_id=p.podcast_id AND f.exact_name=p.folder_name AND f.reason='owned') OR EXISTS(SELECT 1 FROM folder_aliases f WHERE f.claim_key=p.folder_claim_key) OR EXISTS(SELECT 1 FROM artwork_intents i WHERE i.podcast_id=p.podcast_id) OR EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=p.podcast_id)
			FROM artwork_evidence a JOIN podcasts p ON p.podcast_id=a.podcast_id JOIN path_claims n ON n.podcast_id=a.podcast_id AND n.claim_key=a.claim_key WHERE a.podcast_id=? AND n.reason='sidecar' AND n.exact_name='cover.jpg'`, podcast).Scan(&v.folder, &v.name, &claim, &v.hash, &v.size, &previous, &v.held, &v.waiting)
	})
	if err != nil {
		return "", 0, err
	}
	if v.waiting && !v.held {
		// Its folder or other work is in the way. That is no result of the file.
		if cursor != nil {
			cursor.held = true
			err = r.catalogue.write(ctx, func(tx *sql.Tx) error { return advanceScheduledVerificationCursor(ctx, tx, *cursor) })
		}
		return "held", 0, err
	}
	status, n, err := observeVerification(ctx, r.media, v, min(remaining, maxCoverBytes), nil, r.permissions)
	if cursor != nil {
		cursor.observed(n)
	}
	if errors.Is(err, errVerificationDeferred) && remaining >= maxCoverBytes {
		// A file beyond the cover budget is not a qualified positive
		// observation; do not claim a stable mismatch without reading it.
		status, err = "unsupported", nil
	}
	// An ambiguous inspection cannot disprove a recorded definite fault.
	// The caller receives the actual observation, while the last known
	// fault remains until a qualified positive reinspection or a newer
	// definite fault. Explicit verification advances the check cursor even
	// when an uncertain observation cannot replace the last definite fault.
	definite := func(s string) bool { return s == "missing" || s == "mismatch" || s == "unreadable" }
	recorded := status
	if definite(previous) && status != "verified" && !definite(status) {
		recorded = previous
	}
	if err != nil || !explicit && recorded == previous {
		return status, n, err
	}
	err = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if err := exactlyOne(tx.ExecContext(ctx, `UPDATE artwork_evidence SET verification_status=?,checked_at=? WHERE podcast_id=? AND claim_key=? AND sha256=? AND size=? AND verification_status=? AND EXISTS(SELECT 1 FROM podcasts p JOIN path_claims n ON n.podcast_id=p.podcast_id WHERE p.podcast_id=artwork_evidence.podcast_id AND p.folder_name=? AND n.claim_key=artwork_evidence.claim_key AND n.exact_name='cover.jpg' AND n.reason='sidecar')`, recorded, time.Now().UnixMilli(), podcast, claim, v.hash, v.size, previous, v.folder)); err != nil {
			return err
		}
		if cursor != nil {
			return advanceScheduledVerificationCursor(ctx, tx, *cursor)
		}
		return nil
	})
	return status, n, err
}
