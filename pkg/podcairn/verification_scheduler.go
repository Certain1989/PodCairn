package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"math"
	"time"
)

const (
	verificationClassAudio = iota
	verificationClassCover
	verificationClassCompanion
	verificationClassCount
)

var verificationKinds = [verificationClassCount]string{"recording", "cover", "extra"}

const verificationAllClassesWrapped = (1 << verificationClassCount) - 1

type verificationScheduleCursor struct {
	consumed     int64
	reserved     int64
	anchor       int64
	passBytes    int64
	passObjects  int
	byteLimit    int64
	objectLimit  int
	passDeadline time.Time
	class        int
	podcast      string
	id           string
	claim        string
	wrapped      bool
	complete     bool
	held         bool // nobody looked at this one
	others       bool // others are left out, so a mark stays
	last         bool // this one was left out before
}

type scheduledVerificationState struct {
	started                      sql.NullInt64
	audio, coverPodcast          string
	coverClaim, companion        string
	class, wrapped, passComplete int
	bytes, objects               int64
}

func (c *verificationScheduleCursor) observed(n int64) {
	c.consumed = n
	c.complete = c.passBytes+n >= c.byteLimit || c.passObjects+1 >= c.objectLimit || !time.Now().Before(c.passDeadline)
}

type verificationPassBudget struct {
	bytes    int64
	objects  int
	duration time.Duration
}

func defaultVerificationPassBudget() verificationPassBudget {
	return verificationPassBudget{bytes: verificationPassBytes, objects: verificationPassObjects, duration: verificationPassDuration}
}

