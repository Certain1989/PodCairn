package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func hintTestObservation(t *testing.T, c *catalogue, id string) (string, sql.NullInt64) {
	t.Helper()
	var status string
	var checked sql.NullInt64
	catMust(t, c.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT verification_status,checked_at FROM episodes WHERE episode_id=?`, id).Scan(&status, &checked)
	}))
	return status, checked
}

func hintTestIncidentCount(t *testing.T, c *catalogue) int {
	t.Helper()
	var n int
	catMust(t, c.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT count(*) FROM notification_incidents`).Scan(&n)
	}))
	return n
}

func TestRSSIntegrityHintIsReadOnlyThenCheckedOnNativeLane(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	nativeIngestFixture(t, r, media, 1)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
	_, _, e = verifyCatalogueEpisodeCursor(ctx, r, testPodcastID, j.id, maxEpisodeBytes, false)
	catMust(t, e)
	ns, e := loadNotificationSettings(ctx, r.catalogue)
	catMust(t, e)
	catMust(t, saveNotificationSettings(ctx, r.catalogue, notificationSettingsChange{Expected: ns.Revision, Provider: "webhook", Endpoint: "https://notify.invalid/podcairn", CredentialAction: "clear", Enabled: true, Recovery: true}))
	settings, e := r.settings.read(ctx)
	catMust(t, e)
	on := "true"
	settings, e = r.settings.save(ctx, settings.revision, map[string]*string{"VERIFY_RSS_HINTS": &on}, nil)
	catMust(t, e)
	prefs, _, e := resolveLocalPreferences(settings.saved, nil)
	catMust(t, e)
	r.configuration = r.configuration.withPreferences(prefs, settings.revision)
	var scheduler *archiveScheduler
	var application *App
	nativeCtx, stopNative := context.WithCancel(ctx)
	t.Cleanup(stopNative)
	g := newRSSNativeTLSConfigured(t, r, func(_ *httptest.Server, app *App) {
		application = app
		feed := []byte(`<rss version="2.0"><channel><title>Example</title><item><guid>sample-0</guid><title>Episode 0</title><pubDate>Mon, 05 Jan 2026 00:00:00 GMT</pubDate><enclosure url="https://example.invalid/media/0" length="` + fmt.Sprint(len(raw)) + `" type="audio/mpeg"/></item></channel></rss>`)
		app.Client = fixtureHTTP(func(req *http.Request) (*http.Response, error) {
			return syntheticResponse(req, feed, "application/rss+xml"), nil
		})
		app.notifications = newNotificationWorker(ctx, app)
		app.notifications.send = func(context.Context, notificationDestination, notificationEvent, notificationAdmission) notificationResult {
			return notificationResult{Status: "accepted"}
		}
		scheduler = newScheduler(nativeCtx, app)
		scheduler.verifyInterval = 24 * time.Hour
		scheduler.rssHintsEnabled = true
		app.scheduler = scheduler
		app.rss.hint = scheduler.enqueueRSSHint
	})
	g.action(t, "/settings/distribution", "enable", "", 303)
	manage := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, manage, "enable", "", 303)
	cred := g.action(t, manage, "create", "", 200)
	if code, _, _ := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", rssTestCredential{}, nil, nil); code != 401 {
		t.Fatal("unauthorized RSS request changed", code)
	}
	if scheduler.rssHints.len() != 0 {
		t.Fatal("unauthorized RSS request admitted an integrity hint")
	}
	mediaTarget, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
	catMust(t, e)
	mediaRoot, folder := r.media, mediaTarget.folder
	if mediaTarget.protected {
		mediaRoot, folder = r.private, protectedFolder(testPodcastID)
	}
	path := filepath.Join(anchorDir(mediaRoot), folder, mediaTarget.name)
	// Complete an actual ordinary sweep before removing the original. The
	// fresh interval retains only unused budget for later RSS hints.
	for turns := 0; turns < 8 && scheduler.hintWindow.completed.IsZero(); turns++ {
		scheduler.dispatchMedia(nil, mediaWork{verification: true})
	}
	if scheduler.hintWindow.completed.IsZero() {
		t.Fatal("ordinary verification interval was not established")
	}
	// A definite size mismatch on an owned regular file also admits a
	// read-only hint. A repaired file must not create a false incident.
	statusBeforeSize, checkedBeforeSize := hintTestObservation(t, r.catalogue, j.id)
	incidentsBeforeSize := hintTestIncidentCount(t, r.catalogue)
	catMust(t, os.WriteFile(path, raw[:len(raw)-1], os.FileMode(r.permissions.fileMode(mediaTarget.protected))))
	if code, _, _ := g.exchange(t, "GET", "/archive/"+testPodcastID+"/media/"+j.id, cred, nil, nil); code != 404 || scheduler.rssHints.len() != 1 {
		t.Fatal("definite size mismatch did not admit a hint without changing RSS refusal", code)
	}
	if status, checked := hintTestObservation(t, r.catalogue, j.id); status != statusBeforeSize || checked != checkedBeforeSize || hintTestIncidentCount(t, r.catalogue) != incidentsBeforeSize {
		t.Fatal("size mismatch RSS request changed durable evidence")
	}
	catMust(t, os.WriteFile(path, raw, os.FileMode(r.permissions.fileMode(mediaTarget.protected))))
	w, ok := scheduler.reserveRSSHint(ctx, time.Now())
	if !ok {
		t.Fatal("size mismatch hint not reserved")
	}
	scheduler.dispatchMedia(nil, w)
	if got, _ := hintTestObservation(t, r.catalogue, j.id); got != "verified" || hintTestIncidentCount(t, r.catalogue) != incidentsBeforeSize {
		t.Fatal("repaired file generated false incident", got)
	}
	if e = os.Remove(path); e != nil {
		entries, _ := os.ReadDir(filepath.Join(anchorDir(mediaRoot), folder))
		t.Fatalf("remove target %q (protected=%t): %v; directory=%v", path, mediaTarget.protected, e, entries)
	}
	beforeStatus, beforeChecked := hintTestObservation(t, r.catalogue, j.id)
	beforeIncidents := hintTestIncidentCount(t, r.catalogue)
	scheduler.rssHintsEnabled = false
	code, _, _ := g.exchange(t, "GET", "/archive/"+testPodcastID+"/media/"+j.id, cred, nil, nil)
	if code != 404 || scheduler.rssHints.len() != 0 {
		t.Fatal("disabled hint setting changed RSS behavior or admitted a hint", code)
	}
	if status, checked := hintTestObservation(t, r.catalogue, j.id); status != beforeStatus || checked != beforeChecked || hintTestIncidentCount(t, r.catalogue) != beforeIncidents {
		t.Fatal("disabled RSS hint path changed durable evidence")
	}
	scheduler.rssHintsEnabled = true
	code, _, _ = g.exchange(t, "GET", "/archive/"+testPodcastID+"/media/"+j.id, cred, nil, nil)
	if code != 404 {
		t.Fatalf("missing original response changed: %d", code)
	}
	afterStatus, afterChecked := hintTestObservation(t, r.catalogue, j.id)
	if beforeStatus != afterStatus || beforeChecked != afterChecked || beforeIncidents != hintTestIncidentCount(t, r.catalogue) {
		t.Fatal("RSS request changed durable archive or notification state")
	}
	if scheduler.rssHints.len() != 1 {
		t.Fatalf("missing integrity hint not admitted: %d", scheduler.rssHints.len())
	}
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		scheduler.runNative(time.Hour, 10*time.Millisecond)
	}()
	// A genuine writer-busy attempt is retried after the queue's existing
	// 30-second delay. Permit one such retry, while still requiring checked
	// evidence and the complete native notification/recovery lifecycle.
	deadline := time.After(40 * time.Second)
	for scheduler.rssHints.len() != 0 {
		select {
		case <-deadline:
			stopNative()
			<-runDone
			t.Fatal("native coordinator did not process queued RSS hint")
		case <-time.After(10 * time.Millisecond):
		}
	}
	stopNative()
	<-runDone
	h := verificationHint{key: verificationHintKey{archive: r.id, podcast: testPodcastID, object: j.id, digest: mediaTarget.hash, class: verificationClassAudio, size: mediaTarget.size}}
	if got, _ := hintTestObservation(t, r.catalogue, j.id); got != "missing" {
		t.Fatal("checked worker did not record stable missing evidence", got)
	}
	catMust(t, application.notifications.reconcile(time.Now(), testPodcastID))
	var incidentState, incidentPending string
	catMust(t, r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT state,pending FROM notification_incidents WHERE scope=? AND rule='integrity'`, testPodcastID).Scan(&incidentState, &incidentPending)
	}))
	if incidentState != "active" || incidentPending != "opening" {
		t.Fatal("checked damage did not create its grouped notification incident", incidentState, incidentPending)
	}
	catMust(t, application.notifications.step(time.Now().Add(time.Second)))
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT pending FROM notification_incidents WHERE scope=? AND rule='integrity'`, testPodcastID).Scan(&incidentPending)
	}))
	if incidentPending != "" {
		t.Fatal("synthetic accepted opening was not recorded", incidentPending)
	}
	if code, _, body := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil); code != 200 || bytes.Contains(body, []byte("/media/"+j.id)) {
		t.Fatal("damaged original should remain omitted from the feed", code)
	}
	catMust(t, os.WriteFile(path, raw, 0600))
	catMust(t, os.Chmod(path, os.FileMode(r.permissions.fileMode(mediaTarget.protected))))
	h.key.policy = scheduler.rssHintPolicy(ctx)
	// Recovery is checked by the real management verification job through
	// the native coordinator. A known damaged item cannot depend on RSS
	// to rediscover it: it has already been excluded from delivery.
	recoveryCtx, stopRecovery := context.WithCancel(ctx)
	defer stopRecovery()
	recoveryScheduler := newScheduler(recoveryCtx, application)
	ids, e := recoveryScheduler.enqueue([]schedulerJob{{kind: "verify", podcastID: testPodcastID, episode: j.id}})
	catMust(t, e)
	recoveryDone := make(chan struct{})
	go func() { defer close(recoveryDone); recoveryScheduler.runNative(time.Hour, time.Hour) }()
	recoveryDeadline := time.Now().Add(10 * time.Second)
	for recoveryScheduler.jobStatus(ids[0]) != "verified" && time.Now().Before(recoveryDeadline) {
		time.Sleep(10 * time.Millisecond)
	}
	stopRecovery()
	<-recoveryDone
	if recoveryScheduler.jobStatus(ids[0]) != "verified" {
		t.Fatal("native recovery verification did not complete", recoveryScheduler.jobStatus(ids[0]))
	}
	if got, _ := hintTestObservation(t, r.catalogue, j.id); got != "verified" {
		t.Fatal("checked recovery did not restore positive evidence", got)
	}
	catMust(t, application.notifications.reconcile(time.Now().Add(time.Second), testPodcastID))
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT state,pending FROM notification_incidents WHERE scope=? AND rule='integrity'`, testPodcastID).Scan(&incidentState, &incidentPending)
	}))
	if incidentState != "resolved" || incidentPending != "recovery" {
		t.Fatal("positive recheck did not resolve the damage incident", incidentState, incidentPending)
	}
	code, _, body := g.exchange(t, "GET", "/archive/"+testPodcastID+"/media/"+j.id, cred, nil, nil)
	if code != 200 || !bytes.Equal(body, raw) {
		t.Fatal("verified original not served after recovery", code)
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
	if !scheduler.rssHints.enqueue(h, time.Now()) {
		t.Fatal("could not enqueue async coordinator hint")
	}
	scheduler.mediaResults = make(chan mediaWorkResult, 1)
	w, ok = scheduler.reserveRSSHint(ctx, time.Now())
	if !ok {
		t.Fatal("hint had no remaining shared allowance")
	}
	scheduler.dispatchMedia(nil, w)
	if scheduler.mediaActive == "" {
		t.Fatal("RSS hint worker did not acquire the shared media lane")
	}
	select {
	case result := <-scheduler.mediaResults:
		scheduler.mediaActive = ""
		scheduler.applyMediaResult(nil, result)
	case <-time.After(5 * time.Second):
		t.Fatal("RSS hint worker did not return a result")
	}
	if scheduler.rssHints.len() != 0 {
		t.Fatal("coordinator did not account for completed RSS hint")
	}
}

// Exercise the actual authenticated file-companion producer, not an injected
// queue entry. A read may request a check; only checked native work establishes
// damage or recovery and changes durable notification evidence.
func TestRSSFileCompanionHintChecksIncidentAndRecovery(t *testing.T) {
	ctx := t.Context()
	r, media := companionPendingFixture(t, `<podcast:transcript url="https://example.invalid/transcript" type="text/plain"/>`)
	original := []byte("Ordinary synthetic transcript.")
	catMust(t, runCompanionBoundaryBody(t, r, original, nil))
	var asset string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT asset_id FROM companion_files`).Scan(&asset)
	}))
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(audio), j))
	ns, e := loadNotificationSettings(ctx, r.catalogue)
	catMust(t, e)
	catMust(t, saveNotificationSettings(ctx, r.catalogue, notificationSettingsChange{Expected: ns.Revision, Provider: "webhook", Endpoint: "https://notify.invalid/podcairn", CredentialAction: "clear", Enabled: true, Recovery: true}))
	var scheduler *archiveScheduler
	var worker *notificationWorker
	g := newRSSNativeTLSConfigured(t, r, func(_ *httptest.Server, app *App) {
		worker = newNotificationWorker(ctx, app)
		worker.send = func(context.Context, notificationDestination, notificationEvent, notificationAdmission) notificationResult {
			return notificationResult{Status: "accepted"}
		}
		app.notifications = worker
		scheduler = newScheduler(ctx, app)
		scheduler.verifyInterval, scheduler.rssHintsEnabled = 24*time.Hour, true
		app.scheduler = scheduler
		app.rss.hint = scheduler.enqueueRSSHint
	})
	g.action(t, "/settings/distribution", "enable", "", 303)
	manage := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, manage, "enable", "", 303)
	cred := g.action(t, manage, "create", "", 200)
	route := "/archive/" + testPodcastID + "/asset/" + asset
	path := filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), companionFilename(asset))
	type observation struct {
		status  string
		digest  sql.NullString
		checked int64
	}
	observe := func() (v observation) {
		t.Helper()
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT status,observed_sha256,checked_at FROM companion_file_observations WHERE asset_id=?`, asset).Scan(&v.status, &v.digest, &v.checked)
		}))
		return v
	}
	for turns := 0; turns < 8 && scheduler.hintWindow.completed.IsZero(); turns++ {
		scheduler.dispatchMedia(nil, mediaWork{verification: true})
	}
	if scheduler.hintWindow.completed.IsZero() || observe().status != "verified" {
		t.Fatal("initial ordinary verification did not establish file evidence")
	}
	assertServed := func() {
		t.Helper()
		if code, _, body := rssProofExchange(t, g, "GET", route, cred, nil); code != 200 || !bytes.Equal(body, original) {
			t.Fatal("qualified file companion not served", code)
		}
	}
	assertServed()
	assertRefused := func(c rssTestCredential, wantCode, wantHints int) {
		t.Helper()
		before, incidents := observe(), hintTestIncidentCount(t, r.catalogue)
		window, e := readVerificationWindow(ctx, r.catalogue)
		catMust(t, e)
		if code, _, _ := rssProofExchange(t, g, "GET", route, c, nil); code != wantCode || scheduler.rssHints.len() != wantHints {
			t.Fatal("file companion refusal or hint admission", code, scheduler.rssHints.len())
		}
		after, e := readVerificationWindow(ctx, r.catalogue)
		catMust(t, e)
		if observe() != before || hintTestIncidentCount(t, r.catalogue) != incidents || after != window {
			t.Fatal("RSS request changed durable verification or notification evidence")
		}
	}
	checkHint := func(reason uint8, want string) {
		t.Helper()
		before, e := readVerificationWindow(ctx, r.catalogue)
		catMust(t, e)
		w, ok := scheduler.reserveRSSHint(ctx, time.Now())
		if !ok || w.hint.key.class != verificationClassCompanion || w.hint.key.object != asset || w.hint.key.podcast != testPodcastID || w.hint.key.digest != catalogueDigest(original) || w.hint.key.size != int64(len(original)) || w.hint.reasons&reason == 0 {
			t.Fatal("wrong or unavailable file companion reservation")
		}
		scheduler.dispatchMedia(nil, w)
		after, e := readVerificationWindow(ctx, r.catalogue)
		catMust(t, e)
		if scheduler.rssHints.len() != 0 || observe().status != want || after.objects != before.objects+1 || after.bytes != before.bytes+int64(len(original)) {
			t.Fatal("native companion check or shared accounting failed", observe(), after)
		}
	}
	// Missing bytes must not admit work from an unauthenticated or disabled
	// request. Restoring them before the worker runs must not open an incident.
	catMust(t, os.Remove(path))
	assertRefused(rssTestCredential{}, 401, 0)
	scheduler.rssHintsEnabled = false
	assertRefused(cred, 404, 0)
	scheduler.rssHintsEnabled = true
	assertRefused(cred, 404, 1)
	catMust(t, os.WriteFile(path, original, privateFileMode))
	checkHint(1, "verified")
	catMust(t, worker.reconcile(time.Now(), testPodcastID))
	if hintTestIncidentCount(t, r.catalogue) != 0 {
		t.Fatal("transient file absence opened a false incident")
	}
	assertServed()
	// A complete same-size digest mismatch must be refused and then checked
	// by the native lane before the grouped integrity incident is opened.
	damaged := bytes.Clone(original)
	damaged[0] = 'X'
	catMust(t, os.WriteFile(path, damaged, privateFileMode))
	assertRefused(cred, 404, 1)
	checkHint(2, "mismatch")
	catMust(t, worker.reconcile(time.Now(), testPodcastID))
	assertIncident := func(wantState, wantPending string) {
		t.Helper()
		var state, pending string
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT state,pending FROM notification_incidents WHERE scope=? AND rule='integrity'`, testPodcastID).Scan(&state, &pending)
		}))
		if state != wantState || pending != wantPending {
			t.Fatal("file companion integrity incident", state, pending)
		}
	}
	assertIncident("active", "opening")
	catMust(t, worker.step(time.Now().Add(time.Second)))
	assertIncident("active", "")
	assertRefused(cred, 404, 0)
	// A recorded fault is already omitted from delivery. Recovery must use
	// the ordinary management verification job, not depend on an RSS hint.
	catMust(t, os.WriteFile(path, original, privateFileMode))
	ids, e := scheduler.enqueue([]schedulerJob{{kind: "verify", podcastID: testPodcastID, episode: j.id}})
	catMust(t, e)
	job, ok := scheduler.pop()
	if !ok || job.id != ids[0] {
		t.Fatal("management verification job not admitted")
	}
	scheduler.runJob(job)
	if scheduler.jobStatus(job.id) != "verified" || observe().status != "verified" {
		t.Fatal("positive file companion recovery not checked")
	}
	catMust(t, worker.reconcile(time.Now().Add(time.Second), testPodcastID))
	assertIncident("resolved", "recovery")
	assertServed()
	catMust(t, r.catalogue.fullIntegrity(ctx))
}

