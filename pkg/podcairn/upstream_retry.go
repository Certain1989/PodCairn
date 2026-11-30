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