// scheduledVerificationDue is a bounded singleton read used by the existing
// coordinator. It does not scan the archive or begin a verification operation.
func scheduledVerificationDue(ctx context.Context, c *catalogue, interval time.Duration, now time.Time) (bool, error) {
	if interval == 0 {
		return false, nil
	}
	var started sql.NullInt64
	var wrapped, passComplete int
	if err := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT verification_started,verification_wrapped,verification_pass_complete FROM archive WHERE singleton=1`).Scan(&started, &wrapped, &passComplete)
	}); err != nil {
		return false, err
	}
	return !started.Valid || passComplete == 0 || catalogueDeadline(now) < started.Int64 || !now.Before(time.UnixMilli(started.Int64).Add(interval)), nil
}

// scheduledVerificationTurn processes at most one checked object. The durable
// class rotor and keyset cursor survive restart; only a successful observation
// moves its class cursor in the same transaction that records the observation.
func scheduledVerificationTurn(ctx context.Context, r *archiveRoots, interval time.Duration, now time.Time, budget verificationPassBudget) (worked, complete bool, consumed int64, result error) {
	return scheduledVerificationTurnWithProbe(ctx, r, interval, now, budget, nil)
}

// scheduledVerificationTurnWithProbe gives tests a bounded operation seam for
// elapsed-time and cancellation accounting. Production always passes nil.
func scheduledVerificationTurnWithProbe(ctx context.Context, r *archiveRoots, interval time.Duration, now time.Time, budget verificationPassBudget, probe func(context.Context) error) (worked, complete bool, consumed int64, result error) {
	if interval == 0 {
		return false, false, 0, nil
	}
	turnStarted := time.Now()
	if interval < time.Hour || budget.bytes <= 0 || budget.bytes > 64<<30 || budget.objects < 1 || budget.objects > 4096 || budget.duration < time.Minute || budget.duration > 30*time.Minute {
		return false, false, 0, errSettings
	}
	var st scheduledVerificationState
	var incomplete bool
	if err := r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT verification_started,verification_cursor,verification_cover_podcast_cursor,verification_cover_claim_cursor,verification_companion_cursor,verification_class,verification_wrapped,verification_pass_complete,verification_bytes,verification_objects,verification_failed FROM archive WHERE singleton=1`).Scan(&st.started, &st.audio, &st.coverPodcast, &st.coverClaim, &st.companion, &st.class, &st.wrapped, &st.passComplete, &st.bytes, &st.objects, &incomplete)
	}); err != nil {
		return false, false, 0, err
	}
	r.leftOut.begin(incomplete, false)
	// An interval starts a new budget window, not a new archive sweep. Keep
	// every keyset cursor and the class rotor until all classes wrap; otherwise
	// repeated capped turns restart at the beginning and can starve later rows.
	newAnchor := !st.started.Valid
	resetPass := newAnchor
	// Persisted anchors round upward to avoid starting a later interval early.
	// Compare at the same precision so the sub-millisecond rounding window is
	// not mistaken for a wall-clock rollback on the very next turn.
	clockRollback := st.started.Valid && catalogueDeadline(now) < st.started.Int64
	if clockRollback {
		// Seal and rebase the current interval after a backwards wall-clock change, but
		// do not spend a fresh pass budget until the rebased interval elapses.
		anchor := catalogueDeadline(now)
		if err := r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return exactlyOne(tx.ExecContext(ctx, `UPDATE archive SET verification_started=?,verification_pass_complete=1 WHERE singleton=1 AND verification_started=? AND verification_class=?`, anchor, st.started, st.class))
		}); err != nil {
			return false, false, 0, err
		}
		return true, true, 0, nil
	}
	if st.started.Valid && st.passComplete == 1 {
		if now.Before(time.UnixMilli(st.started.Int64).Add(interval)) {
			return false, false, 0, nil
		}
		resetPass = true
	}
	anchor := st.started.Int64
	if resetPass {
		anchor = catalogueDeadline(now)
		newSweep := newAnchor || st.wrapped == verificationAllClassesWrapped
		if err := r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return exactlyOne(tx.ExecContext(ctx, `UPDATE archive SET verification_started=?,verification_pass_complete=0,verification_bytes=0,verification_objects=0,verification_class=CASE WHEN ? THEN 0 ELSE verification_class END,verification_wrapped=CASE WHEN ? THEN 0 ELSE verification_wrapped END,verification_cursor=CASE WHEN ? THEN '' ELSE verification_cursor END,verification_cover_podcast_cursor=CASE WHEN ? THEN '' ELSE verification_cover_podcast_cursor END,verification_cover_claim_cursor=CASE WHEN ? THEN '' ELSE verification_cover_claim_cursor END,verification_companion_cursor=CASE WHEN ? THEN '' ELSE verification_companion_cursor END,verification_failed=CASE WHEN ? THEN 0 ELSE verification_failed END WHERE singleton=1 AND verification_started IS ? AND verification_class=?`, anchor, newSweep, newSweep, newSweep, newSweep, newSweep, newSweep, newSweep && r.leftOut.settled(), st.started, st.class))
		}); err != nil {
			return false, false, 0, err
		}
		st.started = sql.NullInt64{Int64: anchor, Valid: true}
		if newSweep {
			r.leftOut.begin(incomplete, true)
			st.class = 0
			st.audio, st.coverPodcast, st.coverClaim, st.companion = "", "", "", ""
			st.wrapped = 0
		}
		st.bytes, st.objects, st.passComplete = 0, 0, 0
	}
	if st.bytes >= budget.bytes || st.objects >= int64(budget.objects) || now.Sub(time.UnixMilli(anchor)) >= budget.duration {
		if err := r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return exactlyOne(tx.ExecContext(ctx, `UPDATE archive SET verification_pass_complete=1 WHERE singleton=1 AND verification_started=?`, anchor))
		}); err != nil {
			return false, false, 0, err
		}
		return true, true, 0, nil
	}
	remaining := budget.bytes - st.bytes
	for offset := 0; offset < verificationClassCount; offset++ {
		class := st.class
		cursor, found, _, podcast, id, _, file, err := nextScheduledVerificationObject(ctx, r.catalogue, st, class)
		if err != nil {
			return false, false, 0, err
		}
		if !found {
			mask := 1 << class
			if err = r.catalogue.write(ctx, func(tx *sql.Tx) error {
				bits := st.wrapped | mask
				next := (class + 1) % verificationClassCount
				if e := exactlyOne(tx.ExecContext(ctx, `UPDATE archive SET verification_class=?,verification_wrapped=?,verification_pass_complete=CASE WHEN ?=? THEN 1 ELSE verification_pass_complete END WHERE singleton=1 AND verification_started=? AND verification_class=?`, next, bits, bits, verificationAllClassesWrapped, anchor, st.class)); e != nil {
					return e
				}
				return nil
			}); err != nil {
				return false, false, 0, err
			}
			st.class = (class + 1) % verificationClassCount
			st.wrapped |= mask
			if st.wrapped == verificationAllClassesWrapped {
				return true, true, 0, nil
			}
			continue
		}
		cursor.consumed = 0
		passElapsed := max(time.Duration(0), now.Sub(time.UnixMilli(anchor))) + time.Since(turnStarted)
		passTimeLeft := budget.duration - passElapsed
		if passTimeLeft <= 0 {
			if err := r.catalogue.write(ctx, func(tx *sql.Tx) error {
				return exactlyOne(tx.ExecContext(ctx, `UPDATE archive SET verification_pass_complete=1 WHERE singleton=1 AND verification_started=?`, anchor))
			}); err != nil {
				return false, false, 0, err
			}
			return true, true, 0, nil
		}
		turnTimeout := min(verificationTimeout, passTimeLeft)
		turnCtx, cancelTurn := context.WithTimeout(ctx, turnTimeout)
		cursor.passBytes, cursor.passObjects = st.bytes, int(st.objects)
		cursor.byteLimit, cursor.objectLimit = budget.bytes, budget.objects
		cursor.passDeadline = time.Now().Add(passTimeLeft)
		cursor.anchor = anchor
		cursor.others, cursor.last = r.leftOut.others(cursor.key())
		// Reserve before reading. If the process dies or reconciliation
		// cannot commit, the remaining byte envelope is conservatively spent.
		// No extra journal, and no retry can recreate that capacity.
		if err := reserveScheduledVerification(turnCtx, r.catalogue, &cursor, remaining); err != nil {
			cancelTurn()
			return false, false, 0, err
		}
		if probe != nil {
			err = probe(turnCtx)
		} else {
			verify := func(limit int64) (int64, error) {
				var n int64
				var e error
				switch class {
				case verificationClassAudio:
					_, n, e = verifyCatalogueEpisodeScheduled(turnCtx, r, podcast, id, limit, &cursor)
				case verificationClassCover:
					_, n, e = verifyOwnedCoverScheduled(turnCtx, r, podcast, limit, &cursor)
				case verificationClassCompanion:
					_, n, e = verifyCompanionScheduled(turnCtx, r, podcast, id, limit, file, &cursor)
				}
				return n, e
			}
			consumed, err = verify(remaining)
			// Only an otherwise empty ordinary interval may admit an
			// isolated larger object. No bytes were read on deferral.
			isolated := int64(0)
			if class == verificationClassAudio {
				isolated = maxEpisodeBytes
			} else if class == verificationClassCompanion {
				isolated = maxRetainedCompanionBytes
			}
			if errors.Is(err, errVerificationDeferred) && st.objects == 0 && isolated > remaining {
				if e := reserveScheduledVerification(turnCtx, r.catalogue, &cursor, isolated); e != nil {
					cancelTurn()
					return true, false, consumed, e
				}
				consumed, err = verify(isolated)
			}
		}
		cancelTurn()
		if errors.Is(err, errPodcastInUse) && ctx.Err() == nil {
			// Another file has its turn, and this one as soon as it can. This pass
			// pays for it now, because that is not limited later.
			var size int64
			if size, err = scheduledFileSize(ctx, r.catalogue, cursor); err == nil && size > remaining && st.objects > 0 {
				err = errVerificationDeferred
			}
			if err == nil {
				cursor.consumed, cursor.held = size, true
				cursor.complete = st.bytes+size >= budget.bytes || st.objects+1 >= int64(budget.objects)
				if err = r.catalogue.write(ctx, func(tx *sql.Tx) error { return advanceScheduledVerificationCursor(ctx, tx, cursor) }); err == nil {
					r.leftOut.inUse(cursor.key(), laterFile{podcast: podcast, size: size})
					return true, cursor.complete, 0, nil
				}
			}
		}
		if err != nil {
			// Reconcile only the known unused part of the reservation. An
			// uncertain write leaves the conservative charge in place.
			deferred := errors.Is(err, errVerificationDeferred)
			busy := errors.Is(err, errWriterBusy)
			parentCanceled := ctx.Err() != nil
			failed := !deferred && !busy && !parentCanceled
			if failed {
				slog.Warn("a file could not be verified", "reason", failureReason(err), "podcast", publicID(podcast), "kind", verificationKinds[class])
			}
			// Without space on the disk no other file can be verified either.
			general := errors.Is(err, errBudget) || errors.Is(err, errStorageEvidenceUnavailable)
			// A file is passed over until the next sweep, unless only its share of
			// the time was too short. Then the next pass begins with it.
			late := errors.Is(err, context.DeadlineExceeded)
			finish := deferred || failed && (late || general)
			persistCtx := recording(ctx)
			if failed && !general && (!late || st.objects == 0) {
				cursor.consumed = consumed
				cursor.complete = finish || st.bytes+consumed >= budget.bytes || st.objects+1 >= int64(budget.objects)
				persistErr := r.catalogue.write(persistCtx, func(tx *sql.Tx) error {
					if e := advanceScheduledVerificationCursor(persistCtx, tx, cursor); e != nil {
						return e
					}
					return exactlyOne(tx.ExecContext(persistCtx, `UPDATE archive SET verification_failed=1 WHERE singleton=1`))
				})
				if persistErr == nil {
					r.leftOut.pass(cursor.key())
				}
				return true, cursor.complete || persistErr != nil, consumed, errors.Join(err, persistErr)
			}
			persistErr := r.catalogue.write(persistCtx, func(tx *sql.Tx) error {
				return exactlyOne(tx.ExecContext(persistCtx, `UPDATE archive SET verification_bytes=verification_bytes+?,verification_objects=verification_objects-?,verification_failed=CASE WHEN ? THEN 1 ELSE verification_failed END,verification_pass_complete=CASE WHEN ? THEN 1 ELSE verification_pass_complete END,verification_class=CASE WHEN ? THEN ? ELSE verification_class END WHERE singleton=1 AND verification_started=? AND verification_class=? AND verification_bytes=? AND verification_objects=?`, consumed-cursor.reserved, deferred, failed, finish, failed && !late || busy, (class+1)%verificationClassCount, anchor, class, st.bytes+cursor.reserved, st.objects+1))
			})
			if failed && persistErr == nil {
				r.leftOut.pass(cursor.key())
			}
			if deferred && persistErr == nil {
				return true, true, 0, nil
			}
			return true, finish, consumed, errors.Join(err, persistErr)
		}
		if !cursor.held {
			r.leftOut.checked(cursor.key())
		} else if cursor.last {
			r.leftOut.pass(cursor.key())
		}
		cursor.complete = cursor.complete || st.bytes+consumed >= budget.bytes || st.objects+1 >= int64(budget.objects) || passElapsed >= budget.duration
		if cursor.complete {
			if err := finishEmptyVerificationClasses(ctx, r, anchor, class); err != nil {
				return true, true, consumed, err
			}
		}
		return true, cursor.complete, consumed, nil
	}
	return true, false, 0, nil
}

