package podcairn

import (
	"database/sql"
	"errors"
	"testing"
	"time"
)

func TestNotificationLifecycleAndRevision(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	change := notificationSettingsChange{Provider: "gotify", Endpoint: "https://notify.example.invalid/message", Token: "fixture-only", CredentialAction: "replace", Enabled: true, Recovery: true}
	catMust(t, saveNotificationSettings(ctx, c, change))
	s, e := loadNotificationSettings(ctx, c)
	catMust(t, e)
	observe := func(o notificationObservation) {
		t.Helper()
		catMust(t, c.write(ctx, func(tx *sql.Tx) error { return observeNotification(ctx, tx, s, testPodcastID, "identity", o, now) }))
	}
	next := func(want string) notificationIncident {
		t.Helper()
		var v notificationIncident
		catMust(t, c.read(ctx, func(q *sql.Conn) error {
			v, e = nextNotification(ctx, q, s, now)
			if want == "" && errors.Is(e, sql.ErrNoRows) {
				return nil
			}
			return e
		}))
		if v.pending != want {
			t.Fatalf("pending %q want %q", v.pending, want)
		}
		return v
	}
	observe(notificationImpaired(1, 10000))
	opening := next("opening")
	observe(notificationImpaired(1, 9000))
	v := next("opening")
	if opening.event().ID != v.event().ID || v.count != 9000 {
		t.Fatal("duplicate occurrence")
	}
	catMust(t, finishNotification(ctx, c, v, notificationResult{Status: "connection-failed"}, now))
	next("")
	now = now.Add(time.Minute)
	v = next("opening")
	if v.event().ID != opening.event().ID {
		t.Fatal("changed retry ID")
	}
	observe(notificationUnknown)
	next("")
	observe(notificationImpaired(1, 9000))
	v = next("opening")
	catMust(t, finishNotification(ctx, c, v, notificationResult{Status: "accepted"}, now))
	next("")
	observe(notificationImpaired(2, 1))
	escalation := next("escalation")
	if escalation.event().ID == opening.event().ID {
		t.Fatal("escalation ID reused")
	}
	catMust(t, finishNotification(ctx, c, escalation, notificationResult{Status: "accepted"}, now))
	observe(notificationImpaired(1, 1))
	next("")
	observe(notificationUnknown)
	next("")
	observe(notificationHealthy)
	recovery := next("recovery")
	catMust(t, finishNotification(ctx, c, recovery, notificationResult{Status: "accepted"}, now))
	catalogueCount(t, c, "notification_incidents", 0)
	observe(notificationImpaired(2, 1))
	old := next("opening")
	if old.event().ID == opening.event().ID {
		t.Fatal("new occurrence reused ID")
	}
	change.Expected = s.Revision
	change.Endpoint = "https://other.example.invalid/message"
	change.Token = ""
	change.CredentialAction = "keep"
	if !errors.Is(saveNotificationSettings(ctx, c, change), errNotificationConfig) {
		t.Fatal("credential followed destination")
	}
	change.Token = "new-fixture"
	change.CredentialAction = "replace"
	catMust(t, saveNotificationSettings(ctx, c, change))
	s, e = loadNotificationSettings(ctx, c)
	catMust(t, e)
	next("")
	catMust(t, finishNotification(ctx, c, old, notificationResult{Status: "accepted"}, now))
	observe(notificationImpaired(2, 1))
	v = next("opening")
	if v.event().ID == old.event().ID || v.occurrence != old.occurrence {
		t.Fatal("revision did not isolate delivery")
	}
	observe(notificationSuppressed)
	catalogueCount(t, c, "notification_incidents", 0)
}

