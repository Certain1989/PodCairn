package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// If the values to compare with cannot be read, the whole check has no result.
func TestUnreadPrivateValuesEndCheck(t *testing.T) {
	for _, table := range []string{"secrets", "lengths", "urls"} {
		t.Run(table, func(t *testing.T) {
			ctx, closeMetadata := withMetadataScope(t.Context())
			defer closeMetadata()
			meta := PodcastMeta{FeedURL: "https://example.invalid/feed"}
			b := newMetadataBuilder(ctx, false)
			defer b.close()
			b.limit = 1
			for _, v := range []string{"https://example.invalid/audio?token=synthetic-value-1", "https://example.invalid/audio?token=synthetic-value-2"} {
				if !collectMetadataLocator(&meta, v, evidenceLocator, b.secret, func(v string) bool { return b.add(v, true) }) {
					t.Fatal(b.err)
				}
			}
			catMust(t, b.finish(&meta))
			if meta.metadataIndex == nil || metadataContainsSecret(ctx, &meta, "ordinary text") || ctx.Err() != nil {
				t.Fatal("fixture")
			}
			inner, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			_, e := meta.metadataIndex.db.Exec(`DROP TABLE ` + table)
			catMust(t, e)
			if table == "urls" {
				metadataKnownURL(inner, &meta, "https://example.invalid/audio")
			} else {
				metadataContainsSecret(inner, &meta, "before synthetic-value-1 after")
			}
			if ctx.Err() == nil || inner.Err() == nil || t.Context().Err() != nil {
				t.Fatal("a failed lookup counts as a result", ctx.Err(), inner.Err())
			}
		})
	}
}

// A step whose lookup failed is tried again after the usual pause, and other
// work of the same turn goes on.
func TestUnfinishedCheckEndsOnlyItsStep(t *testing.T) {
	ctx, closeMetadata := withMetadataScope(t.Context())
	defer closeMetadata()
	unread := func(result error) func(context.Context) error {
		return func(ctx context.Context) error {
			metadataLookupFailed(ctx, errors.New("not readable now"))
			if ctx.Err() == nil {
				t.Error("the step goes on")
			}
			return result
		}
	}
	for _, result := range []error{context.Canceled, errMediaHeld, errAcquisitionHeld} {
		if e := withOwnMetadata(ctx, unread(result)); !errors.Is(e, errBodyRead) || errors.Is(e, errMediaHeld) || ctx.Err() != nil {
			t.Error(result, e, ctx.Err())
		}
	}
	if e := withOwnMetadata(ctx, unread(errCatalogueUncertain)); !errors.Is(e, errCatalogueUncertain) {
		t.Error(e)
	}
	if e := withOwnMetadata(ctx, unread(nil)); e != nil {
		t.Error("a finished step failed", e)
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if e := withOwnMetadata(ended, func(ctx context.Context) error { return ctx.Err() }); !errors.Is(e, context.Canceled) {
		t.Error(e)
	}
}

func TestUnreadRulesDenyNothing(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	unread := errors.New("not readable now")
	asked := false
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		asked = true
		return syntheticResponse(req, nil, "text/plain"), nil
	})
	if _, e := podcastClient(ctx, r.catalogue, client, nil, testPodcastID).Get("https://example.invalid/feed"); e != nil || !asked {
		t.Fatal("fixture", e)
	}
	asked = false
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if _, e := podcastClient(ended, r.catalogue, client, nil, testPodcastID).Get("https://example.invalid/feed"); !errors.Is(e, errOutboundFetch) || asked {
		t.Fatal("asked without the settings of the podcast", e)
	}

	d := notificationDestination{Provider: "webhook", Endpoint: "https://notify.example.invalid/events"}
	event := notificationEvent{ID: strings.Repeat("a", 32), Category: "test", Transition: "test", Severity: "info", OccurredAt: time.Now()}
	resolve := func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
	}
	dial := func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("not reached") }
	for at := range 2 {
		calls := 0
		admit := func(context.Context, notificationDestination) (trustedNetworkPolicy, error) {
			if calls++; calls > at {
				return trustedNetworkPolicy{}, unread
			}
			return trustedNetworkPolicy{}, nil
		}
		if got := deliverNotificationWith(ctx, d, event, admit, resolve, dial, nil); got.Status != notificationUndecided {
			t.Fatal(at, got)
		}
	}
}

