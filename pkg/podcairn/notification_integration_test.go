package podcairn

import (
	"context"
	"database/sql"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestNotificationSourceEvidence(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	catMust(t, recordSubscriptionFailure(ctx, c, testPodcastID, "feed", 0, now))
	observe := func(at time.Time) notificationObservation {
		t.Helper()
		var got notificationObservation
		catMust(t, c.read(ctx, func(q *sql.Conn) error {
			return readPodcastNotificationEvidence(ctx, q, testPodcastID, at, func(_, rule string, o notificationObservation) error {
				if rule == "feed" {
					got = o
				}
				return nil
			})
		}))
		return got
	}
	if got := observe(now.Add(2 * time.Hour)); got != notificationUnknown {
		t.Fatal("one attempt is not sustained", got)
	}
	catMust(t, recordSubscriptionFailure(ctx, c, testPodcastID, "feed", 0, now.Add(time.Hour)))
	if got := observe(now.Add(time.Hour)); got != notificationImpaired(1, 1) {
		t.Fatal("sustained actual failure omitted", got)
	}
	// A stale generation cannot record a new failure, and a local deferral is not a failed request.
	catMust(t, recordSubscriptionFailure(ctx, c, testPodcastID, "feed", 99, now.Add(2*time.Hour)))
	if notificationActualFailure(errUpstreamDeferred) || notificationActualFailure(errWriterBusy) || notificationActualFailure(context.Canceled) {
		t.Fatal("local deferral treated as request failure")
	}
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `UPDATE podcasts SET paused=1 WHERE podcast_id=?`, testPodcastID)
		return e
	}))
	if got := observe(now.Add(2 * time.Hour)); got != notificationSuppressed {
		t.Fatal("paused acquisition must suppress", got)
	}
}

func TestNotificationManagementAndExplicitTest(t *testing.T) {
	ctx := context.Background()
	app, _ := nativeManagementApp(t, nativeManagementFeed)
	c := app.Roots.catalogue
	app.notifications = newNotificationWorker(ctx, app)
	app.notifications.ready.Store(true)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	session := sessionFor(t, g)
	path := "/settings/notifications"
	credential := "synthetic-notification-credential"
	get := func() string {
		r := protectedRequest("GET", path, nil)
		r.AddCookie(session.cookie)
		w := request(h, r)
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal(w.Code, w.Header())
		}
		return w.Body.String()
	}
	if body := get(); !strings.Contains(body, "Operational delivery disabled") {
		t.Fatal("disabled default missing")
	}
	values := url.Values{"action": {"save"}, "revision": {""}, "provider": {"gotify"}, "endpoint": {"https://notify.example.invalid/message"}, "token": {credential}, "credential": {"replace"}, "recovery": {"yes"}, "confirm": {"yes"}}
	if w := request(h, postRequest(path, session, values)); w.Code != 303 {
		t.Fatal(w.Code, w.Body.String())
	}
	s, e := loadNotificationSettings(ctx, c)
	catMust(t, e)
	if s.Enabled || s.Destination.Token != credential || s.TestAttempt.Valid {
		t.Fatal("save sent test or enabled delivery")
	}
	if body := get(); strings.Contains(body, credential) || !strings.Contains(body, "Send test notification") {
		t.Fatal("credential disclosure or missing test control")
	}
	test := url.Values{"action": {"test"}, "revision": {s.Revision}}
	if w := request(h, postRequest(path, testSession{session.cookie, "bad"}, test)); w.Code != 403 {
		t.Fatal("CSRF", w.Code)
	}
	if w := request(h, postRequest(path, session, test)); w.Code != 303 {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := request(h, postRequest(path, session, test)); w.Code != 429 {
		t.Fatal("test rate", w.Code)
	}
	calls := 0
	app.notifications.send = func(ctx context.Context, d notificationDestination, event notificationEvent, admit notificationAdmission) notificationResult {
		calls++
		if event.Category != "test" || event.Transition != "test" || d.Token != credential {
			t.Fatal("wrong test envelope")
		}
		_, e := admit(ctx, d)
		catMust(t, e)
		return notificationResult{Status: "accepted"}
	}
	catMust(t, app.notifications.step(time.Now()))
	catMust(t, app.notifications.step(time.Now()))
	s, e = loadNotificationSettings(ctx, c)
	catMust(t, e)
	if calls != 1 || s.TestResult != "accepted" || s.LastSuccess.Valid || s.Enabled {
		t.Fatal("test altered operational delivery", calls, s.TestResult)
	}
	if body := get(); strings.Contains(body, credential) || !strings.Contains(body, "accepted") {
		t.Fatal("test status or privacy")
	}
}
