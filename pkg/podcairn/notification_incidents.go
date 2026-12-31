package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// A source observation is explicit: absence of positive evidence is not
// recovery. Suppression (for example a paused subscription) is not recovery.
type notificationObservation struct {
	state                       string
	severity                    int
	count                       int64
	storageConfig, storageMedia int64
	evidence                    int64 // notices only: newest evidence, in milliseconds
}

func notificationImpaired(severity int, count int64) notificationObservation {
	return notificationObservation{state: "active", severity: severity, count: count}
}

var notificationHealthy = notificationObservation{state: "healthy"}
var notificationUnknown = notificationObservation{state: "uncertain"}
var notificationSuppressed = notificationObservation{state: "suppressed"}

type notificationIncident struct {
	scope, rule, occurrence, state, revision, pending   string
	first, count, storageConfig, storageMedia, evidence int64
	severity, delivered, attempts                       int
	due, eventAt                                        sql.NullInt64
}

const notificationIncidentColumns = `scope,rule,occurrence,first_at,state,severity,affected_count,delivery_revision,delivered_severity,pending,due_at,event_at,attempts,storage_config_need,storage_media_need,evidence_at`

func scanNotificationIncident(row interface{ Scan(...any) error }) (v notificationIncident, e error) {
	e = row.Scan(&v.scope, &v.rule, &v.occurrence, &v.first, &v.state, &v.severity, &v.count, &v.revision, &v.delivered, &v.pending, &v.due, &v.eventAt, &v.attempts, &v.storageConfig, &v.storageMedia, &v.evidence)
	return
}
func (v *notificationIncident) queue(transition string, now time.Time) {
	v.pending = transition
	v.attempts = 0
	v.eventAt = sql.NullInt64{Int64: now.UnixMilli(), Valid: true}
	v.due = v.eventAt
}
func (v *notificationIncident) clearPending() {
	v.pending = ""
	v.attempts = 0
	v.eventAt = sql.NullInt64{}
	v.due = sql.NullInt64{}
}

// awaitNext prepares a problem whose end the receiver has not been told, while
// it isn't known whether it is there. If it isn't, its end is reported as that of
// the same occurrence. If it is, it is a problem of its own.
func (v *notificationIncident) awaitNext(now time.Time) {
	v.first, v.state, v.severity, v.delivered, v.evidence = now.UnixMilli(), "uncertain", 1, 0, endUnreported
	v.clearPending()
}

// awaits holds after awaitNext.
func (v *notificationIncident) awaits() bool {
	return v.state == "uncertain" && v.delivered == 0 && v.pending == "" && v.evidence == endUnreported
}

// endUnreported marks this in the column that only notices use otherwise.
const endUnreported = 1

// openIncidentSQL holds for a problem that is there, or was when it could last
// be told. One whose end was already seen doesn't count until it is seen again.
const openIncidentSQL = `(state!='resolved' AND NOT (state='uncertain' AND evidence_at=1))`

func deleteNotificationIncident(ctx context.Context, tx *sql.Tx, scope, rule string) error {
	_, e := tx.ExecContext(ctx, `DELETE FROM notification_incidents WHERE scope=? AND rule=?`, scope, rule)
	return e
}
func writeNotificationIncident(ctx context.Context, tx *sql.Tx, v notificationIncident) error {
	_, e := tx.ExecContext(ctx, `INSERT INTO notification_incidents(scope,podcast_id,rule,occurrence,first_at,state,severity,affected_count,delivery_revision,delivered_severity,pending,due_at,event_at,attempts,storage_config_need,storage_media_need,evidence_at) VALUES(?,nullif(?,''),?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(scope,rule) DO UPDATE SET occurrence=excluded.occurrence,first_at=excluded.first_at,state=excluded.state,severity=excluded.severity,affected_count=excluded.affected_count,delivery_revision=excluded.delivery_revision,delivered_severity=excluded.delivered_severity,pending=excluded.pending,due_at=excluded.due_at,event_at=excluded.event_at,attempts=excluded.attempts,storage_config_need=excluded.storage_config_need,storage_media_need=excluded.storage_media_need,evidence_at=excluded.evidence_at`, v.scope, v.scope, v.rule, v.occurrence, v.first, v.state, v.severity, v.count, v.revision, v.delivered, v.pending, v.due, v.eventAt, v.attempts, v.storageConfig, v.storageMedia, v.evidence)
	return e
}

