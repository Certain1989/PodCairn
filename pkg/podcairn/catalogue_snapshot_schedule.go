package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	_ "time/tzdata" // Explicit IANA schedules also work in minimal images.
)

var errSnapshotPolicy = errors.New("invalid catalogue backup policy")

type snapshotPolicy struct {
	Enabled                bool
	Weekdays, Minute, Keep int // Sunday bit zero; minutes since local midnight.
	Zone                   string
}

type snapshotSchedule struct {
	snapshotPolicy
	Configured             bool
	Next, Attempt, Success sql.NullInt64
	Result                 string
}

// Bind settings submissions to the policy displayed by the server, not to
// the volatile attempt timestamps. Repeated saves of the same policy need
// not move the scheduled deadline.
func (p snapshotPolicy) token() string {
	return catalogueDigest([]byte(fmt.Sprintf("%t:%d:%d:%d:%s", p.Enabled, p.Weekdays, p.Minute, p.Keep, p.Zone)))
}

func defaultSnapshotPolicy() snapshotPolicy { return snapshotPolicy{false, 127, 180, 7, "UTC"} }
func (p snapshotPolicy) location() (*time.Location, error) {
	if p.Weekdays < 1 || p.Weekdays > 127 {
		return nil, errSnapshotPolicy
	}
	if p.Minute < 0 || p.Minute > 1439 {
		return nil, errSnapshotPolicy
	}
	if p.Keep < 0 || p.Keep > maxSnapshotRetention || p.Enabled && p.Keep == 0 {
		return nil, errSnapshotPolicy
	}
	if p.Zone == "" || len(p.Zone) > 128 || p.Zone == "Local" || strings.ContainsAny(p.Zone, "\\\x00") || strings.HasPrefix(p.Zone, "/") || strings.Contains(p.Zone, "..") {
		return nil, errSnapshotPolicy
	}
	l, e := time.LoadLocation(p.Zone)
	if e != nil {
		return nil, errSnapshotPolicy
	}
	return l, nil
}

// Each selected local date has at most one occurrence. A nonexistent civil
// minute (spring transition) is skipped; an ambiguous minute is the earliest
// UTC instant. Search a bounded range of offsets around local noon, including
// non-hour and date-line transitions; never use the process-local timezone.
func (p snapshotPolicy) next(after time.Time) (time.Time, error) {
	l, e := p.location()
	if e != nil {
		return time.Time{}, e
	}
	y, m, d := after.In(l).Date()
	date := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	for i := 0; i <= 14; i++ {
		day := date.AddDate(0, 0, i)
		if p.Weekdays&(1<<uint(day.Weekday())) == 0 {
			continue
		}
		y, m, d = day.Date()
		civil := day.Add(time.Duration(p.Minute) * time.Minute)
		// Find all offsets actually used near this date. ZoneBounds avoids an
		// expensive minute-by-minute scan and also covers unusual offset changes.
		start, end := civil.Add(-48*time.Hour), civil.Add(48*time.Hour)
		var first time.Time
		for cursor := start; cursor.Before(end); {
			local := cursor.In(l)
			_, offset := local.Zone()
			candidate := civil.Add(-time.Duration(offset) * time.Second)
			z := candidate.In(l)
			zy, zm, zd := z.Date()
			if zy == y && zm == m && zd == d && z.Hour()*60+z.Minute() == p.Minute && z.Second() == 0 && (first.IsZero() || candidate.Before(first)) {
				first = candidate
			}
			_, until := local.ZoneBounds()
			if until.IsZero() || !until.After(cursor) {
				break
			}
			cursor = until
		}
		if !first.IsZero() && first.After(after) && first.UnixMilli() > 0 && first.UnixMilli() <= 253402300799999 {
			return first.UTC(), nil
		}
	}
	return time.Time{}, errSnapshotPolicy
}

func readSnapshotSchedule(ctx context.Context, q catalogueQuery) (snapshotSchedule, error) {
	s := snapshotSchedule{snapshotPolicy: defaultSnapshotPolicy(), Result: "never"}
	e := q.QueryRowContext(ctx, `SELECT enabled,weekdays,minute_of_day,timezone,retain_count,next_due,last_attempt,last_success,result FROM catalogue_backup_policy WHERE singleton=1`).Scan(&s.Enabled, &s.Weekdays, &s.Minute, &s.Zone, &s.Keep, &s.Next, &s.Attempt, &s.Success, &s.Result)
	if errors.Is(e, sql.ErrNoRows) {
		return s, nil
	}
	if e != nil {
		return s, e
	}
	s.Configured = true
	_, e = s.location()
	return s, e
}
func loadSnapshotSchedule(ctx context.Context, c *catalogue) (s snapshotSchedule, e error) {
	e = c.read(ctx, func(q *sql.Conn) error { var e error; s, e = readSnapshotSchedule(ctx, q); return e })
	return
}