func TestNativeCoordinatorProcessesStaleRSSHintThroughMediaLane(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	r, _, _ := syntheticArchive(t)
	ns, err := loadNotificationSettings(ctx, r.catalogue)
	catMust(t, err)
	catMust(t, saveNotificationSettings(ctx, r.catalogue, notificationSettingsChange{Expected: ns.Revision, Provider: "webhook", Endpoint: "https://notify.invalid/podcairn", CredentialAction: "clear", Enabled: true, Recovery: true}))
	app := &App{Roots: r, Heartbeat: NewPollHeartbeat()}
	s := newScheduler(ctx, app)
	s.verifyInterval = 24 * time.Hour
	s.rssHintsEnabled = true
	h := verificationHint{key: verificationHintKey{archive: r.id, podcast: testPodcastID, object: testEpisodeID, digest: strings.Repeat("a", 64), class: verificationClassAudio, size: 10}}
	s.enqueueRSSHint(ctx, h)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.runNative(time.Hour, 10*time.Millisecond)
	}()
	deadline := time.After(patience(5 * time.Second))
	for s.rssHints.len() != 0 {
		select {
		case <-deadline:
			cancel()
			<-done
			t.Fatal("native coordinator left an expired-scope hint queued")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	<-done
	if s.mediaActive != "" || s.mediaResults != nil {
		t.Fatal("native coordinator did not join and release the RSS media lane")
	}
	var observations int
	catMust(t, r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT count(*) FROM episodes WHERE episode_id=?`, testEpisodeID).Scan(&observations)
	}))
	if observations != 0 {
		t.Fatal("stale hint created archive evidence")
	}
}

func TestVerificationHintQueueBoundsPodcastAccountingAfterChurn(t *testing.T) {
	var q verificationHintQueue
	now := time.Now()
	for i := 0; i < 128; i++ {
		now = now.Add(3 * time.Minute)
		podcast := fmt.Sprintf("podcast-%d", i)
		h := verificationHint{key: verificationHintKey{archive: "archive", podcast: podcast, object: "object", digest: "digest", class: 1, size: 1}}
		if !q.enqueue(h, now) {
			t.Fatalf("enqueue %d failed", i)
		}
		q.finish(h.key, nil, now)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.entries) != 0 || len(q.byPodcast) != 0 || len(q.order) != 0 {
		t.Fatalf("queue bookkeeping leaked: entries=%d podcasts=%d order=%d", len(q.entries), len(q.byPodcast), len(q.order))
	}
}