// Called in the same short transaction as source evidence selection. At most
// one row per scope/rule; a repeated observation never creates a new event.
func observeNotification(ctx context.Context, tx *sql.Tx, s notificationSettings, scope, rule string, o notificationObservation, now time.Time) error {
	_, e := projectNotification(ctx, tx, tx, s, scope, rule, o, now)
	return e
}

// A read-only probe avoids idle journal reservation and writes. The worker
// repeats the source queries under write admission before changing evidence.
func projectNotification(ctx context.Context, q catalogueQuery, tx *sql.Tx, s notificationSettings, scope, rule string, o notificationObservation, now time.Time) (bool, error) {
	v, e := scanNotificationIncident(q.QueryRowContext(ctx, `SELECT `+notificationIncidentColumns+` FROM notification_incidents WHERE scope=? AND rule=?`, scope, rule))
	exists := e == nil
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return false, e
	}
	old := v
	if s.observed != nil {
		(*s.observed)(scope, rule, o.state)
	}
	remove := func() (bool, error) {
		if tx == nil {
			return true, nil
		}
		return true, deleteNotificationIncident(ctx, tx, scope, rule)
	}
	switch o.state {
	case "suppressed":
		if exists {
			return remove()
		}
		return false, nil
	case "uncertain":
		if !exists {
			return false, nil
		}
		if v.state == "resolved" {
			v.awaitNext(now)
		}
		v.state = "uncertain"
	case "healthy":
		if !exists {
			return false, nil
		}
		if v.state == "resolved" {
			if now.Sub(catalogueTime(v.eventAt)) > 7*24*time.Hour {
				return remove()
			}
			return false, nil
		}
		if !s.Enabled || !s.Recovery || v.revision != s.Revision || v.delivered == 0 && v.evidence != endUnreported {
			return remove()
		}
		v.delivered = max(v.delivered, 1)
		v.state = "resolved"
		v.queue("recovery", now)
	case "active":
		if exists && (v.state == "resolved" || v.awaits()) {
			v.awaitNext(now)
			if v.occurrence, e = randomName(""); e != nil {
				return false, e
			}
		} else if !exists {
			if tx == nil {
				return true, nil
			}
			occurrence, e := randomName("")
			if e != nil {
				return false, e
			}
			v = notificationIncident{scope: scope, rule: rule, occurrence: occurrence, first: now.UnixMilli()}
		}
		if o.evidence > v.evidence {
			// Something new since the last notice, even if older choices
			// still wait. An undelivered one simply covers it as well.
			if v.delivered > 0 {
				occurrence, e := randomName("")
				if e != nil {
					return false, e
				}
				v.occurrence, v.first, v.delivered = occurrence, now.UnixMilli(), 0
			}
			v.evidence = o.evidence
		}
		v.state = "active"
		v.severity = max(v.severity, o.severity)
		v.count = min(max(o.count, 1), 1000000000)
		if s.Enabled && (v.revision != s.Revision || v.delivered == 0 && v.pending == "") {
			if v.revision != s.Revision && v.evidence == endUnreported {
				v.evidence = 0 // another receiver knows nothing of it
			}
			if v.revision != s.Revision {
				// Another receiver, or one that is told everything anew.
				if v.occurrence, e = randomName(""); e != nil {
					return false, e
				}
			}
			v.revision = s.Revision
			v.delivered = 0
			v.queue("opening", now)
		} else if s.Enabled && v.delivered == 1 && v.severity == 2 && v.pending == "" {
			v.queue("escalation", now)
		}
	default:
		return false, errNotificationConfig
	}
	if rule == "storage" {
		v.storageConfig, v.storageMedia = o.storageConfig, o.storageMedia
	}
	if v == old {
		return false, nil
	}
	if tx == nil {
		return true, nil
	}
	return true, writeNotificationIncident(ctx, tx, v)
}

func (v notificationIncident) event() notificationEvent {
	category := v.rule
	severity := "warning"
	if v.severity == 2 {
		severity = "critical"
	} else if noticeRule(v.rule) {
		severity = "info"
	}
	count := v.count
	if v.pending == "recovery" {
		severity = "info"
		count = 0
	}
	return notificationEvent{ID: catalogueDigest([]byte(v.occurrence + "\x00" + v.pending))[:32], Category: category, Transition: v.pending, Severity: severity, Count: count, OccurredAt: catalogueTime(v.eventAt)}
}