// The same mutex admits policy changes, a manual request and scheduled work.
// A policy update during an active attempt is refused rather than silently
// applying different retention to an already-running operation. Cancellation
// is explicit, and the worker joins before the archive descriptors close.
type snapshotScheduler struct {
	ctx              context.Context
	archive          *archiveRoots
	path             string
	requireMount     bool
	mu               sync.Mutex
	active, stopping bool
	logged           time.Time                 // see began
	refused          atomic.Pointer[time.Time] // since when no backup can begin; read without mu
	wg               sync.WaitGroup
	cancel           context.CancelFunc
	wake             chan struct{}
	done             chan struct{}
}

func newSnapshotScheduler(ctx context.Context, r *archiveRoots, path string, requireMount bool) *snapshotScheduler {
	return &snapshotScheduler{ctx: ctx, archive: r, path: path, requireMount: requireMount, wake: make(chan struct{}, 1), done: make(chan struct{})}
}
func (s *snapshotScheduler) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}
func (s *snapshotScheduler) configure(ctx context.Context, p snapshotPolicy, now time.Time, expected string) error {
	if p.Keep == 0 {
		p.Enabled = false
	}
	if _, e := p.location(); e != nil {
		return e
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active || s.stopping || s.ctx.Err() != nil {
		return errWriterBusy
	}
	var next sql.NullInt64
	if p.Enabled {
		v, e := p.next(now)
		if e != nil {
			return e
		}
		next = sql.NullInt64{Int64: catalogueDeadline(v), Valid: true}
	}
	e := s.archive.catalogue.write(ctx, func(tx *sql.Tx) error {
		state, e := readSnapshotSchedule(ctx, tx)
		if e != nil {
			return e
		}
		if state.Configured && state.snapshotPolicy == p {
			return nil
		}
		if state.snapshotPolicy.token() != expected {
			return errStaleSettings
		}
		_, e = tx.ExecContext(ctx, `INSERT INTO catalogue_backup_policy(singleton,enabled,weekdays,minute_of_day,timezone,retain_count,next_due,result) VALUES(1,?,?,?,?,?,?,'never') ON CONFLICT(singleton) DO UPDATE SET enabled=excluded.enabled,weekdays=excluded.weekdays,minute_of_day=excluded.minute_of_day,timezone=excluded.timezone,retain_count=excluded.retain_count,next_due=excluded.next_due`, p.Enabled, p.Weekdays, p.Minute, p.Zone, p.Keep, next)
		return e
	})
	if e == nil {
		s.signal()
	}
	return e
}

// A durable claim precedes every attempt. On restart a previous running
// claim becomes interrupted, never success. A missed occurrence is coalesced
// into one attempt; the next deadline is calculated after the current time.
func (s *snapshotScheduler) recover(ctx context.Context) error {
	state, e := loadSnapshotSchedule(ctx, s.archive.catalogue)
	if e != nil || state.Result != "running" {
		return e
	}
	return s.archive.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `UPDATE catalogue_backup_policy SET result='interrupted',scheduled_result=CASE WHEN scheduled_result='running' THEN 'interrupted' ELSE scheduled_result END WHERE singleton=1 AND result='running'`)
		return e
	})
}
func (s *snapshotScheduler) claim(ctx context.Context, now time.Time, manual bool) (snapshotPolicy, bool, error) {
	state, e := loadSnapshotSchedule(ctx, s.archive.catalogue)
	if e != nil {
		return snapshotPolicy{}, false, e
	}
	due := state.Enabled && state.Next.Valid && state.Next.Int64 <= now.UnixMilli()
	if state.Result == "running" {
		return snapshotPolicy{}, false, errWriterBusy
	}
	if state.Enabled && !due {
		// No later time is ever stored, unless the clock was ahead for a while.
		// Without this, the next backup would wait for that wrong date.
		v, e := state.next(now)
		if e != nil {
			return snapshotPolicy{}, false, e
		}
		if at := catalogueDeadline(v); !state.Next.Valid || state.Next.Int64 > at {
			if e = s.archive.catalogue.write(ctx, func(tx *sql.Tx) error {
				return exactlyOne(tx.ExecContext(ctx, `UPDATE catalogue_backup_policy SET next_due=? WHERE singleton=1`, at))
			}); e != nil {
				return snapshotPolicy{}, false, e
			}
			state.Next = sql.NullInt64{Int64: at, Valid: true}
		}
	}
	if !manual && !due {
		return state.snapshotPolicy, false, nil
	}
	// Manual attempts are deliberately allowed while disabled, but may not prune.
	next := state.Next
	if due {
		v, e := state.next(now)
		if e != nil {
			return snapshotPolicy{}, false, e
		}
		next = sql.NullInt64{Int64: catalogueDeadline(v), Valid: true}
	}
	e = s.archive.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `INSERT INTO catalogue_backup_policy(singleton,enabled,weekdays,minute_of_day,timezone,retain_count,next_due,last_attempt,result,scheduled_result) VALUES(1,?,?,?,?,?,?,?,'running',CASE WHEN ? THEN 'running' ELSE 'never' END) ON CONFLICT(singleton) DO UPDATE SET next_due=excluded.next_due,last_attempt=excluded.last_attempt,result='running',scheduled_result=CASE WHEN ? THEN 'running' ELSE scheduled_result END`, state.Enabled, state.Weekdays, state.Minute, state.Zone, state.Keep, next, now.UnixMilli(), due, due)
		return e
	})
	return state.snapshotPolicy, e == nil, e
}
func (s *snapshotScheduler) perform(ctx context.Context, p snapshotPolicy, now time.Time) (result string, success bool) {
	var fault error
	defer func() {
		if fault != nil {
			result, success = snapshotFailure(fault), false
		}
	}()
	defer contained("backup", errCatalogue, &fault)
	checking("backup")
	ctx, cancel := context.WithTimeout(ctx, snapshotDuration)
	defer cancel()
	store, e := openSnapshotStore(s.archive, s.path, s.requireMount)
	if e != nil {
		return snapshotFailure(e), false
	}
	defer store.close()
	m, e := store.publish(ctx, now, nil)
	if e != nil {
		return snapshotFailure(e), false
	}
	// The scheduler mutex prevents a simultaneous change of policy while
	// active. Disabled or zero retention cannot authorize deletion.
	if p.Enabled && p.Keep > 0 {
		if e = store.prune(ctx, m, p.Keep, nil); e != nil {
			return "retention-incomplete", true
		}
	}
	return "success", true
}
func (s *snapshotScheduler) finish(result string, success bool, now time.Time) error {
	ctx := recording(context.Background())
	return s.archive.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `UPDATE catalogue_backup_policy SET result=?,last_success=CASE WHEN ? THEN ? ELSE last_success END,scheduled_result=CASE WHEN scheduled_result='running' THEN ? ELSE scheduled_result END WHERE singleton=1 AND result='running'`, result, success, now.UnixMilli(), result)
		return e
	})
}
func (s *snapshotScheduler) cancelAttempt() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active || s.cancel == nil {
		return false
	}
	s.cancel()
	return true
}

