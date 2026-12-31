package podcairn

import (
	"context"
	"database/sql"
)

// A cyclic keyset walk retains only one page, not a copy of the subscription
// registry. The two disjoint ranges fix the wrap boundary for a pass. Inserts
// behind the cursor are picked up on a later pass; deletions are simply absent.
// Never carry an open catalogue cursor or lock between scheduler turns.
type schedulerWalk struct {
	pivot, upper, after string
	wrapped, done       bool
	page                []string
	pos                 int
}

func newSchedulerWalk(ctx context.Context, c *catalogue, after string) (*schedulerWalk, error) {
	w := &schedulerWalk{pivot: after, after: after}
	err := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT coalesce(max(podcast_id),'') FROM podcasts`).Scan(&w.upper)
	})
	if err != nil {
		return nil, err
	}
	w.reset()
	return w, nil
}

func (w *schedulerWalk) reset() {
	w.after = w.pivot
	w.wrapped, w.done = false, w.upper == ""
	w.page, w.pos = nil, 0
}

func (w *schedulerWalk) next(ctx context.Context, c *catalogue) (string, error) {
	for !w.done {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if w.pos < len(w.page) {
			id := w.page[w.pos]
			w.pos++
			w.after = id
			return id, nil
		}
		upper := w.upper
		if w.wrapped && w.pivot < upper {
			upper = w.pivot
		}
		// If the previous page ended short, its range is already exhausted.
		// A full page may need one more indexed query to establish exhaustion.
		if w.page == nil || len(w.page) == subscriptionPageSize {
			var page []string
			err := c.read(ctx, func(q *sql.Conn) error {
				rows, e := q.QueryContext(ctx, `SELECT podcast_id FROM podcasts WHERE podcast_id>? AND podcast_id<=? ORDER BY podcast_id LIMIT ?`, w.after, upper, subscriptionPageSize)
				if e != nil {
					return e
				}
				defer rows.Close()
				for rows.Next() {
					var id string
					if e = rows.Scan(&id); e != nil {
						return e
					}
					page = append(page, id)
				}
				return rows.Err()
			})
			if err != nil {
				return "", err
			}
			if len(page) > 0 {
				w.page, w.pos = page, 0
				continue
			}
		}
		if w.wrapped || w.pivot == "" {
			w.done = true
			break
		}
		w.wrapped, w.after, w.page, w.pos = true, "", nil, 0
	}
	return "", sql.ErrNoRows
}

// Completion can be established without a second query at the end of a
// short final page. Otherwise next establishes exhaustion on the next turn.
func (w *schedulerWalk) exhausted() bool {
	return w.done || ((w.wrapped || w.pivot == "") && w.page != nil && w.pos == len(w.page) && len(w.page) < subscriptionPageSize)
}

// Native deletion is coordinated by the scheduler. Retire only that archive's
// transient state rather than copying the entire registry on each poll.
func (s *archiveScheduler) forgetNativePodcast(id string) {
	delete(s.mediaReady, id)
	delete(s.mediaAfter, id)
	delete(s.mediaRest, id)
	delete(s.polled, id)
	s.retryMu.Lock()
	for _, states := range []map[string]retryState{s.retries, s.mediaRetries, s.coverRetries, s.serverRetries} {
		delete(states, id)
	}
	s.retryMu.Unlock()
	s.mu.Lock()
	delete(s.mediaState, id)
	s.mu.Unlock()
	s.app.Heartbeat.Forget(id)
}

// Empty removal can complete in an HTTP handler. Only the coordinator
// mutates scheduling state, so hand off the confirmed ID under its existing
// queue mutex and wake it. The notification is not a deletion authority.
func (s *archiveScheduler) noteNativeRemoval(id string) {
	s.mu.Lock()
	s.removed = append(s.removed, id)
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *archiveScheduler) drainNativeRemovals() {
	s.mu.Lock()
	ids := s.removed
	s.removed = nil
	s.mu.Unlock()
	for _, id := range ids {
		if id == s.mediaActive {
			s.mu.Lock()
			s.removed = append(s.removed, id)
			s.mu.Unlock()
			continue
		}
		s.forgetNativePodcast(id)
	}
}