// A podcast whose messages cannot be updated, and a message that cannot be
// decided on, delay nothing else and are no fault of the receiver.
func TestUndecidedMessageWaitsAlone(t *testing.T) {
	ctx := t.Context()
	app, id := nativeManagementApp(t, nativeManagementFeed)
	c := app.Roots.catalogue
	refused := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		resp := syntheticResponse(req, nil, "text/plain")
		resp.StatusCode = 403
		return resp, nil
	})
	if e := refreshCatalogue(ctx, app.Roots, refused, id, nil); e == nil {
		t.Fatal("expected failure")
	}
	catMust(t, saveNotificationSettings(ctx, c, notificationSettingsChange{Provider: "webhook", Endpoint: "https://notify.example.invalid/events", CredentialAction: "clear", Enabled: true, Recovery: true}))
	w := newNotificationWorker(ctx, app)
	status, sent := notificationUndecided, 0
	w.send = func(context.Context, notificationDestination, notificationEvent, notificationAdmission) notificationResult {
		sent++
		return notificationResult{Status: status}
	}
	now := time.Now()
	catMust(t, w.reconcile(now, id))
	probe := func(what string) {
		if what == "podcast notifications" {
			panic("synthetic")
		}
	}
	faultProbe.Store(&probe)
	defer faultProbe.Store(nil)
	w.nextGlobal = now.Add(time.Hour)
	catMust(t, w.step(now))
	if sent != 1 {
		t.Fatal("the message was not sent", sent)
	}
	var failure, blocked sql.NullString
	var due int64
	read := func() {
		catMust(t, c.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT failure,blocked_until,(SELECT due_at FROM notification_incidents WHERE scope=? AND pending!='') FROM notification_settings`, id).Scan(&failure, &blocked, &due)
		}))
	}
	read()
	if failure.Valid || blocked.Valid || due <= now.UnixMilli() || due > now.Add(5*time.Minute).UnixMilli() {
		t.Fatal("undecided message", failure, blocked, due-now.UnixMilli())
	}
	// A test message that is undecided, too, leaves the turns between to others.
	s, e := loadNotificationSchedule(ctx, c, now)
	catMust(t, e)
	_, e = claimNotificationTest(ctx, c, s.Revision, now)
	catMust(t, e)
	tests := 0
	w.send = func(_ context.Context, _ notificationDestination, event notificationEvent, _ notificationAdmission) notificationResult {
		if event.Category == "test" {
			tests++
			return notificationResult{Status: notificationUndecided}
		}
		sent++
		return notificationResult{Status: "accepted"}
	}
	later := now.Add(6 * time.Minute)
	w.nextGlobal = later.Add(time.Hour)
	for i := range 5 {
		catMust(t, w.step(later.Add(time.Duration(2*i)*time.Second)))
	}
	if tests != 1 || sent != 2 {
		t.Fatal("tests", tests, "messages", sent)
	}
	catMust(t, w.step(later.Add(2*time.Minute)))
	if tests != 2 {
		t.Fatal("the test is not tried again")
	}
}

// A problem that ends while its first message is sent is reported as ended if
// the message arrived, and only then.
func TestEndDuringFirstMessage(t *testing.T) {
	ctx := t.Context()
	app, id := nativeManagementApp(t, nativeManagementFeed)
	c := app.Roots.catalogue
	catMust(t, saveNotificationSettings(ctx, c, notificationSettingsChange{Provider: "webhook", Endpoint: "https://notify.example.invalid/events", CredentialAction: "clear", Enabled: true, Recovery: true}))
	now := time.Now()
	s, e := loadNotificationSchedule(ctx, c, now)
	catMust(t, e)
	rule := "storage"
	observe := func(scope string, o notificationObservation) {
		t.Helper()
		catMust(t, c.write(ctx, func(tx *sql.Tx) error { return observeNotification(ctx, tx, s, scope, rule, o, now) }))
	}
	read := func(scope string) (v notificationIncident, e error) {
		e = c.read(ctx, func(q *sql.Conn) error {
			v, e = scanNotificationIncident(q.QueryRowContext(ctx, `SELECT `+notificationIncidentColumns+` FROM notification_incidents WHERE scope=? AND rule=?`, scope, rule))
			return e
		})
		return v, e
	}
	suppressed := notificationObservation{state: "suppressed"}
	for _, scope := range []string{"", id} {
		if scope != "" {
			rule = "feed"
		}
		for _, k := range []struct {
			status       string
			during, then notificationObservation
			reported     bool
		}{
			{"accepted", notificationHealthy, notificationHealthy, true},
			{"unavailable", notificationHealthy, notificationHealthy, false},
			{notificationUndecided, notificationHealthy, notificationHealthy, false},
			{"accepted", suppressed, suppressed, false},
		} {
			observe(scope, notificationImpaired(1, 1))
			attempt, e := read(scope)
			catMust(t, e)
			observe(scope, k.during)
			catMust(t, finishNotification(ctx, c, attempt, notificationResult{Status: k.status}, now))
			observe(scope, k.then)
			v, e := read(scope)
			if k.reported {
				if e != nil || v.pending != "recovery" || v.occurrence != attempt.occurrence {
					t.Fatal(scope, k, v, e)
				}
				catMust(t, finishNotification(ctx, c, v, notificationResult{Status: "accepted"}, now))
				_, e = read(scope)
			}
			if !errors.Is(e, sql.ErrNoRows) {
				t.Fatal(scope, k, e)
			}
		}
	}
	// Nothing is recorded for a podcast that was deleted meanwhile.
	observe(id, notificationImpaired(1, 1))
	attempt, e := read(id)
	catMust(t, e)
	observe(id, suppressed)
	attempt.scope = strings.Repeat("0", len(id))
	catMust(t, finishNotification(ctx, c, attempt, notificationResult{Status: "accepted"}, now))
	if _, e = read(attempt.scope); !errors.Is(e, sql.ErrNoRows) {
		t.Fatal(e)
	}
}

func TestSurplusVersionLeavesOthers(t *testing.T) {
	f := newVersionFixture(t, versionTranscript)
	catMust(t, saveCompanionVersionPolicy(t.Context(), f.r.catalogue, 0))
	for _, version := range []string{"1", "2", "3", "4", "5"} {
		f.body = func(string) string { return version }
		f.fetch(t)
	}
	catMust(t, saveCompanionVersionPolicy(t.Context(), f.r.catalogue, 1))
	declaration := f.strings(t, `SELECT declaration_id FROM companion_declarations WHERE kind='transcript'`)[0]
	surplus := f.strings(t, `SELECT asset_id FROM companion_assets a WHERE a.kind='transcript' AND a.asset_id IN (`+surplusFilesSQL+`) AND `+unusedVersionSQL, declaration, 1)
	if len(surplus) != 3 {
		t.Fatal("fixture", surplus)
	}
	catMust(t, os.WriteFile(testCompanionPath(t, f.r, surplus[0]), []byte("x"), 0600))
	if e := trimCompanionVersions(t.Context(), f.r, testPodcastID, declaration, nil); !errors.Is(e, errAcquisitionHeld) {
		t.Fatal(e)
	}
	if got := f.kept(t, "transcript"); len(got) != 3 || !slices.Contains(got, "x") {
		t.Fatal("kept", got)
	}
}

// A copy on the staging disk that cannot be read back is made again.
func TestUnreadCopyIsMadeAgain(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	raw := nativeIngestFixture(t, r, media, 1)
	cut := false
	e := runIngestBoundary(ctx, r, raw, func(step string) error {
		if step == "before-tag-readback" {
			files, e := os.ReadDir(anchorDir(r.staging))
			if e != nil {
				return e
			}
			for _, f := range files {
				if strings.HasSuffix(f.Name(), ".mp3") {
					cut = true
					return os.Truncate(filepath.Join(anchorDir(r.staging), f.Name()), 10)
				}
			}
		}
		return nil
	})
	if !cut || e == nil || errors.Is(e, errMediaHeld) {
		t.Fatal(cut, e)
	}
	var held int
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT count(*) FROM episodes WHERE phase='held'`).Scan(&held)
	}))
	if held != 0 {
		t.Fatal("the recording is held")
	}
}

