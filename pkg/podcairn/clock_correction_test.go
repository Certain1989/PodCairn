package podcairn

import (
	"database/sql"
	"errors"
	"testing"
	"time"
)

func TestNotificationClockCorrection(t *testing.T) {
	for _, status := range []string{"connection-failed", "rate-limited", "authentication-rejected"} {
		t.Run(status, func(t *testing.T) {
			ctx := t.Context()
			r, config, media := syntheticArchive(t)
			c := r.catalogue
			seedCatalogue(t, c)
			now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
			ahead := now.Add(7 * 24 * time.Hour)
			catMust(t, saveNotificationSettings(ctx, c, notificationSettingsChange{Provider: "webhook", Endpoint: "https://notify.example.invalid/events", CredentialAction: "clear", Enabled: true, Recovery: true}))
			s, e := loadNotificationSettings(ctx, c)
			catMust(t, e)
			catMust(t, c.write(ctx, func(tx *sql.Tx) error {
				return observeNotification(ctx, tx, s, testPodcastID, "feed", notificationImpaired(1, 1), ahead)
			}))
			next := func(at time.Time, want bool) notificationIncident {
				t.Helper()
				s, e = loadNotificationSchedule(ctx, c, at)
				catMust(t, e)
				var v notificationIncident
				err := c.read(ctx, func(q *sql.Conn) error { var e error; v, e = nextNotification(ctx, q, s, at); return e })
				if want {
					catMust(t, err)
				} else if !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("unexpected due event: %v", err)
				}
				return v
			}
			first := next(ahead, true)
			catMust(t, finishNotification(ctx, c, first, notificationResult{Status: status}, ahead))
			next(ahead.Add(time.Second), false)
			next(now, false)
			if !s.LastFailure.Valid || s.LastFailure.Int64 != ahead.UnixMilli() {
				t.Fatal("failure observation changed")
			}
			if s.BlockedUntil.Valid && s.BlockedUntil.Int64 != now.Add(time.Hour).UnixMilli() {
				t.Fatal("receiver deadline not bounded")
			}
			catMust(t, r.Close())
			r, e = acquireArchiveRoots(ctx, config, media, false)
			catMust(t, e)
			defer r.Close()
			c = r.catalogue
			next(now.Add(time.Minute), false)
			next(now.Add(time.Hour-time.Millisecond), false)
			got := next(now.Add(time.Hour), true)
			if got.event().ID != first.event().ID || got.eventAt != first.eventAt || got.attempts != 1 {
				t.Fatal("retry changed event evidence")
			}
			catMust(t, c.fullIntegrity(ctx))
		})
	}
}

func TestNotificationTestClockCorrection(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	c := r.catalogue
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ahead := now.Add(7 * 24 * time.Hour)
	catMust(t, saveNotificationSettings(ctx, c, notificationSettingsChange{Provider: "webhook", Endpoint: "https://notify.example.invalid/events", CredentialAction: "clear"}))
	s, e := loadNotificationSettings(ctx, c)
	catMust(t, e)
	_, e = claimNotificationTest(ctx, c, s.Revision, ahead)
	catMust(t, e)
	refused := func(at time.Time) {
		t.Helper()
		if _, e := claimNotificationTest(ctx, c, s.Revision, at); !errors.Is(e, errNotificationTestRate) {
			t.Fatalf("expected throttle: %v", e)
		}
	}
	refused(now.Add(time.Hour)) // An unresolved send is never replayed.
	catMust(t, finishNotificationTest(ctx, c, s.Revision, ahead, "accepted"))
	refused(now)
	s, e = loadNotificationSettings(ctx, c)
	catMust(t, e)
	if s.TestAttempt.Int64 != ahead.UnixMilli() || s.TestResult != "accepted" || s.TestNotBefore.Int64 != now.Add(notificationTestInterval).UnixMilli() {
		t.Fatal("test observation or throttle changed incorrectly")
	}
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	c = r.catalogue
	refused(now.Add(notificationTestInterval - time.Millisecond))
	_, e = claimNotificationTest(ctx, c, s.Revision, now.Add(notificationTestInterval))
	catMust(t, e)
	refused(now.Add(time.Hour))
	catMust(t, interruptNotificationTest(ctx, c))
	catMust(t, c.fullIntegrity(ctx))
}

