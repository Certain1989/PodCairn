package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// The private catalogue is the sole configuration authority. The credential
// is not a consumer token: only this transport reads it, and portable backup
// copies retain the catalogue's existing private access controls. Every
// restore clears the credential and disables the destination pending review.
type notificationSettings struct {
	Destination                                                        notificationDestination
	Revision                                                           string
	Enabled, Recovery, IncludeTitle, ReviewRequired                    bool
	LastSuccess, LastFailure, BlockedUntil, TestAttempt, TestNotBefore sql.NullInt64
	Failure, TestResult                                                string
	Notices                                                            noticeSchedule
	observed                                                           *func(scope, rule, state string) // told by every look at the problems
}

const notificationSettingsSQL = `SELECT revision,provider,endpoint,token,enabled,recovery,include_title,review_required,last_success,last_failure,coalesce(failure,''),blocked_until,test_attempt,test_not_before,coalesce(test_result,''),notices,notices_minute,notices_zone FROM notification_settings WHERE singleton=1`

func readNotificationSettings(ctx context.Context, q catalogueQuery) (notificationSettings, error) {
	s := notificationSettings{Recovery: true, Notices: noticeSchedule{noticesOff, 480, "UTC"}}
	e := q.QueryRowContext(ctx, notificationSettingsSQL).Scan(&s.Revision, &s.Destination.Provider, &s.Destination.Endpoint, &s.Destination.Token, &s.Enabled, &s.Recovery, &s.IncludeTitle, &s.ReviewRequired, &s.LastSuccess, &s.LastFailure, &s.Failure, &s.BlockedUntil, &s.TestAttempt, &s.TestNotBefore, &s.TestResult, &s.Notices.Mode, &s.Notices.Minute, &s.Notices.Zone)
	if errors.Is(e, sql.ErrNoRows) {
		return s, nil
	}
	if e != nil {
		return notificationSettings{}, e
	}
	normalized, e := normalizeNotificationConfiguration(s.Destination, s.Enabled)
	if e != nil || normalized != s.Destination || !rssID(s.Revision) || !s.Notices.valid() || s.Enabled && s.ReviewRequired {
		return notificationSettings{}, errNotificationConfig
	}
	return s, nil
}
func loadNotificationSettings(ctx context.Context, c *catalogue) (s notificationSettings, e error) {
	e = c.read(ctx, func(q *sql.Conn) error { var e error; s, e = readNotificationSettings(ctx, q); return e })
	return
}

type notificationSettingsChange struct {
	Expected, Provider, Endpoint, Token, CredentialAction string
	Enabled, Recovery, IncludeTitle, Review               bool
	Notices                                               *noticeSchedule // nil keeps the saved choice
}

// Save a complete new revision only for a material settings change. A token
// cannot silently follow an edit to the receiver URL or provider.
func saveNotificationSettings(ctx context.Context, c *catalogue, change notificationSettingsChange) error {
	return c.write(ctx, func(tx *sql.Tx) error {
		old, e := readNotificationSettings(ctx, tx)
		if e != nil {
			return e
		}
		if old.Revision != change.Expected {
			return errStaleSettings
		}
		d, e := normalizeNotificationConfiguration(notificationDestination{Provider: change.Provider, Endpoint: change.Endpoint}, false)
		if e != nil {
			return e
		}
		switch change.CredentialAction {
		case "keep":
			if change.Token != "" || old.Destination.Token != "" && (old.Destination.Provider != d.Provider || old.Destination.Endpoint != d.Endpoint) {
				return errNotificationConfig
			}
			d.Token = old.Destination.Token
		case "replace":
			if change.Token == "" {
				return errNotificationConfig
			}
			d.Token = change.Token
		case "clear":
			if change.Token != "" {
				return errNotificationConfig
			}
		default:
			return errNotificationConfig
		}
		if d, e = normalizeNotificationConfiguration(d, change.Enabled); e != nil {
			return e
		}
		if old.ReviewRequired && !change.Review {
			return errNotificationConfig
		}
		notices := old.Notices
		if change.Notices != nil {
			notices = *change.Notices
		}
		if !notices.valid() {
			return errNotificationConfig
		}
		if old.Revision != "" && old.Notices == notices && old.Destination == d && old.Enabled == change.Enabled && old.Recovery == change.Recovery && old.IncludeTitle == change.IncludeTitle && !old.ReviewRequired {
			return nil
		}
		revision, e := randomName("")
		if e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, `INSERT INTO notification_settings(singleton,revision,provider,endpoint,token,enabled,recovery,include_title,review_required,notices,notices_minute,notices_zone) VALUES(1,?,?,?,?,?,?,?,0,?,?,?) ON CONFLICT(singleton) DO UPDATE SET revision=excluded.revision,provider=excluded.provider,endpoint=excluded.endpoint,token=excluded.token,enabled=excluded.enabled,recovery=excluded.recovery,include_title=excluded.include_title,notices=excluded.notices,notices_minute=excluded.notices_minute,notices_zone=excluded.notices_zone,review_required=0,last_success=NULL,last_failure=NULL,failure=NULL,blocked_until=NULL,test_result=CASE WHEN test_attempt IS NULL THEN NULL ELSE 'superseded' END`, revision, d.Provider, d.Endpoint, d.Token, change.Enabled, change.Recovery, change.IncludeTitle, notices.Mode, notices.Minute, notices.Zone); e != nil {
			return e
		}
		if old.Failure == "rate-limited" && !old.ReviewRequired && sameReceiver(old.Destination, d) {
			// The pause that this receiver asked for goes on.
			if _, e = tx.ExecContext(ctx, `UPDATE notification_settings SET last_failure=?,failure=?,blocked_until=? WHERE singleton=1`, old.LastFailure, old.Failure, old.BlockedUntil); e != nil {
				return e
			}
		}
		if old.Enabled && change.Enabled && !old.ReviewRequired && sameReceiver(old.Destination, d) {
			c.sending.carried(old.Revision, revision)
			return keepNotificationDelivery(ctx, tx, old, revision, change.Recovery, old.Notices == notices)
		}
		return resetNotificationDelivery(ctx, tx)
	})
}

