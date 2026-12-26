package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"time"
)

func (s *archiveScheduler) retryNow() time.Time {
	if s.retryClock != nil {
		return s.retryClock()
	}
	return time.Now()
}

func (s *archiveScheduler) retryMap(operation string) map[string]retryState {
	switch operation {
	case "feed":
		return s.retries
	case "media":
		return s.mediaRetries
	case "cover":
		return s.coverRetries
	case "server":
		return s.serverRetries
	default:
		panic("invalid retry operation")
	}
}

// Durable rows are the retry authority. A native scheduler does not preload
// every subscription's retry state. Memory retains only deadlines whose
// persistence failed, so a failed local write cannot shorten a live hold.
func mergeRetryState(a, b retryState) retryState {
	if b.next.After(a.next) {
		a.next = b.next
	}
	a.failures = max(a.failures, b.failures)
	return a
}

func clampRetryState(v retryState, now time.Time) retryState {
	if v.next.After(now.Add(time.Hour)) {
		v.next = now.Add(time.Hour)
	}
	return v
}

func (s *archiveScheduler) retryBlocked(id, operation string, now time.Time) bool {
	return s.retryBlockedContext(s.turnContext(), id, operation, now)
}

func (s *archiveScheduler) retryBlockedContext(ctx context.Context, id, operation string, now time.Time) bool {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	states := s.retryMap(operation)
	state, shared := states[id], s.serverRetries[id]
	if s.app.Roots != nil {
		durable, global, e := nativeRetryPair(ctx, s.app.Roots.catalogue, id, operation, now)
		if e != nil {
			return true
		}
		// Persist a local wall-clock clamp once as well; do not extend it
		// on every subsequent lookup after the clock moved backwards.
		if state.failures != 0 {
			state = clampRetryState(state, now)
			states[id] = state
		}
		if shared.failures != 0 {
			shared = clampRetryState(shared, now)
			s.serverRetries[id] = shared
		}
		state = mergeRetryState(state, durable)
		shared = mergeRetryState(shared, global)
	}
	return now.Before(state.next) || now.Before(shared.next)
}

func writeRetry(ctx context.Context, tx *sql.Tx, id, operation string, state retryState) error {
	if state.failures == 0 {
		_, e := tx.ExecContext(ctx, `DELETE FROM upstream_retry WHERE podcast_id=? AND operation=?`, id, operation)
		return e
	}
	at := catalogueDeadline(state.next)
	_, e := tx.ExecContext(ctx, `INSERT INTO upstream_retry(podcast_id,operation,failures,retry_at) VALUES(?,?,?,?) ON CONFLICT(podcast_id,operation) DO UPDATE SET failures=excluded.failures,retry_at=excluded.retry_at`, id, operation, state.failures, at)
	return e
}
func (s *archiveScheduler) recordRetry(id, operation string, e error) {
	s.recordRetryContext(s.turnContext(), id, operation, e)
}

func (s *archiveScheduler) recordRetryContext(ctx context.Context, id, operation string, e error) {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	states := s.retryMap(operation)
	now := s.retryNow()
	var failure *mediaHTTPFailure
	sharedFailure := errors.As(e, &failure) && (failure.status == http.StatusTooManyRequests || failure.status == http.StatusServiceUnavailable)
	prior, global := states[id], s.serverRetries[id]
	// Calculate a local fallback before attempting persistence, and recompute
	// from the actual durable state inside the transaction. Preserve newer
	// deadlines from other authorized operations as well as a failed write.
	next := func() (retryState, retryState) {
		state := mergeRetryState(prior, advanceRetryAt(prior, e, now))
		var shared retryState
		if sharedFailure {
			shared = mergeRetryState(global, advanceRetryAt(global, e, now))
			if shared.next.Before(state.next) {
				shared.next = state.next
			}
		}
		return state, shared
	}
	state, shared := next()
	if s.app.Roots != nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		// Persist both restrictions atomically. No crash window between the
		// per-operation and subscription-wide upstream deadlines.
		er := s.app.Roots.catalogue.write(ctx, func(tx *sql.Tx) error {
			durable, common, er := readNativeRetryPair(ctx, tx, id, operation)
			if er != nil {
				return er
			}
			prior = mergeRetryState(clampRetryState(prior, now), clampRetryState(durable, now))
			global = mergeRetryState(clampRetryState(global, now), clampRetryState(common, now))
			state, shared = next()
			if er = writeRetry(ctx, tx, id, operation, state); er != nil {
				return er
			}
			if sharedFailure {
				return writeRetry(ctx, tx, id, "server", shared)
			}
			return nil
		})
		if er == nil {
			delete(states, id)
			if sharedFailure {
				delete(s.serverRetries, id)
			}
			return
		}
		slog.Warn("the time of the next try could not be saved", "reason", failureReason(er))
	}
	states[id] = state
	if sharedFailure {
		s.serverRetries[id] = shared
	}
}

func (s *archiveScheduler) clearRetry(id, operation string) {
	s.clearRetryContext(s.turnContext(), id, operation)
}