// Reserve or extend exactly one admitted attempt against the current anchor.
// The only extension is the isolated-object exception after a no-read deferral.
func reserveScheduledVerification(ctx context.Context, c *catalogue, cursor *verificationScheduleCursor, limit int64) error {
	objects := 0
	if cursor.reserved == 0 {
		objects = 1
	}
	err := c.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE archive SET verification_bytes=verification_bytes+?,verification_objects=verification_objects+? WHERE singleton=1 AND verification_started=? AND verification_class=? AND verification_bytes=? AND verification_objects=?`, limit-cursor.reserved, objects, cursor.anchor, cursor.class, cursor.passBytes+cursor.reserved, cursor.passObjects+1-objects))
	})
	if err == nil {
		cursor.reserved = limit
	}
	return err
}

// After a budget-ending observation, finish adjacent classes that have no
// remaining candidates. This is bounded catalogue work only; it performs no
// additional media reads and lets a one-object archive complete a full sweep
// in the same interval.
func finishEmptyVerificationClasses(ctx context.Context, r *archiveRoots, anchor int64, completedClass int) error {
	var st scheduledVerificationState
	if err := r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT verification_started,verification_cursor,verification_cover_podcast_cursor,verification_cover_claim_cursor,verification_companion_cursor,verification_class,verification_wrapped,verification_pass_complete,verification_bytes,verification_objects FROM archive WHERE singleton=1`).Scan(&st.started, &st.audio, &st.coverPodcast, &st.coverClaim, &st.companion, &st.class, &st.wrapped, &st.passComplete, &st.bytes, &st.objects)
	}); err != nil {
		return err
	}
	if !st.started.Valid || st.started.Int64 != anchor {
		return errManagementChanged
	}
	class := completedClass
	for visited := 0; visited < verificationClassCount; visited++ {
		_, found, _, _, _, _, _, err := nextScheduledVerificationObject(ctx, r.catalogue, st, class)
		if err != nil {
			return err
		}
		if found {
			return nil
		}
		nextClass := st.class
		if class != completedClass {
			nextClass = (class + 1) % verificationClassCount
		}
		bit := 1 << class
		var query string
		switch class {
		case verificationClassAudio:
			query = `UPDATE archive SET verification_cursor='',verification_wrapped=verification_wrapped|?,verification_class=?,verification_pass_complete=1 WHERE singleton=1 AND verification_started=? AND verification_class=?`
		case verificationClassCover:
			query = `UPDATE archive SET verification_cover_podcast_cursor='',verification_cover_claim_cursor='',verification_wrapped=verification_wrapped|?,verification_class=?,verification_pass_complete=1 WHERE singleton=1 AND verification_started=? AND verification_class=?`
		case verificationClassCompanion:
			query = `UPDATE archive SET verification_companion_cursor='',verification_wrapped=verification_wrapped|?,verification_class=?,verification_pass_complete=1 WHERE singleton=1 AND verification_started=? AND verification_class=?`
		default:
			return errSettings
		}
		if err := r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return exactlyOne(tx.ExecContext(ctx, query, bit, nextClass, anchor, st.class))
		}); err != nil {
			return err
		}
		st.wrapped |= bit
		st.class = nextClass
		class = nextClass
	}
	return nil
}

