package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"time"
)

func (s *legacyScheduler) retryNow() time.Time {
	if s.retryClock != nil {
		return s.retryClock()
	}
	return time.Now()
}

func (s *legacyScheduler) retryMap(operation string) map[string]retryState {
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

// Restore only bounded current retry state. Clamp a wall-clock discontinuity
// to the same maximum delay as a newly observed upstream response.
func (s *legacyScheduler) loadNativeRetries() error {
	if s.nativeRetriesLoaded || s.app.Roots == nil || s.app.Roots.catalogue.version < 4 {
		return nil
	}
	now := s.retryNow()
	e := s.app.Roots.catalogue.read(s.ctx, func(q *sql.Conn) error {
		rows, e := q.QueryContext(s.ctx, `SELECT podcast_id,operation,failures,retry_at FROM upstream_retry LIMIT ?`, 4*maxSubscriptions+1)
		if e != nil {
			return e
		}
		defer rows.Close()
		n := 0
		for rows.Next() {
			n++
			if n > 4*maxSubscriptions {
				return errBudget
			}
			var id, operation string
			var state retryState
			var at int64
			if e = rows.Scan(&id, &operation, &state.failures, &at); e != nil {
				return e
			}
			state.next = minTime(time.Unix(at, 0), now.Add(time.Hour))
			states := s.retryMap(operation)
			if _, exists := states[id]; !exists {
				states[id] = state
			}
		}
		return rows.Err()
	})
	if e == nil {
		s.nativeRetriesLoaded = true
	}
	return e
}

func (s *legacyScheduler) retryBlocked(id, operation string, now time.Time) bool {
	if s.app.Roots != nil && s.app.Roots.catalogue.version >= 4 {
		state, shared, e := nativeRetryPair(s.ctx, s.app.Roots.catalogue, id, operation, now)
		if e != nil {
			return true
		}
		// A failed persistence attempt may still have a live in-memory
		// deadline. Never shorten it because another caller wrote a row.
		merge := func(states map[string]retryState, durable retryState) {
			cached := states[id]
			if cached.next.After(now.Add(time.Hour)) {
				cached.next = now.Add(time.Hour)
			}
			if durable.next.After(cached.next) {
				cached = durable
			}
			if cached.failures != 0 {
				states[id] = cached
			}
		}
		merge(s.retryMap(operation), state)
		merge(s.serverRetries, shared)
	}
	return now.Before(s.retryMap(operation)[id].next) || now.Before(s.serverRetries[id].next)
}

func writeRetry(ctx context.Context, tx *sql.Tx, id, operation string, state retryState) error {
	if state.failures == 0 {
		_, e := tx.ExecContext(ctx, `DELETE FROM upstream_retry WHERE podcast_id=? AND operation=?`, id, operation)
		return e
	}
	at := state.next.Unix()
	if state.next.Nanosecond() != 0 {
		at++
	}
	_, e := tx.ExecContext(ctx, `INSERT INTO upstream_retry VALUES(?,?,?,?) ON CONFLICT(podcast_id,operation) DO UPDATE SET failures=excluded.failures,retry_at=excluded.retry_at`, id, operation, state.failures, at)
	return e
}
func storeNativeRetry(ctx context.Context, c *catalogue, id, operation string, state retryState) error {
	if c.version < 4 {
		return nil
	}
	return c.write(ctx, func(tx *sql.Tx) error { return writeRetry(ctx, tx, id, operation, state) })
}
func (s *legacyScheduler) recordRetry(id, operation string, e error) {
	states := s.retryMap(operation)
	state := advanceRetryAt(states[id], e, s.retryNow())
	states[id] = state
	var failure *mediaHTTPFailure
	sharedFailure := errors.As(e, &failure) && (failure.status == http.StatusTooManyRequests || failure.status == http.StatusServiceUnavailable)
	var shared retryState
	if sharedFailure {
		shared = advanceRetryAt(s.serverRetries[id], e, s.retryNow())
		if shared.next.Before(state.next) {
			shared.next = state.next
		}
		s.serverRetries[id] = shared
	}
	if s.app.Roots == nil || s.app.Roots.catalogue.version < 4 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), 5*time.Second)
	defer cancel()
	// Persist both the operation and subscription-wide upstream deadline in
	// one transaction. No crash window between the two restrictions.
	if er := s.app.Roots.catalogue.write(ctx, func(tx *sql.Tx) error {
		if er := writeRetry(ctx, tx, id, operation, state); er != nil {
			return er
		}
		if sharedFailure {
			return writeRetry(ctx, tx, id, "server", shared)
		}
		return nil
	}); er != nil {
		slog.Warn("retry state persistence incomplete", "reason", failureReason(er))
	}
}

func (s *legacyScheduler) clearRetry(id, operation string) {
	states := s.retryMap(operation)
	if _, ok := states[id]; !ok {
		return
	}
	if s.app.Roots != nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), 5*time.Second)
		defer cancel()
		if e := storeNativeRetry(ctx, s.app.Roots.catalogue, id, operation, retryState{}); e != nil {
			slog.Warn("retry state cleanup incomplete", "reason", failureReason(e))
			return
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
		v.next = time.Unix(at, 0)
		if op == "server" {
			shared = v
		} else {
			state = v
		}
	}
	return state, shared, rows.Err()
}

func nativeRetryPair(ctx context.Context, c *catalogue, id, operation string, now time.Time) (state, shared retryState, err error) {
	if c.version < 4 {
		return
	}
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
	limit := now.Add(time.Hour).Unix()
	if state.next.Unix() > limit || shared.next.Unix() > limit {
		err = c.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, `UPDATE upstream_retry SET retry_at=? WHERE podcast_id=? AND operation IN (?,'server') AND retry_at>?`, limit, id, operation, limit)
			return e
		})
		if err != nil {
			return
		}
		if state.next.Unix() > limit {
			state.next = time.Unix(limit, 0)
		}
		if shared.next.Unix() > limit {
			shared.next = time.Unix(limit, 0)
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
	if c.version < 4 {
		return result
	}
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