// sameReceiver reports whether messages go to the same place as before. For ntfy
// the address alone says so. A token of Gotify stands for an application, and one
// of a webhook can stand for anything.
func sameReceiver(a, b notificationDestination) bool {
	return a.Provider == b.Provider && a.Endpoint == b.Endpoint && (a.Token == b.Token || a.Provider == "ntfy")
}

// keepNotificationDelivery carries over what the same receiver was told, and
// what still waits for it, for example after a wrong token was corrected.
func keepNotificationDelivery(ctx context.Context, tx *sql.Tx, old notificationSettings, revision string, recovery, notices bool) error {
	const notice = `rule IN ('decision','quiet','summary')`
	if !notices {
		if e := resetNotifications(ctx, tx, notice); e != nil {
			return e
		}
	}
	if !recovery {
		if _, e := tx.ExecContext(ctx, `DELETE FROM notification_incidents WHERE state='resolved' AND NOT `+notice); e != nil {
			return e
		}
	}
	_, e := tx.ExecContext(ctx, `UPDATE notification_incidents SET delivery_revision=?,attempts=0,due_at=CASE WHEN pending!='' THEN event_at END WHERE delivery_revision=?`, revision, old.Revision)
	return e
}

// Reconfiguration preserves unresolved occurrence identities but removes all
// historical delivery authority. Active issues are re-admitted by a current
// evidence observation before they can be sent to a different destination.
func resetNotificationDelivery(ctx context.Context, tx *sql.Tx) error {
	return resetNotifications(ctx, tx, "1")
}

func resetNotifications(ctx context.Context, tx *sql.Tx, which string) error {
	_, e := tx.ExecContext(ctx, `DELETE FROM notification_incidents WHERE state='resolved' AND `+which+`; UPDATE notification_incidents SET delivery_revision='',delivered_severity=0,pending='',due_at=NULL,event_at=NULL,attempts=0 WHERE delivery_revision!='' AND `+which)
	return e
}

func sealRestoredNotifications(ctx context.Context, tx *sql.Tx) error {
	revision, e := randomName("")
	if e != nil {
		return e
	}
	if _, e = tx.ExecContext(ctx, `UPDATE notification_settings SET revision=?,enabled=0,review_required=1,token='',last_success=NULL,last_failure=NULL,failure=NULL,blocked_until=NULL,test_attempt=NULL,test_not_before=NULL,test_result=NULL`, revision); e != nil {
		return e
	}
	return resetNotificationDelivery(ctx, tx)
}

// A revision and the full exact endpoint/credential must still match at each
// transport admission. Test attempts are explicit and may run disabled but
// never on an unreviewed restored destination.
type notificationGuard func(context.Context, catalogueQuery) error

