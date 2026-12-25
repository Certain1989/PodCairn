package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// The archive singleton owns the combined durable byte and object counters.
// A hint allowance is admitted only by a fresh ordinary pass in this process.
// Restart or clock rebase cannot recreate an allowance for an old interval.
type verificationHintWindow struct {
	anchor           int64
	started          time.Time
	completed        time.Time
	postPassDuration time.Duration
}

type verificationWindowResult struct {
	anchor            sql.NullInt64
	fresh, complete   bool
	initialized       bool
	started, finished time.Time
}

type verificationWindowState struct {
	anchor         sql.NullInt64
	complete       bool
	bytes, objects int64
}

func readVerificationWindow(ctx context.Context, c *catalogue) (v verificationWindowState, err error) {
	err = c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT verification_started,verification_pass_complete,verification_bytes,verification_objects FROM archive WHERE singleton=1`).Scan(&v.anchor, &v.complete, &v.bytes, &v.objects)
	})
	return
}

func (s *archiveScheduler) executeScheduledVerification(ctx context.Context) (verificationWindowResult, error) {
	var w verificationWindowResult
	r := s.app.Roots
	now := time.Now()
	if time.Since(s.freshnessMeasured) > time.Hour {
		if err := s.measureFreshness(ctx); err != nil {
			return w, err
		}
	}
	before, err := readVerificationWindow(ctx, r.catalogue)
	if err != nil {
		return w, err
	}
	budget := s.effectiveVerificationBudget()
	activeWindow := before.anchor.Valid && !before.complete && s.hintWindow.anchor == before.anchor.Int64 && !s.hintWindow.started.IsZero()
	expiredWindow := activeWindow && !now.Before(s.hintWindow.started.Add(budget.duration))
	if before.anchor.Valid && !before.complete && (!s.verificationInitialized || expiredWindow) {
		// An interrupted process cannot reconstruct the old monotonic
		// deadline or a larger newly configured budget. Seal its interval
		// without altering progress or observations; resume at the next due
		// interval, with the original cursors and conservative charges.
		// Also seal when the live monotonic deadline has elapsed, even if
		// the wall clock moved backwards within this interval.
		if err = r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return exactlyOne(tx.ExecContext(ctx, `UPDATE archive SET verification_pass_complete=1 WHERE singleton=1 AND verification_started=? AND verification_pass_complete=0`, before.anchor.Int64))
		}); err != nil {
			return w, err
		}
	}
	w.initialized = true
	turnCtx := ctx
	if activeWindow && !expiredWindow {
		var cancel context.CancelFunc
		turnCtx, cancel = context.WithDeadline(ctx, s.hintWindow.started.Add(budget.duration))
		defer cancel()
	}
	_, _, _, err = scheduledVerificationTurn(turnCtx, r, s.verifyInterval, now, budget)
	after, readErr := readVerificationWindow(ctx, r.catalogue)
	if readErr != nil {
		return w, errors.Join(err, readErr)
	}
	w.anchor, w.complete, w.started, w.finished = after.anchor, after.complete, now, time.Now()
	w.fresh = after.anchor.Valid && after.anchor != before.anchor && (!before.anchor.Valid || !now.Before(time.UnixMilli(before.anchor.Int64).Add(s.verifyInterval)))
	return w, err
}

func (s *archiveScheduler) applyVerificationWindow(v verificationWindowResult) {
	s.verificationInitialized = s.verificationInitialized || v.initialized
	if v.fresh {
		s.hintWindow = verificationHintWindow{anchor: v.anchor.Int64, started: v.started}
		s.hintQuantumCount, s.hintBytesQuantum, s.hintDurationQuantum = 0, 0, 0
	} else if !v.anchor.Valid || s.hintWindow.anchor != v.anchor.Int64 {
		s.hintWindow = verificationHintWindow{}
		return
	}
	if v.complete && s.hintWindow.completed.IsZero() {
		s.hintWindow.completed = v.finished
	}
}

// During an open pass, hint time lies within the same wall deadline. Once
// ordinary work completes, only its unspent duration may be used for hints
// within the current interval (never a second full pass). Waiting after a
// completed pass does not itself read media or replenish any allowance.
func (s *archiveScheduler) hintTimeRemaining(now time.Time, budget verificationPassBudget) time.Duration {
	w := s.hintWindow
	if w.started.IsZero() || catalogueDeadline(now) < w.anchor || !now.Before(time.UnixMilli(w.anchor).Add(s.verifyInterval)) {
		return 0
	}
	intervalLeft := min(time.UnixMilli(w.anchor).Add(s.verifyInterval).Sub(now), s.verifyInterval-now.Sub(w.started))
	_, _, share := verificationHintQuantumLimits(budget)
	elapsed := now.Sub(w.started)
	if !w.completed.IsZero() {
		elapsed = w.completed.Sub(w.started) + w.postPassDuration
	}
	return min(intervalLeft, share-s.hintDurationQuantum, budget.duration-elapsed)
}

// Reserve the known maximum read size and one attempt before dispatch. A
// canceled, stale or failed hint cannot refund consumed work. A larger
// changed file cannot be read beyond this reservation. Observation commits
// do not increment the counters again, and do not advance the sweep cursor.
func (s *archiveScheduler) reserveRSSHint(ctx context.Context, now time.Time) (mediaWork, bool) {
	if !s.rssHintsEnabled || s.rssHints.len() == 0 {
		return mediaWork{}, false
	}
	revision := s.rssHintPolicy(ctx)
	s.rssHints.discardOtherPolicies(revision)
	if revision == "" {
		return mediaWork{}, false
	}
	budget := s.effectiveVerificationBudget()
	objects, bytes, _ := verificationHintQuantumLimits(budget)
	remainingTime := s.hintTimeRemaining(now, budget)
	if s.hintQuantumCount >= objects || remainingTime <= 0 {
		return mediaWork{}, false
	}
	c := s.app.Roots.catalogue
	state, err := readVerificationWindow(ctx, c)
	if err != nil || !state.anchor.Valid || state.anchor.Int64 != s.hintWindow.anchor || state.objects >= int64(budget.objects) {
		return mediaWork{}, false
	}
	h, ok := s.rssHints.peekWithin(now, min(bytes-s.hintBytesQuantum, budget.bytes-state.bytes))
	if !ok || h.key.policy != revision {
		return mediaWork{}, false
	}
	err = c.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE archive SET verification_bytes=verification_bytes+?,verification_objects=verification_objects+1 WHERE singleton=1 AND verification_started=? AND verification_bytes<=? AND verification_objects<?`, h.key.size, state.anchor.Int64, budget.bytes-h.key.size, budget.objects))
	})
	if err != nil {
		return mediaWork{}, false
	}
	s.hintQuantumCount++
	s.hintBytesQuantum += h.key.size
	return mediaWork{hint: &h, hintStarted: now, hintDeadline: now.Add(min(verificationTimeout, remainingTime))}, true
}

func (s *archiveScheduler) tryDispatchRSSHint(p *nativeMediaPass, now time.Time) bool {
	if s.hintOpportunities < 4 {
		return false
	}
	w, ok := s.reserveRSSHint(s.turnContext(), now)
	if !ok {
		return false
	}
	s.hintOpportunities = 0
	s.dispatchMedia(p, w)
	return true
}
