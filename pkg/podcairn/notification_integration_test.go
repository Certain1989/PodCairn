package podcairn

import (
	"context"
	"database/sql"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNotificationSourceEvidence(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	catMust(t, recordSubscriptionFailure(ctx, c, testPodcastID, "feed", 0, 0, errOutboundFetch, now))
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
	catMust(t, recordSubscriptionFailure(ctx, c, testPodcastID, "feed", 0, 0, errOutboundFetch, now.Add(time.Hour)))
	if got := observe(now.Add(time.Hour)); got != notificationImpaired(1, 1) {
		t.Fatal("sustained actual failure omitted", got)
	}
	// A stale generation cannot record a new failure, and a local deferral is not a failed request.
	catMust(t, recordSubscriptionFailure(ctx, c, testPodcastID, "feed", 99, 0, errOutboundFetch, now.Add(2*time.Hour)))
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
	ctx := t.Context()
	app, _ := nativeManagementApp(t, nativeManagementFeed)
	c := app.Roots.catalogue
	c.requestWait = time.Second // the length of the wait is not the subject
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
	if body := get(); !strings.Contains(body, "Notifications are off.") {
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
	// Contention must produce a safe refusal without granting any mutation
	// authority. Once admission is free, that same stale request must get 409.
	stale := url.Values{"action": {"save"}, "revision": {""}, "provider": {"gotify"}, "endpoint": {"https://notify.example.invalid/message"}, "credential": {"keep"}, "enabled": {"yes"}, "recovery": {"yes"}, "confirm": {"yes"}}
	c.mu.Lock()
	busy := request(h, postRequest(path, session, stale))
	c.mu.Unlock()
	if busy.Code != 503 || !strings.Contains(busy.Body.String(), "It is not certain that this was saved") || strings.Contains(busy.Body.String(), credential) {
		t.Fatal("contended notification save did not safely refuse", busy.Code)
	}
	if w := request(h, postRequest(path, session, stale)); w.Code != 409 || !strings.Contains(w.Body.String(), "The settings changed or have to be checked first") || strings.Contains(w.Body.String(), credential) {
		t.Fatal("stale notification save did not safely refuse", w.Code)
	}
	unchanged, e := loadNotificationSettings(ctx, c)
	catMust(t, e)
	if unchanged != s {
		t.Fatal("refused notification save mutated settings")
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

func notificationEvidenceForTest(t *testing.T, c *catalogue, id, rule string, now time.Time) notificationObservation {
	t.Helper()
	var got notificationObservation
	catMust(t, c.read(t.Context(), func(q *sql.Conn) error {
		return readPodcastNotificationEvidence(t.Context(), q, id, now, func(_, r string, o notificationObservation) error {
			if r == rule {
				got = o
			}
			return nil
		})
	}))
	return got
}

func TestNotificationProducerRecovery(t *testing.T) {
	ctx := t.Context()
	app, id := nativeManagementApp(t, nativeManagementFeed)
	c := app.Roots.catalogue
	now := time.Now()
	check := func(rule string, want notificationObservation) {
		t.Helper()
		if got := notificationEvidenceForTest(t, c, id, rule, now); got != want {
			t.Fatalf("%s evidence: %+v want %+v", rule, got, want)
		}
	}
	check("feed", notificationHealthy)
	check("media", notificationHealthy)
	fail := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		resp := syntheticResponse(req, nil, "text/plain")
		resp.StatusCode = http.StatusForbidden
		return resp, nil
	})
	if e := refreshCatalogue(ctx, app.Roots, fail, id, nil); e == nil {
		t.Fatal("forbidden feed accepted")
	}
	check("feed", notificationImpaired(1, 1))
	catMust(t, saveNotificationSettings(ctx, c, notificationSettingsChange{Provider: "webhook", Endpoint: "https://notify.example.invalid/events", CredentialAction: "clear", Enabled: true, Recovery: true}))
	w := newNotificationWorker(ctx, app)
	catMust(t, w.reconcile(now, id))
	s, e := loadNotificationSettings(ctx, c)
	catMust(t, e)
	var v notificationIncident
	catMust(t, c.read(ctx, func(q *sql.Conn) error { var e error; v, e = nextNotification(ctx, q, s, now); return e }))
	catMust(t, finishNotification(ctx, c, v, notificationResult{Status: "accepted"}, now))
	// Replacing the source is not evidence that the earlier failure recovered.
	catMust(t, rotateCatalogueSource(ctx, c, id, "https://example.invalid/replacement"))
	check("feed", notificationUnknown)
	catMust(t, w.reconcile(now, id))
	var state, pending string
	catMust(t, c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT state,pending FROM notification_incidents WHERE scope=? AND rule='feed'`, id).Scan(&state, &pending)
	}))
	if state != "uncertain" || pending != "" {
		t.Fatal("false recovery on source rotation", state, pending)
	}
	catMust(t, recordSubscriptionFailure(ctx, c, id, "feed", 0, 0, &mediaHTTPFailure{status: 403}, now))
	check("feed", notificationUnknown)
	catMust(t, refreshCatalogue(ctx, app.Roots, app.Client, id, nil))
	check("feed", notificationHealthy)
	catMust(t, w.reconcile(now, id))
	catMust(t, c.read(ctx, func(q *sql.Conn) error {
		var e error
		v, e = scanNotificationIncident(q.QueryRowContext(ctx, `SELECT `+notificationIncidentColumns+` FROM notification_incidents WHERE scope=? AND rule='feed'`, id))
		return e
	}))
	if v.pending != "recovery" {
		t.Fatal("accepted replacement did not recover", v.pending)
	}
	catMust(t, finishNotification(ctx, c, v, notificationResult{Status: "accepted"}, now))
	// The actual media producer records an immediate definite failure; a
	// successful native ingest of the same recording clears that evidence.
	app, id = nativeManagementApp(t, nativeManagementFeed)
	c = app.Roots.catalogue
	j, e := nextCatalogueJob(ctx, c, id)
	catMust(t, e)
	if e = ingestCatalogueEpisode(ctx, app.Roots, fail, j); e == nil {
		t.Fatal("forbidden media accepted")
	}
	check("media", notificationImpaired(1, 1))
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	ok := fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, "audio/mpeg"), nil })
	j, e = nextCatalogueJob(ctx, c, id)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, app.Roots, ok, j))
	check("media", notificationHealthy)
	catMust(t, c.fullIntegrity(ctx))
}

func TestNotificationCompanionProducer(t *testing.T) {
	ctx := t.Context()
	decl := `<podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/>`
	r, _ := companionPendingFixture(t, decl)
	c := r.catalogue
	status := http.StatusForbidden
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		resp := syntheticResponse(req, []byte("Synthetic transcript"), "text/plain")
		resp.StatusCode = status
		return resp, nil
	})
	acquire := func(wantError bool) {
		t.Helper()
		_, e := acquireCompanion(ctx, r, client, testPodcastID, newPassBudget())
		if (e != nil) != wantError {
			t.Fatalf("acquire: %v", e)
		}
	}
	check := func(want notificationObservation) {
		t.Helper()
		if got := notificationEvidenceForTest(t, c, testPodcastID, "companion", time.Now()); got != want {
			t.Fatalf("companion: %+v want %+v", got, want)
		}
	}
	forceDue := func() {
		t.Helper()
		catMust(t, c.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.Exec(`UPDATE companion_assets SET retry_at=0 WHERE state='pending'; UPDATE companion_declarations SET next_at=0,retry_at=0`)
			return e
		}))
	}
	check(notificationHealthy)
	acquire(true)
	check(notificationImpaired(1, 1))
	status = http.StatusOK
	forceDue()
	acquire(false)
	check(notificationHealthy)
	status = http.StatusForbidden
	forceDue()
	acquire(true)
	check(notificationImpaired(1, 1))
	// A later snapshot that withdraws the declaration does not prove a
	// successful refresh of its still-retained previous representation, but
	// nothing is missing either: the reminder ends without a recovery message.
	f, e := ParseFeed([]byte(`<rss><channel><title>Example</title><item><title>Episode</title><guid>synthetic-episode</guid><enclosure url="https://example.invalid/audio.mp3" type="audio/mpeg"/></item></channel></rss>`))
	catMust(t, e)
	m, e := loadCatalogueMeta(ctx, c, testPodcastID)
	catMust(t, e)
	catMust(t, mergeCatalogueFeed(ctx, c, testPodcastID, testCatalogueFeedScope(int64(m.Generation)), f))
	check(notificationSuppressed)
	catMust(t, c.fullIntegrity(ctx))
}

func TestNotificationWorkerSourceAdmissionAndIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	app, id := nativeManagementApp(t, nativeManagementFeed)
	c := app.Roots.catalogue
	fail := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		resp := syntheticResponse(req, nil, "text/plain")
		resp.StatusCode = 403
		return resp, nil
	})
	if e := refreshCatalogue(ctx, app.Roots, fail, id, nil); e == nil {
		t.Fatal("expected failure")
	}
	catMust(t, saveNotificationSettings(ctx, c, notificationSettingsChange{Provider: "webhook", Endpoint: "https://notify.example.invalid/events", CredentialAction: "clear", Enabled: true, Recovery: true}))
	w := newNotificationWorker(ctx, app)
	entered, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	var admittedAfterChange bool
	w.send = func(ctx context.Context, d notificationDestination, event notificationEvent, admit notificationAdmission) notificationResult {
		if event.Category != "feed" {
			return notificationResult{Status: "accepted"}
		}
		if _, e := admit(ctx, d); e != nil {
			return notificationResult{Status: "destination-denied"}
		}
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
			return notificationResult{Status: "cancelled"}
		}
		_, e := admit(ctx, d)
		admittedAfterChange = e == nil
		return notificationResult{Status: "destination-denied"}
	}
	// Isolate the source incident, not unrelated host storage or scheduler state.
	now := time.Now()
	w.nextGlobal = now.Add(time.Hour)
	finished := make(chan error, 1)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	wg.Go(func() { finished <- w.step(now) })
	select {
	case <-entered:
	case e := <-finished:
		t.Fatal("delivery did not reach admission", e)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// The worker is blocked at a simulated receiver boundary. Real archive
	// work and management writes must proceed while it is outstanding.
	work := make(chan error, 1)
	wg.Go(func() { work <- refreshCatalogue(ctx, app.Roots, app.Client, id, nil) })
	select {
	case e := <-work:
		catMust(t, e)
	case <-time.After(4 * time.Second):
		t.Fatal("receiver blocked archive work")
	}
	_, e := setCataloguePause(ctx, app.Roots, id, true, nil)
	catMust(t, e)
	close(release)
	select {
	case e := <-finished:
		catMust(t, e)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if admittedAfterChange {
		t.Fatal("superseded incident reached transport admission")
	}
	s, e := loadNotificationSettings(ctx, c)
	catMust(t, e)
	if s.LastFailure.Valid || s.LastSuccess.Valid {
		t.Fatal("superseded event changed delivery status")
	}
	catMust(t, w.reconcile(time.Now(), id))
	catalogueCount(t, c, "notification_incidents", 0)
}

func TestConditionalFeedRecoversRecordedFailure(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	const etag = `"synthetic-revision"`
	full := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		resp := syntheticResponse(req, []byte(nativeManagementFeed), "application/rss+xml")
		resp.Header.Set("ETag", etag)
		return resp, nil
	})
	id, err := createCatalogueSubscription(ctx, r, full, "https://example.invalid/feed")
	catMust(t, err)
	c := r.catalogue
	now := time.Now()
	catMust(t, saveNotificationSettings(ctx, c, notificationSettingsChange{Provider: "webhook", Endpoint: "https://notify.example.invalid/events", CredentialAction: "clear", Enabled: true, Recovery: true}))
	failure := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		resp := syntheticResponse(req, nil, "text/plain")
		resp.StatusCode = http.StatusForbidden
		return resp, nil
	})
	if err := refreshCatalogue(ctx, r, failure, id, nil); err == nil {
		t.Fatal("failed response accepted")
	}
	project := func() notificationIncident {
		t.Helper()
		var incident notificationIncident
		catMust(t, c.write(ctx, func(tx *sql.Tx) error {
			s, err := readNotificationSettings(ctx, tx)
			if err != nil {
				return err
			}
			if err = observePodcastNotifications(ctx, tx, s, id, now); err != nil {
				return err
			}
			incident, err = scanNotificationIncident(tx.QueryRowContext(ctx, `SELECT `+notificationIncidentColumns+` FROM notification_incidents WHERE scope=? AND rule='feed'`, id))
			return err
		}))
		return incident
	}
	opening := project()
	if opening.pending != "opening" {
		t.Fatal("missing opening incident", opening.pending)
	}
	catMust(t, finishNotification(ctx, c, opening, notificationResult{Status: "accepted"}, now))
	before, err := loadCatalogueMeta(ctx, c, id)
	catMust(t, err)
	unchanged := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("If-None-Match") != etag {
			t.Fatal("accepted validator missing")
		}
		resp := syntheticResponse(req, nil, "application/rss+xml")
		resp.StatusCode = http.StatusNotModified
		return resp, nil
	})
	catMust(t, refreshCatalogue(ctx, r, unchanged, id, nil))
	after, err := loadCatalogueMeta(ctx, c, id)
	catMust(t, err)
	if after.Generation != before.Generation || after.SourceGeneration != before.SourceGeneration {
		t.Fatal("conditional refresh changed accepted identity")
	}
	if got := notificationEvidenceForTest(t, c, id, "feed", now); got != notificationHealthy {
		t.Fatal("conditional success left failure evidence", got)
	}
	recovery := project()
	if recovery.pending != "recovery" || recovery.occurrence != opening.occurrence {
		t.Fatal("incorrect incident recovery", recovery.pending)
	}
}