func notificationAdmissionFor(c *catalogue, revision string, test bool, guards ...notificationGuard) notificationAdmission {
	return func(ctx context.Context, d notificationDestination) (p trustedNetworkPolicy, e error) {
		e = c.read(ctx, func(q *sql.Conn) error {
			s, e := readNotificationSettings(ctx, q)
			if e != nil {
				return e
			}
			if s.Revision != revision || s.Destination != d || s.ReviewRequired || !test && !s.Enabled {
				return errOutboundPolicy
			}
			for _, guard := range guards {
				if e := guard(ctx, q); e != nil {
					return e
				}
			}
			p, e = readTrustedNetworkPolicy(ctx, q)
			return e
		})
		return
	}
}

var errNotificationTestRate = errors.New("notification test recently requested")

// Durable rate admission applies across edits and restarts. A crashed test
// is never automatically retried and is reported as interrupted on startup.
const notificationTestInterval = 30 * time.Second

// A pause that the receiver asked for holds for tests, too. After any other
// refusal, a test is how the operator finds out whether it is over.
var errNotificationPaused = errors.New("notification receiver asked for a pause")

func (s notificationSettings) paused(now time.Time) bool {
	return s.Failure == "rate-limited" && s.BlockedUntil.Valid && s.BlockedUntil.Int64 > now.UnixMilli()
}

func claimNotificationTest(ctx context.Context, c *catalogue, expected string, now time.Time) (s notificationSettings, e error) {
	corrected := false
	e = c.write(ctx, func(tx *sql.Tx) error {
		var e error
		s, e = readNotificationSettings(ctx, tx)
		if e != nil {
			return e
		}
		if s.Revision == "" || s.Revision != expected || s.ReviewRequired {
			return errStaleSettings
		}
		if _, e = normalizeNotificationDestination(s.Destination); e != nil {
			return e
		}
		if s.TestResult == "pending" {
			return errNotificationTestRate
		}
		if s.paused(now) {
			return errNotificationPaused
		}
		limit := catalogueDeadline(now.Add(notificationTestInterval))
		if s.TestNotBefore.Valid && s.TestNotBefore.Int64 > limit {
			// Persist once before refusing this request. Returning a rate
			// error inside the transaction would roll back the correction.
			_, e = tx.ExecContext(ctx, `UPDATE notification_settings SET test_not_before=? WHERE singleton=1 AND revision=?`, limit, s.Revision)
			corrected = e == nil
			return e
		}
		if s.TestNotBefore.Valid && now.UnixMilli() < s.TestNotBefore.Int64 {
			return errNotificationTestRate
		}
		_, e = tx.ExecContext(ctx, `UPDATE notification_settings SET test_attempt=?,test_not_before=?,test_result='pending' WHERE singleton=1 AND revision=?`, now.UnixMilli(), limit, s.Revision)
		return e
	})
	if e == nil && corrected {
		e = errNotificationTestRate
	}
	return
}

func finishNotificationTest(ctx context.Context, c *catalogue, revision string, now time.Time, status string) error {
	ctx = recording(ctx)
	return c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `UPDATE notification_settings SET test_result=? WHERE singleton=1 AND revision=? AND test_attempt=? AND test_result='pending'`, status, revision, now.UnixMilli())
		return e
	})
}

// receiverPause is what a receiver asked for in its answer to a test.
type receiverPause struct {
	receiver  notificationDestination
	at, until time.Time
}

// pauseReceiver keeps it for every message to this receiver, also if other
// settings were changed or another test was requested meanwhile.
func pauseReceiver(ctx context.Context, c *catalogue, p receiverPause) error {
	ctx = recording(ctx)
	return c.write(ctx, func(tx *sql.Tx) error {
		s, e := readNotificationSettings(ctx, tx)
		if e != nil || s.ReviewRequired || !sameReceiver(s.Destination, p.receiver) {
			return e
		}
		_, e = tx.ExecContext(ctx, `UPDATE notification_settings SET last_failure=?,failure='rate-limited',blocked_until=max(coalesce(blocked_until,0),?) WHERE singleton=1`, p.at.UnixMilli(), p.until.UnixMilli())
		return e
	})
}
func interruptNotificationTest(ctx context.Context, c *catalogue) error {
	s, e := loadNotificationSettings(ctx, c)
	if e != nil || s.TestResult != "pending" {
		return e
	}
	return c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `UPDATE notification_settings SET test_result='interrupted' WHERE test_result='pending'`)
		return e
	})
}