func nextScheduledVerificationObject(ctx context.Context, c *catalogue, st scheduledVerificationState, class int) (verificationScheduleCursor, bool, bool, string, string, string, bool, error) {
	// A completed class stays wrapped until the entire sweep completes.
	// Its cursor may already be empty, so do not scan it again prematurely.
	if class >= 0 && class < verificationClassCount && st.wrapped&(1<<class) != 0 {
		return verificationScheduleCursor{}, false, false, "", "", "", false, nil
	}
	var podcast, id, claim string
	var file, wrapped bool
	query := ""
	args := []any{}
	switch class {
	case verificationClassAudio:
		rows, e := verificationRows(ctx, c, "", st.audio)
		if e != nil {
			return verificationScheduleCursor{}, false, false, "", "", "", false, e
		}
		if len(rows) != 0 {
			podcast, id = rows[0].podcast, rows[0].episode
		}
		return verificationScheduleCursor{class: class, podcast: podcast, id: id}, len(rows) != 0, false, podcast, id, "", false, nil
	case verificationClassCover:
		query = `SELECT podcast_id,claim_key FROM artwork_evidence WHERE (podcast_id>? OR (podcast_id=? AND claim_key>?)) ORDER BY podcast_id,claim_key LIMIT 1`
		args = []any{st.coverPodcast, st.coverPodcast, st.coverClaim}
		if st.coverPodcast == "" {
			query = `SELECT podcast_id,claim_key FROM artwork_evidence ORDER BY podcast_id,claim_key LIMIT 1`
			args = nil
		}
	case verificationClassCompanion:
		query = `SELECT podcast_id,asset_id,storage_kind='file' FROM companion_assets WHERE state='retained' AND asset_id>? ORDER BY asset_id LIMIT 1`
		args = []any{st.companion}
		if st.companion == "" {
			query = `SELECT podcast_id,asset_id,storage_kind='file' FROM companion_assets WHERE state='retained' ORDER BY asset_id LIMIT 1`
			args = nil
		}
	default:
		return verificationScheduleCursor{}, false, false, "", "", "", false, errSettings
	}
	read := func(sqlText string, qargs ...any) error {
		return c.read(ctx, func(q *sql.Conn) error {
			if class == verificationClassCover {
				return q.QueryRowContext(ctx, sqlText, qargs...).Scan(&podcast, &claim)
			}
			return q.QueryRowContext(ctx, sqlText, qargs...).Scan(&podcast, &id, &file)
		})
	}
	err := read(query, args...)
	if errors.Is(err, sql.ErrNoRows) {
		return verificationScheduleCursor{}, false, false, "", "", "", false, nil
	}
	if err != nil {
		return verificationScheduleCursor{}, false, false, "", "", "", false, err
	}
	return verificationScheduleCursor{class: class, podcast: podcast, id: id, claim: claim, wrapped: wrapped}, true, wrapped, podcast, id, claim, file, nil
}