func (s *archiveScheduler) clearRetryContext(ctx context.Context, id, operation string) {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	states := s.retryMap(operation)
	if s.app.Roots != nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		// Avoid a write transaction when no durable retry exists. Recheck the
		// deadline in the write transaction: successful work cannot cancel a
		// newer upstream hold recorded by another authorized operation.
		now := s.retryNow()
		var durable retryState
		if e := s.app.Roots.catalogue.read(ctx, func(q *sql.Conn) error {
			state, shared, e := readNativeRetryPair(ctx, q, id, operation)
			durable = state
			if operation == "server" {
				durable = shared
			}
			return e
		}); e != nil {
			slog.Warn("old retry times could not be removed", "reason", failureReason(e))
			return
		}
		if now.Before(durable.next) || now.Before(states[id].next) {
			return
		}
		if durable.failures != 0 {
			if e := s.app.Roots.catalogue.write(ctx, func(tx *sql.Tx) error {
				_, e := tx.ExecContext(ctx, `DELETE FROM upstream_retry WHERE podcast_id=? AND operation=? AND retry_at<=?`, id, operation, now.UnixMilli())
				return e
			}); e != nil {
				slog.Warn("old retry times could not be removed", "reason", failureReason(e))
				return
			}
		}
	}
	delete(states, id)
}

// Explicit upstream operations are not a rate-limit override. Use the same
// durable operation/server rows as the poll coordinator, including headless
// commands after a service restart. Local backup work does not call this gate.
var errUpstreamDeferred = errors.New("upstream retry deadline has not elapsed")

func readNativeRetryPair(ctx context.Context, q catalogueQuery, id, operation string) (state, shared retryState, err error) {
	rows, err := q.QueryContext(ctx, `SELECT operation,failures,retry_at FROM upstream_retry WHERE podcast_id=? AND operation IN (?,'server')`, id, operation)
	if err != nil {
		return state, shared, err
	}
	defer rows.Close()
	for rows.Next() {
		var op string
		var v retryState
		var at int64
		if err = rows.Scan(&op, &v.failures, &at); err != nil {
			return state, shared, err
		}
		v.next = time.UnixMilli(at).UTC()
		if op == "server" {
			shared = v
		} else {
			state = v
		}
	}
	return state, shared, rows.Err()
}

func nativeRetryPair(ctx context.Context, c *catalogue, id, operation string, now time.Time) (state, shared retryState, err error) {

	err = c.read(ctx, func(q *sql.Conn) error {
		var e error
		state, shared, e = readNativeRetryPair(ctx, q, id, operation)
		return e
	})
	if err != nil {
		return
	}
	// Persist the clamp once, rather than recalculating a sliding one-hour
	// deadline forever when the wall clock moved backwards across a restart.
	limit := catalogueDeadline(now.Add(time.Hour))
	if state.next.After(time.UnixMilli(limit)) || shared.next.After(time.UnixMilli(limit)) {
		err = c.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, `UPDATE upstream_retry SET retry_at=? WHERE podcast_id=? AND operation IN (?,'server') AND retry_at>?`, limit, id, operation, limit)
			return e
		})
		if err != nil {
			return
		}
		if state.next.After(time.UnixMilli(limit)) {
			state.next = time.UnixMilli(limit).UTC()
		}
		if shared.next.After(time.UnixMilli(limit)) {
			shared.next = time.UnixMilli(limit).UTC()
		}
	}
	return
}

func nativeRetryGate(ctx context.Context, c *catalogue, id, operation string, now time.Time) error {
	state, shared, e := nativeRetryPair(ctx, c, id, operation, now)
	if e != nil {
		return e
	}
	if now.Before(state.next) || now.Before(shared.next) {
		return errUpstreamDeferred
	}
	return nil
}

// Record only an actual upstream attempt, not a local refusal or an explicit
// cancellation. Preserve the previous shared deadline if a different request
// observed a rate limit before this completion.
func nativeUpstreamOutcome(ctx context.Context, c *catalogue, id, operation string, result error, now time.Time) error {

	if result != nil && !errors.Is(result, errOutboundFetch) && !errors.Is(result, errBodyRead) && !errors.Is(result, context.DeadlineExceeded) {
		return result
	}
	if errors.Is(result, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return result
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	e := c.write(ctx, func(tx *sql.Tx) error {
		state, shared, e := readNativeRetryPair(ctx, tx, id, operation)
		if e != nil {
			return e
		}
		if result == nil {
			if !now.Before(state.next) {
				if e = writeRetry(ctx, tx, id, operation, retryState{}); e != nil {
					return e
				}
			}
			if !now.Before(shared.next) {
				return writeRetry(ctx, tx, id, "server", retryState{})
			}
			return nil
		}
		next := advanceRetryAt(state, result, now)
		if state.next.After(next.next) {
			next.next = state.next
		}
		if e = writeRetry(ctx, tx, id, operation, next); e != nil {
			return e
		}
		var status *mediaHTTPFailure
		if errors.As(result, &status) && (status.status == http.StatusTooManyRequests || status.status == http.StatusServiceUnavailable) {
			v := advanceRetryAt(shared, result, now)
			if next.next.After(v.next) {
				v.next = next.next
			}
			if shared.next.After(v.next) {
				v.next = shared.next
			}
			return writeRetry(ctx, tx, id, "server", v)
		}
		return nil
	})
	return errors.Join(result, e)
}