// Correct implausibly future scheduling deadlines without altering event
// identity, occurrence time or the observed receiver failure. The worker
// checks a sparse due index and writes only when correction is necessary.
// A bounded batch leaves unrelated eligible work available each turn.
func loadNotificationSchedule(ctx context.Context, c *catalogue, now time.Time) (s notificationSettings, err error) {
	limit := catalogueDeadline(now.Add(time.Hour))
	testLimit := catalogueDeadline(now.Add(notificationTestInterval))
	var future bool
	err = c.read(ctx, func(q *sql.Conn) error {
		var e error
		s, e = readNotificationSettings(ctx, q)
		if e != nil || !s.Enabled {
			return e
		}
		return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM notification_incidents WHERE delivery_revision=? AND pending!='' AND state!='uncertain' AND due_at>?)`, s.Revision, limit).Scan(&future)
	})
	if err != nil {
		return
	}
	if !future && (!s.Enabled || !s.BlockedUntil.Valid || s.BlockedUntil.Int64 <= limit) && (!s.TestNotBefore.Valid || s.TestNotBefore.Int64 <= testLimit || s.TestResult == "pending") {
		return
	}
	err = c.write(ctx, func(tx *sql.Tx) error {
		var e error
		s, e = readNotificationSettings(ctx, tx)
		if e != nil {
			return e
		}
		if s.Enabled && s.BlockedUntil.Valid && s.BlockedUntil.Int64 > limit {
			if _, e = tx.ExecContext(ctx, `UPDATE notification_settings SET blocked_until=? WHERE singleton=1 AND revision=?`, limit, s.Revision); e != nil {
				return e
			}
			s.BlockedUntil.Int64 = limit
		}
		if s.TestNotBefore.Valid && s.TestNotBefore.Int64 > testLimit && s.TestResult != "pending" {
			if _, e = tx.ExecContext(ctx, `UPDATE notification_settings SET test_not_before=? WHERE singleton=1 AND revision=?`, testLimit, s.Revision); e != nil {
				return e
			}
			s.TestNotBefore.Int64 = testLimit
		}
		if !s.Enabled {
			return nil
		}
		_, e = tx.ExecContext(ctx, `UPDATE notification_incidents SET due_at=?1 WHERE occurrence IN (SELECT occurrence FROM notification_incidents WHERE delivery_revision=?2 AND pending!='' AND state!='uncertain' AND due_at>?1 ORDER BY due_at,occurrence LIMIT 256)`, limit, s.Revision)
		return e
	})
	return
}

func nextNotification(ctx context.Context, q catalogueQuery, s notificationSettings, now time.Time) (notificationIncident, error) {
	if !s.Enabled || s.BlockedUntil.Valid && now.UnixMilli() < s.BlockedUntil.Int64 {
		return notificationIncident{}, sql.ErrNoRows
	}
	return scanNotificationIncident(q.QueryRowContext(ctx, `SELECT `+notificationIncidentColumns+` FROM notification_incidents WHERE delivery_revision=? AND pending!='' AND state!='uncertain' AND due_at<=? ORDER BY due_at,occurrence LIMIT 1`, s.Revision, now.UnixMilli()))
}

// receiverWide holds for a refusal that says something about every message.
func (r notificationResult) receiverWide() bool {
	switch r.Status {
	case "rate-limited":
		return true
	case "invalid-configuration", "destination-denied", "tls-rejected", "authentication-rejected", "redirect-rejected", "request-rejected":
		return !r.Message
	}
	return false
}

// delay is the wait after so many attempts without success.
func (r notificationResult) delay(attempts int) time.Duration {
	delay := min(time.Hour, time.Minute*time.Duration(1<<(min(attempts, 7)-1)))
	switch r.Status {
	case "invalid-event", "invalid-configuration", "destination-denied", "tls-rejected", "authentication-rejected", "redirect-rejected", "request-rejected":
		delay = time.Hour
	}
	return max(delay, min(r.RetryAfter, time.Hour))
}

// A single sender owns attempts; commit only if its exact pending transition
// still exists. Never mark an older destination or superseded event delivered.
func finishNotification(ctx context.Context, c *catalogue, attempt notificationIncident, result notificationResult, now time.Time) error {
	ctx = recording(ctx)
	if !c.lockFor(ctx, &c.sending.looking) {
		return errWriterBusy
	}
	defer c.sending.looking.Unlock()
	return c.write(ctx, func(tx *sql.Tx) error {
		s, e := readNotificationSettings(ctx, tx)
		if e != nil {
			return e
		}
		same, ended, aside := c.sending.outcome(attempt.revision, s.Revision)
		moved := s.Revision != attempt.revision // other settings of the same receiver
		delay, wide := result.delay(attempt.attempts+1), result.receiverWide()
		if wide && (!moved || result.Status == "rate-limited" && !s.ReviewRequired && c.sending.sentTo(s.Destination)) {
			// It holds for every message, whatever became of this one. Other
			// refusals may be over with the changed settings.
			if _, e = tx.ExecContext(ctx, `UPDATE notification_settings SET last_failure=?,failure=?,blocked_until=? WHERE singleton=1`, now.UnixMilli(), result.Status, now.Add(delay).UnixMilli()); e != nil {
				return e
			}
		}
		if !s.Enabled || !same || moved && result.Status != "accepted" {
			return nil
		}
		attempt.revision = s.Revision
		if result.Status == "accepted" { // whatever became of the problem meanwhile
			if _, e = tx.ExecContext(ctx, `UPDATE notification_settings SET last_success=?,last_failure=NULL,failure=NULL,blocked_until=NULL WHERE singleton=1 AND revision=?`, now.UnixMilli(), s.Revision); e != nil {
				return e
			}
		}
		v, e := scanNotificationIncident(tx.QueryRowContext(ctx, `SELECT `+notificationIncidentColumns+` FROM notification_incidents WHERE scope=? AND rule=?`, attempt.scope, attempt.rule))
		if errors.Is(e, sql.ErrNoRows) {
			if result.Status != "accepted" || attempt.pending != "opening" || noticeRule(attempt.rule) || !ended || aside {
				return nil
			}
			// It ended while its first message was sent. What was set aside, or
			// whose podcast is gone, stays silent.
			if attempt.scope != "" {
				var there bool
				if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM podcasts WHERE podcast_id=?)`, attempt.scope).Scan(&there); e != nil || !there {
					return e
				}
			}
			attempt.awaitNext(now)
			return writeNotificationIncident(ctx, tx, attempt)
		}
		if e != nil {
			return e
		}
		if moved {
			attempt.attempts = v.attempts // counted anew
		}
		if v.occurrence != attempt.occurrence || v.revision != attempt.revision || v.pending != attempt.pending || v.eventAt != attempt.eventAt || v.attempts != attempt.attempts {
			if result.Status == "accepted" && attempt.pending == "recovery" && (v.occurrence == attempt.occurrence || v.state == "resolved") {
				// The end was told. It was seen again or uncertain meanwhile, or
				// the problem was back for a moment, which wasn't told.
				return deleteNotificationIncident(ctx, tx, v.scope, v.rule)
			}
			if result.Status == "accepted" && attempt.pending != "escalation" && !noticeRule(v.rule) && v.revision == attempt.revision && v.occurrence != attempt.occurrence && v.delivered == 0 {
				v.evidence = 0
				if attempt.pending == "opening" && !aside {
					v.evidence = endUnreported
				}
				return writeNotificationIncident(ctx, tx, v)
			}
			return nil
		}
		if result.Status == "accepted" {
			if v.pending == "recovery" {
				e = deleteNotificationIncident(ctx, tx, v.scope, v.rule)
			} else {
				// The attempted severity, not the current possibly escalated severity.
				v.delivered = attempt.severity
				v.evidence = attempt.evidence // what came while it was sent is not in it
				v.clearPending()
				if v.delivered < v.severity {
					v.queue("escalation", now)
				}
				e = writeNotificationIncident(ctx, tx, v)
			}
			return e
		}
		v.attempts = min(v.attempts+1, 7)
		v.due = sql.NullInt64{Int64: now.Add(delay).UnixMilli(), Valid: true}
		if e = writeNotificationIncident(ctx, tx, v); e != nil || wide || result.Status == notificationUndecided {
			return e
		}
		_, e = tx.ExecContext(ctx, `UPDATE notification_settings SET last_failure=?,failure=?,blocked_until=NULL WHERE singleton=1 AND revision=?`, now.UnixMilli(), result.Status, s.Revision)
		return e
	})
}