// start holds admission only through the durable claim; copying and rotating
// run outside the ordinary acquisition scheduler and its catalogue mutex.
func (s *snapshotScheduler) start(ctx context.Context, now time.Time, manual bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active || s.stopping || s.ctx.Err() != nil {
		if manual {
			return false, errWriterBusy
		}
		return false, nil
	}
	if e := s.recover(ctx); e != nil {
		return false, e
	}
	p, accepted, e := s.claim(ctx, now, manual)
	if e != nil || !accepted {
		return accepted, e
	}
	work, cancel := context.WithCancel(s.ctx)
	s.active = true
	s.cancel = cancel
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer s.archive.catalogue.stopOnFault("backup")
		defer cancel()
		defer func() {
			s.mu.Lock()
			s.active = false
			s.cancel = nil
			s.mu.Unlock()
		}()
		result, success := s.perform(work, p, now)
		if !success && work.Err() != nil {
			result = "interrupted"
		}
		if result == "success" {
			slog.Info("backup written and verified")
		} else if success {
			slog.Warn("backup written and verified, but older copies are left over", "result", result, "meaning", snapshotResultText(result))
		} else {
			slog.Warn("backup not completed", "result", result, "meaning", snapshotResultText(result))
		}
		if e := s.finish(result, success, time.Now()); e != nil {
			slog.Warn("the result of the backup could not be saved")
		}
	}()
	return true, nil
}

// began keeps in mind since when scheduled backups can't even begin. Nothing
// about that can be saved then.
func (s *snapshotScheduler) began(e error, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e == nil || s.ctx.Err() != nil {
		s.logged = time.Time{}
		s.refused.Store(nil)
		return
	}
	if s.refused.Load() == nil {
		s.refused.Store(&now)
	}
	if s.logged.IsZero() || now.Sub(s.logged) >= time.Hour {
		s.logged = now
		slog.Warn("a scheduled backup can't begin yet", "reason", failureReason(e))
	}
}

// stuck reports that no scheduled backup could begin for an hour. It is asked
// while the catalogue is in use, and start waits for the catalogue with mu held,
// so it must not wait for mu.
func (s *snapshotScheduler) stuck(now time.Time) bool {
	if s == nil {
		return false
	}
	since := s.refused.Load()
	return since != nil && now.Sub(*since) >= time.Hour
}

// A failed attempt is not retried repeatedly within a civil occurrence.
// A transient claim refusal is retried at the bounded polling interval;
// missed occurrences are coalesced and an explicit manual attempt is allowed.
func (s *snapshotScheduler) run() {
	defer close(s.done)
	defer s.archive.catalogue.stopOnFault("backup schedule")
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		if s.ctx.Err() != nil {
			break
		}
		ctx, cancel := context.WithTimeout(s.ctx, 2*time.Second)
		_, e := s.start(ctx, time.Now(), false)
		cancel()
		s.began(e, time.Now())
		select {
		case <-s.ctx.Done():
		case <-s.wake:
		case <-ticker.C:
		}
	}
	s.mu.Lock()
	s.stopping = true
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Unlock()
	s.wg.Wait()
}