func TestNotificationTestAndRestore(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	now := time.Now().UTC()
	s, e := loadNotificationSettings(ctx, c)
	catMust(t, e)
	if s.Enabled || s.Revision != "" || !s.Recovery {
		t.Fatal("default configuration")
	}
	change := notificationSettingsChange{Provider: "gotify", Endpoint: "https://notify.example.invalid/message", Token: "synthetic-token", CredentialAction: "replace", Recovery: true}
	catMust(t, saveNotificationSettings(ctx, c, change))
	s, e = loadNotificationSettings(ctx, c)
	catMust(t, e)
	_, e = claimNotificationTest(ctx, c, s.Revision, now)
	catMust(t, e)
	if _, e = claimNotificationTest(ctx, c, s.Revision, now.Add(time.Minute)); !errors.Is(e, errNotificationTestRate) {
		t.Fatal("concurrent test admitted", e)
	}
	catMust(t, finishNotificationTest(ctx, c, s.Revision, now, "accepted"))
	s, e = loadNotificationSettings(ctx, c)
	catMust(t, e)
	if s.TestResult != "accepted" || s.LastSuccess.Valid {
		t.Fatal("test affected delivery state")
	}
	if _, e = claimNotificationTest(ctx, c, s.Revision, now.Add(time.Second)); !errors.Is(e, errNotificationTestRate) {
		t.Fatal("rate limit", e)
	}
	_, e = claimNotificationTest(ctx, c, s.Revision, now.Add(time.Minute))
	catMust(t, e)
	catMust(t, interruptNotificationTest(ctx, c))
	s, e = loadNotificationSettings(ctx, c)
	catMust(t, e)
	if s.TestResult != "interrupted" {
		t.Fatal("lost interrupted state")
	}
	change.Expected = s.Revision
	change.CredentialAction = "keep"
	change.Token = ""
	change.Enabled = true
	catMust(t, saveNotificationSettings(ctx, c, change))
	s, e = loadNotificationSettings(ctx, c)
	catMust(t, e)
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		return observeNotification(ctx, tx, s, testPodcastID, "integrity", notificationImpaired(2, 1), now)
	}))
	catMust(t, c.write(ctx, func(tx *sql.Tx) error { return sealRestoredNotifications(ctx, tx) }))
	restored, e := loadNotificationSettings(ctx, c)
	catMust(t, e)
	if restored.Enabled || !restored.ReviewRequired || restored.Destination.Token != "" || restored.Revision == s.Revision {
		t.Fatal("restore leaked delivery authority")
	}
	catalogueCount(t, c, "notification_incidents", 1)
	if _, e = claimNotificationTest(ctx, c, restored.Revision, now.Add(time.Hour)); !errors.Is(e, errStaleSettings) {
		t.Fatal("restored destination admitted", e)
	}
	if _, e = notificationAdmissionFor(c, s.Revision, false)(ctx, s.Destination); !errors.Is(e, errOutboundPolicy) {
		t.Fatal("old admission survived restore", e)
	}
	catMust(t, c.fullIntegrity(ctx))
}

func TestNotificationReceiverWideBackoff(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	now := time.Now()
	catMust(t, saveNotificationSettings(ctx, c, notificationSettingsChange{Provider: "webhook", Endpoint: "https://notify.example.invalid/events", CredentialAction: "clear", Enabled: true, Recovery: true}))
	s, e := loadNotificationSettings(ctx, c)
	catMust(t, e)
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		if e := observeNotification(ctx, tx, s, testPodcastID, "feed", notificationImpaired(1, 1), now); e != nil {
			return e
		}
		return observeNotification(ctx, tx, s, testPodcastID, "media", notificationImpaired(1, 1), now.Add(time.Millisecond))
	}))
	var v notificationIncident
	catMust(t, c.read(ctx, func(q *sql.Conn) error { var e error; v, e = nextNotification(ctx, q, s, now); return e }))
	catMust(t, finishNotification(ctx, c, v, notificationResult{Status: "rate-limited", RetryAfter: 10 * time.Minute}, now))
	s, e = loadNotificationSettings(ctx, c)
	catMust(t, e)
	if !s.BlockedUntil.Valid || s.BlockedUntil.Int64 != now.Add(10*time.Minute).UnixMilli() {
		t.Fatal("missing receiver-wide deadline")
	}
	catMust(t, c.read(ctx, func(q *sql.Conn) error {
		_, e := nextNotification(ctx, q, s, now.Add(time.Minute))
		if !errors.Is(e, sql.ErrNoRows) {
			t.Fatal("another incident bypassed receiver backoff", e)
		}
		return nil
	}))
	catMust(t, c.read(ctx, func(q *sql.Conn) error {
		var e error
		v, e = nextNotification(ctx, q, s, now.Add(10*time.Minute))
		return e
	}))
	if v.rule != "media" {
		t.Fatal("older eligible event did not receive fair turn", v.rule)
	}
	catMust(t, finishNotification(ctx, c, v, notificationResult{Status: "authentication-rejected"}, now.Add(10*time.Minute)))
	s, e = loadNotificationSettings(ctx, c)
	catMust(t, e)
	if s.BlockedUntil.Int64 != now.Add(70*time.Minute).UnixMilli() {
		t.Fatal("permanent rejection did not suspend receiver")
	}
}

func TestNotificationStorageRequirementPersistence(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	now := time.Now()
	available, reserved, floor := int64(100), int64(20), int64(50)
	d := operationalDevice{Roots: []string{"config", "media"}, State: "available", AvailableBytes: &available, ReservedBytes: &reserved, ReserveBytes: &floor, LastDeferral: &diskDeferral{Bytes: 80, Reason: "insufficient-headroom", Observed: now}}
	physical := storageNotificationSnapshot{devices: []operationalDevice{d}, rootReady: true}
	project := func(want string) {
		t.Helper()
		catMust(t, c.write(ctx, func(tx *sql.Tx) error {
			s, e := readNotificationSettings(ctx, tx)
			if e != nil {
				return e
			}
			return readGlobalNotificationEvidence(ctx, tx, physical, notificationUnknown, false, func(scope, rule string, o notificationObservation) error {
				if rule != "storage" {
					return nil
				}
				if o.state != want {
					t.Fatalf("storage state %s want %s", o.state, want)
				}
				if o.state == "active" && o.count != 1 {
					t.Fatal("shared device counted twice")
				}
				return observeNotification(ctx, tx, s, scope, rule, o, now)
			})
		}))
	}
	project("active")
	// Simulate lost in-memory ledger after restart; SQL is the authority for
	// the previously denied size, not merely nonzero free space.
	physical.devices[0].LastDeferral = nil
	project("active")
	physical.devices[0].State = "unknown"
	project("uncertain")
	physical.devices[0].State = "available"
	available = 200
	project("healthy")
	catalogueCount(t, c, "notification_incidents", 0)
}