// scheduledFileSize is how much the verification of this file will read.
func scheduledFileSize(ctx context.Context, c *catalogue, cursor verificationScheduleCursor) (size int64, e error) {
	key := cursor.key()
	query := map[int]string{
		verificationClassAudio:     `SELECT final_size FROM episodes WHERE episode_id=?`,
		verificationClassCover:     `SELECT size FROM artwork_evidence WHERE podcast_id=?`,
		verificationClassCompanion: `SELECT coalesce(f.size,length(a.body)) FROM companion_assets a LEFT JOIN companion_files f ON f.asset_id=a.asset_id WHERE a.asset_id=?`,
	}[key.class]
	e = c.read(ctx, func(q *sql.Conn) error { return q.QueryRowContext(ctx, query, key.id).Scan(&size) })
	return size, e
}

// advanceScheduledVerificationCursor is called in the same catalogue transaction
// that commits an observation, so interruption cannot skip unchecked material.
func advanceScheduledVerificationCursor(ctx context.Context, tx *sql.Tx, c verificationScheduleCursor) error {
	bit := 1 << c.class
	var e error
	switch c.class {
	case verificationClassAudio:
		cur := c.id
		if c.wrapped {
			cur = ""
		}
		e = exactlyOne(tx.ExecContext(ctx, `UPDATE archive SET verification_cursor=?,verification_bytes=verification_bytes+?,verification_failed=CASE WHEN ? THEN 0 ELSE verification_failed END,verification_class=?,verification_wrapped=CASE WHEN ? THEN verification_wrapped|? ELSE verification_wrapped&~? END,verification_pass_complete=CASE WHEN ? THEN 1 ELSE verification_pass_complete END WHERE singleton=1 AND verification_started=? AND verification_class=? AND verification_bytes=? AND verification_objects=?`, cur, c.consumed-c.reserved, !c.others && !c.held, (c.class+1)%verificationClassCount, c.wrapped, bit, bit, c.complete, c.anchor, c.class, c.passBytes+c.reserved, c.passObjects+1))
	case verificationClassCover:
		p, claim := c.podcast, c.claim
		if c.wrapped {
			p, claim = "", ""
		}
		e = exactlyOne(tx.ExecContext(ctx, `UPDATE archive SET verification_cover_podcast_cursor=?,verification_cover_claim_cursor=?,verification_bytes=verification_bytes+?,verification_failed=CASE WHEN ? THEN 0 ELSE verification_failed END,verification_class=?,verification_wrapped=CASE WHEN ? THEN verification_wrapped|? ELSE verification_wrapped&~? END,verification_pass_complete=CASE WHEN ? THEN 1 ELSE verification_pass_complete END WHERE singleton=1 AND verification_started=? AND verification_class=? AND verification_bytes=? AND verification_objects=?`, p, claim, c.consumed-c.reserved, !c.others && !c.held, (c.class+1)%verificationClassCount, c.wrapped, bit, bit, c.complete, c.anchor, c.class, c.passBytes+c.reserved, c.passObjects+1))
	case verificationClassCompanion:
		id := c.id
		if c.wrapped {
			id = ""
		}
		e = exactlyOne(tx.ExecContext(ctx, `UPDATE archive SET verification_companion_cursor=?,verification_bytes=verification_bytes+?,verification_failed=CASE WHEN ? THEN 0 ELSE verification_failed END,verification_class=?,verification_wrapped=CASE WHEN ? THEN verification_wrapped|? ELSE verification_wrapped&~? END,verification_pass_complete=CASE WHEN ? THEN 1 ELSE verification_pass_complete END WHERE singleton=1 AND verification_started=? AND verification_class=? AND verification_bytes=? AND verification_objects=?`, id, c.consumed-c.reserved, !c.others && !c.held, (c.class+1)%verificationClassCount, c.wrapped, bit, bit, c.complete, c.anchor, c.class, c.passBytes+c.reserved, c.passObjects+1))
	default:
		return errSettings
	}
	return e
}

