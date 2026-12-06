package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func TestNotificationLifecycleAndRevision(t *testing.T) {
	ctx := context.Background()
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
	ctx := context.Background()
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