func TestNotificationSQLConstraints(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	catMust(t, saveNotificationSettings(ctx, c, notificationSettingsChange{Provider: "webhook", Endpoint: "https://notify.example.invalid/events", CredentialAction: "clear", Enabled: true, Recovery: true}))
	s, e := loadNotificationSettings(ctx, c)
	catMust(t, e)
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		return observeNotification(ctx, tx, s, testPodcastID, "feed", notificationImpaired(1, 1), time.Now())
	}))
	for _, stmt := range []string{`UPDATE notification_incidents SET scope=''`, `UPDATE notification_incidents SET occurrence=NULL`, `UPDATE notification_incidents SET storage_media_need=1`, `UPDATE notification_incidents SET pending='recovery'`, `UPDATE notification_settings SET blocked_until=1`, `UPDATE notification_settings SET test_not_before=1`, `UPDATE notification_settings SET test_attempt=1,test_result='accepted'`, `UPDATE podcasts SET feed_failure_state='blocked'`, `UPDATE episodes SET acquisition_failures=2`} {
		catMust(t, c.read(ctx, func(q *sql.Conn) error {
			tx, e := q.BeginTx(ctx, nil)
			if e != nil {
				return e
			}
			defer tx.Rollback()
			if _, e = tx.Exec(stmt); e == nil {
				t.Errorf("accepted %s", stmt)
			}
			return nil
		}))
	}
	for _, stmt := range []string{`UPDATE notification_incidents SET delivery_revision='bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb'`, `UPDATE notification_settings SET endpoint='https://user@notify.example.invalid/events'`} {
		if e = c.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(stmt); return e }); e == nil {
			t.Errorf("checked invariant accepted %s", stmt)
		}
	}
	catMust(t, c.fullIntegrity(ctx))
}

// A message that the receiver refuses waits by itself, while others go on.
func TestRefusedMessageHoldsBackNoOther(t *testing.T) {
	for _, alone := range []bool{true, false} {
		ctx := t.Context()
		r, _, _ := syntheticArchive(t)
		c := r.catalogue
		seedCatalogue(t, c)
		now := time.Now()
		catMust(t, saveNotificationSettings(ctx, c, notificationSettingsChange{Provider: "webhook", Endpoint: "https://notify.example.invalid/events", CredentialAction: "clear", Enabled: true}))
		s, e := loadNotificationSettings(ctx, c)
		catMust(t, e)
		catMust(t, c.write(ctx, func(tx *sql.Tx) error {
			return errors.Join(observeNotification(ctx, tx, s, testPodcastID, "feed", notificationImpaired(1, 1), now), observeNotification(ctx, tx, s, testPodcastID, "media", notificationImpaired(1, 1), now.Add(time.Millisecond)))
		}))
		next := func(at time.Time) (v notificationIncident) {
			catMust(t, c.read(ctx, func(q *sql.Conn) error {
				s, e := readNotificationSettings(ctx, q)
				if e == nil {
					v, e = nextNotification(ctx, q, s, at)
				}
				if errors.Is(e, sql.ErrNoRows) {
					return nil
				}
				return e
			}))
			return v
		}
		first := next(now)
		catMust(t, finishNotification(ctx, c, first, notificationResult{Status: "request-rejected", Message: alone}, now))
		want := ""
		if alone {
			want = "media"
		}
		if v := next(now.Add(time.Minute)); first.rule != "feed" || v.rule != want {
			t.Fatal(alone, first.rule, v.rule)
		}
	}
}

// Evidence that arrives while a message is sent gets a message of its own.
func TestNotificationKeepsEvidenceDuringSending(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	catMust(t, saveNotificationSettings(ctx, c, notificationSettingsChange{Provider: "gotify", Endpoint: "https://notify.example.invalid/message", Token: "fixture-only", CredentialAction: "replace", Enabled: true}))
	s, e := loadNotificationSettings(ctx, c)
	catMust(t, e)
	observe := func(evidence int64) (v notificationIncident) {
		t.Helper()
		o := notificationImpaired(1, evidence)
		o.evidence = evidence
		catMust(t, c.write(ctx, func(tx *sql.Tx) error { return observeNotification(ctx, tx, s, testPodcastID, decisionRule, o, now) }))
		_ = c.read(ctx, func(q *sql.Conn) error { v, e = nextNotification(ctx, q, s, now); return e })
		return v
	}
	first := observe(1)
	observe(2)
	catMust(t, finishNotification(ctx, c, first, notificationResult{Status: "accepted"}, now))
	if again := observe(2); again.pending != "opening" || again.occurrence == first.occurrence {
		t.Fatal("never reported", again)
	}
}