// maxVerificationFreshness limits how long an observation can stay fresh. An
// archive whose round takes longer needs larger limits, and says so by files
// that are due for verification.
const maxVerificationFreshness = 90 * 24 * time.Hour

// freshnessFor is how old the last check of a file may be before it counts as
// due. A pass reads a limited amount, so one round through a large archive
// takes longer than the shortest time, and files that merely wait for their
// turn are not overdue. A pass ends when either limit is reached; adding both
// up, and a quarter, also covers passes that end early.
func freshnessFor(bytes, objects int64, interval time.Duration, budget verificationPassBudget) time.Duration {
	if interval <= 0 || budget.bytes <= 0 || budget.objects <= 0 {
		return verificationFreshness
	}
	passes := 1 + 1.25*(float64(bytes)/float64(budget.bytes)+float64(objects)/float64(budget.objects))
	const day = 24 * time.Hour
	days := math.Ceil(passes * float64(interval) / float64(day))
	return max(verificationFreshness, time.Duration(min(days, float64(maxVerificationFreshness/day)))*day)
}

func (c *catalogue) freshness() time.Duration {
	return max(verificationFreshness, time.Duration(c.fresh.Load()))
}

// measureFreshness adapts to the size of the archive, at the start and with
// the scheduled verification, but not at every page.
func (s *archiveScheduler) measureFreshness(ctx context.Context) error {
	c := s.app.Roots.catalogue
	var bytes, objects int64
	if e := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT coalesce(sum(size),0),count(*) FROM (SELECT coalesce(final_size,0) AS size FROM episodes WHERE phase='archived' UNION ALL SELECT size FROM artwork_evidence UNION ALL SELECT coalesce(f.size,0) FROM companion_assets a LEFT JOIN companion_files f ON f.asset_id=a.asset_id WHERE a.state='retained')`).Scan(&bytes, &objects)
	}); e != nil {
		return e
	}
	c.fresh.Store(int64(freshnessFor(bytes, objects, s.verifyInterval, s.effectiveVerificationBudget())))
	s.freshnessMeasured = time.Now()
	return nil
}