func TestMissingFolderIsNamed(t *testing.T) {
	ctx := t.Context()
	r, cfg, _, _ := snapshotRecoveryFixture(t, "shared")
	path := snapshotRecoveryCopy(t, r)
	snapshotRemoveSyntheticDB(t, r, cfg)
	catMust(t, os.Remove(filepath.Join(cfg.MediaDir, archivePrivate, archiveRecovery)))
	log := captureFaultLog(t)
	if e := restoreCatalogueSnapshot(ctx, cfg, path, false, nil); e == nil {
		t.Fatal("restored without the folder")
	}
	if !strings.Contains(log.String(), archivePrivate+"/"+archiveRecovery) {
		t.Fatal("folder not named:", log.String())
	}
}

// A message that can't be built says nothing about the receiver, so the
// messages of other podcasts are still sent.
func TestUnusableMessageBlocksNoOther(t *testing.T) {
	ctx := t.Context()
	app, id := nativeManagementApp(t, nativeManagementFeed)
	c := app.Roots.catalogue
	refused := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		resp := syntheticResponse(req, nil, "text/plain")
		resp.StatusCode = 403
		return resp, nil
	})
	if e := refreshCatalogue(ctx, app.Roots, refused, id, nil); e == nil {
		t.Fatal("expected failure")
	}
	catMust(t, saveNotificationSettings(ctx, c, notificationSettingsChange{Provider: "webhook", Endpoint: "https://notify.example.invalid/events", CredentialAction: "clear", Enabled: true, Recovery: true}))
	w := newNotificationWorker(ctx, app)
	w.send = func(context.Context, notificationDestination, notificationEvent, notificationAdmission) notificationResult {
		return notificationResult{Status: "invalid-event"}
	}
	now := time.Now()
	catMust(t, w.reconcile(now, id))
	w.nextGlobal = now.Add(time.Hour)
	catMust(t, w.step(now))
	var failure, blocked sql.NullString
	var due int64
	catMust(t, c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT failure,blocked_until,(SELECT due_at FROM notification_incidents WHERE scope=? AND pending!='') FROM notification_settings`, id).Scan(&failure, &blocked, &due)
	}))
	if failure.String != "invalid-event" || blocked.Valid || due < now.Add(time.Hour).UnixMilli() {
		t.Fatal(failure, blocked, due-now.UnixMilli())
	}
}