func TestCompanionPendingClockCorrection(t *testing.T) {
	ctx := t.Context()
	r, _ := companionPendingFixture(t, `<podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/>`)
	c := r.catalogue
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ahead := now.Add(7 * 24 * time.Hour)
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE companion_assets SET retry_at=? WHERE state='pending'`, ahead.Add(time.Minute).UnixMilli())
		return e
	}))
	due := func(at time.Time, want bool) {
		t.Helper()
		ids, e := dueCompanionPodcasts(ctx, c, at)
		catMust(t, e)
		if (len(ids) == 1) != want || want && ids[0] != testPodcastID {
			t.Fatalf("unexpected due podcasts: %v", ids)
		}
	}
	due(ahead, false)
	due(now, false)
	due(now.Add(time.Minute), false)
	due(now.Add(time.Hour-time.Millisecond), false)
	due(now.Add(time.Hour), true)
	catMust(t, c.fullIntegrity(ctx))
}

func TestHeldRequalificationClockCorrection(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	c := r.catalogue
	nativeIngestFixture(t, r, media, 1)
	j, e := nextCatalogueJob(ctx, c, testPodcastID)
	catMust(t, e)
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE episodes SET phase='held',error_code='media-or-name-unqualified' WHERE episode_id=?`, j.id)
		return e
	}))
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ahead := now.Add(7 * 24 * time.Hour)
	due := func(at time.Time, want string) {
		t.Helper()
		id, e := scheduledRequalification(ctx, c, testPodcastID, at)
		catMust(t, e)
		if id != want {
			t.Fatalf("got %q, want %q", id, want)
		}
	}
	due(ahead, j.id)
	due(ahead.Add(time.Minute), "")
	due(now, "")
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	c = r.catalogue
	due(now.Add(requalificationInterval-time.Millisecond), "")
	due(now.Add(requalificationInterval), j.id)
	// An answer without audio waits a day, whatever the clock said, and longer
	// the longer nothing else has come.
	assessed := func(at time.Time, reason string, since time.Duration) {
		t.Helper()
		catMust(t, c.write(ctx, func(tx *sql.Tx) error {
			if _, e := tx.Exec(`UPDATE episodes SET error_code=?`, reason); e != nil {
				return e
			}
			_, e := tx.Exec(`INSERT OR REPLACE INTO media_assessments(episode_id,rules,first_at,assessed_at) VALUES(?,?,?,?)`, j.id, mediaRules, at.Add(-since).UnixMilli(), at.UnixMilli())
			return e
		}))
	}
	later := now.Add(48 * time.Hour)
	assessed(later.Add(-time.Hour), "unqualified-media", 0)
	due(later, "")
	due(later.Add(assessedRetryInterval), j.id)
	assessed(later.Add(100*24*time.Hour), "unqualified-media", 0)
	due(later.Add(assessedRetryInterval+requalificationInterval), j.id)
	later = later.Add(200 * 24 * time.Hour)
	assessed(later, "unrecognized-audio-format", 4*24*time.Hour)
	due(later.Add(4*24*time.Hour-time.Minute), "")
	due(later.Add(4*24*time.Hour+time.Minute), j.id)
	later = later.Add(200 * 24 * time.Hour)
	assessed(later, "media-inspection-limit", 150*24*time.Hour)
	due(later.Add(assessedRetryLimit-time.Minute), "")
	due(later.Add(assessedRetryLimit+time.Minute), j.id)
	// A decision about the audio itself stands until the checks change.
	later = later.Add(200 * 24 * time.Hour)
	assessed(later, "unqualified-media-codec", 0)
	due(later.Add(100*24*time.Hour), "")
	catMust(t, c.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM media_assessments`); return e }))
	due(later.Add(100*24*time.Hour), j.id)
	catMust(t, c.fullIntegrity(ctx))
}

func TestVerificationClockCorrection(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	c := r.catalogue
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ahead := now.Add(7 * 24 * time.Hour)
	raw := nativeIngestFixture(t, r, media, 2)
	for range 2 {
		catMust(t, runIngestBoundary(ctx, r, raw, nil))
	}
	rows, e := verificationRows(ctx, c, "", "")
	catMust(t, e)
	if len(rows) != 2 {
		t.Fatal(rows)
	}
	v, e := loadVerificationTarget(ctx, c, rows[0].podcast, rows[0].episode)
	catMust(t, e)
	run := func(interval time.Duration, at time.Time, yield bool) {
		t.Helper()
		catMust(t, runScheduledVerification(ctx, r, interval, at, v.size, func() bool { return yield }))
	}
	state := func(want time.Time, wantCursor string, wantCount int) {
		t.Helper()
		var at int64
		var cursor string
		var count int
		catMust(t, c.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT verification_started,verification_cursor,(SELECT count(*) FROM episodes WHERE checked_at IS NOT NULL) FROM archive`).Scan(&at, &cursor, &count)
		}))
		if at != want.UnixMilli() || cursor != wantCursor || count != wantCount {
			t.Fatalf("unexpected state %d %q %d", at, cursor, count)
		}
	}
	run(24*time.Hour, ahead, false)
	state(ahead, rows[0].episode, 1)
	run(0, now, false)
	state(ahead, rows[0].episode, 1)
	run(24*time.Hour, now, true)
	state(ahead, rows[0].episode, 1)
	run(24*time.Hour, now, false)
	state(now, rows[0].episode, 1)
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	c = r.catalogue
	run(24*time.Hour, now.Add(time.Hour), false)
	state(now, rows[0].episode, 1)
	run(24*time.Hour, now.Add(24*time.Hour), false)
	state(now.Add(24*time.Hour), "", 2)
	var wrapped int
	catMust(t, c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT verification_wrapped FROM archive WHERE singleton=1`).Scan(&wrapped)
	}))
	if wrapped&(1<<verificationClassAudio) == 0 {
		t.Fatal("completed audio cursor did not record its sweep wrap", wrapped)
	}
}
