package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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

// What happens to a problem while its first message is sent decides about the
// next message: an end is reported, a new problem is one of its own, and what
// was set aside stays silent.
func TestProblemChangesDuringFirstMessage(t *testing.T) {
	ctx := t.Context()
	app, id := nativeManagementApp(t, nativeManagementFeed)
	c := app.Roots.catalogue
	feed := func(blocked bool) {
		t.Helper()
		catMust(t, c.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, `UPDATE podcasts SET feed_failed_at=?1,feed_failures=?2,feed_failure_state=?3 WHERE podcast_id=?4`, map[bool]any{true: 1, false: nil}[blocked], map[bool]int{true: 1}[blocked], map[bool]string{true: "blocked", false: "none"}[blocked], id)
			return e
		}))
	}
	paused := func(v bool) {
		t.Helper()
		catMust(t, c.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, `UPDATE podcasts SET paused=? WHERE podcast_id=?`, v, id)
			return e
		}))
	}
	w := newNotificationWorker(ctx, app)
	look := func() { t.Helper(); catMust(t, w.reconcile(time.Now(), id)) }
	again := func() {}
	for i, k := range []struct {
		name, status  string
		recovery      bool
		during, after func()
		next          []string
	}{
		{"ended", "accepted", true, func() { feed(false); look() }, func() {}, []string{"recovery"}},
		{"ended and back before the next look", "accepted", true, func() { feed(false); look() }, func() { feed(true) }, []string{"opening"}},
		{"ended and back during the message", "accepted", true, func() { feed(false); look(); feed(true) }, func() {}, []string{"opening"}},
		{"ended, back and seen during the message", "accepted", true, func() { feed(false); look(); feed(true); look() }, func() {}, []string{"opening"}},
		{"ended, back and ended again", "accepted", true, func() { feed(false); look(); feed(true); look() }, func() { feed(false) }, []string{"recovery"}},
		{"ended, not accepted", "receiver-failed", true, func() { feed(false); look() }, func() {}, nil},
		{"ended, unknown", notificationUndecided, true, func() { feed(false); look() }, func() {}, nil},
		{"ended, no such messages", "accepted", false, func() { feed(false); look() }, func() {}, nil},
		{"paused", "accepted", true, func() { paused(true); look() }, func() {}, nil},
		{"paused, then ended", "accepted", true, func() { paused(true); look() }, func() { feed(false); look() }, nil},
		{"paused, ended and resumed", "accepted", true, func() { paused(true); look() }, func() { feed(false); paused(false) }, nil},
		{"acknowledged, then ended", "accepted", true, func() { acknowledge(t, c, id, problemFeed, "", time.Now()) }, func() { feed(false) }, nil},
		{"goes on", "accepted", true, look, look, nil},
		{"back for a moment while its end is sent", "accepted", true, func() { again = func() { feed(true); look(); feed(false) } }, func() { feed(false) }, []string{"recovery"}},
	} {
		t.Run(k.name, func(t *testing.T) {
			catMust(t, c.write(ctx, func(tx *sql.Tx) error {
				_, e := tx.ExecContext(ctx, `DELETE FROM notification_incidents; DELETE FROM acknowledged_problems`)
				return e
			}))
			again = func() {}
			paused(false)
			feed(true)
			before, e := loadNotificationSchedule(ctx, c, time.Now())
			catMust(t, e)
			catMust(t, saveNotificationSettings(ctx, c, notificationSettingsChange{Expected: before.Revision, Provider: "webhook", Endpoint: "https://notify.example.invalid/" + strconv.Itoa(i), CredentialAction: "clear", Enabled: true, Recovery: k.recovery}))
			look()
			var sent []notificationEvent
			w.send = func(_ context.Context, _ notificationDestination, event notificationEvent, _ notificationAdmission) notificationResult {
				if event.Category != "feed" {
					return notificationResult{Status: "accepted"}
				}
				if sent = append(sent, event); len(sent) > 1 {
					again()
					again = func() {}
					return notificationResult{Status: "accepted"}
				}
				k.during()
				return notificationResult{Status: k.status}
			}
			turn := func() {
				t.Helper()
				s, e := loadNotificationSchedule(ctx, c, time.Now())
				catMust(t, e)
				catMust(t, w.deliverIncident(s, time.Now()))
			}
			for range 5 {
				if turn(); len(sent) > 0 {
					break
				}
			}
			if len(sent) != 1 || sent[0].Transition != "opening" {
				t.Fatal("first message", sent)
			}
			k.after()
			for range 5 {
				look()
				turn()
			}
			var next []string
			for _, v := range sent[1:] {
				if next = append(next, v.Transition); v.ID == sent[0].ID {
					t.Error("the same message again", v)
				}
			}
			if !slices.Equal(next, k.next) {
				t.Fatal(next)
			}
		})
	}
}

// An end that the receiver has not been told is told later, whatever the problem
// does while the receiver doesn't answer.
func TestEndOutlastsSilentReceiver(t *testing.T) {
	ctx := t.Context()
	app, id := nativeManagementApp(t, nativeManagementFeed)
	c := app.Roots.catalogue
	w := newNotificationWorker(ctx, app)
	exec := func(query string, args ...any) {
		t.Helper()
		catMust(t, c.write(ctx, func(tx *sql.Tx) error { _, e := tx.ExecContext(ctx, query, args...); return e }))
	}
	settings := 0
	for _, k := range []struct {
		silent string // what happens while the receiver doesn't answer
		then   string // the state when it answers again
		next   []string
	}{
		{"unknown", "over", []string{"recovery"}},
		{"active,over", "over", []string{"recovery"}},
		{"active,unknown,over,unknown,active,over", "over", []string{"recovery"}},
		{"unknown", "active", []string{"opening"}},
		{"active", "active", []string{"opening"}},
		{"unknown", "unknown", nil},
		{"unknown,paused,over", "over", nil},
		{"active,settings,over", "over", nil}, // the new receiver knows nothing of it
		{"active,token,over", "over", []string{"recovery"}},
		{"unknown,token,over", "over", []string{"recovery"}},
		{"over,token", "over", []string{"recovery"}},
		{"over,silence", "over", nil},
	} {
		var got []string
		status := "accepted"
		w.send = func(_ context.Context, _ notificationDestination, event notificationEvent, _ notificationAdmission) notificationResult {
			if event.Category == "feed" && status == "accepted" {
				got = append(got, event.Transition)
			}
			return notificationResult{Status: status}
		}
		change := func(token string, recovery bool) {
			t.Helper()
			if settings++; token != "" {
				settings-- // the same receiver
			}
			before, e := loadNotificationSchedule(ctx, c, time.Now())
			catMust(t, e)
			catMust(t, saveNotificationSettings(ctx, c, notificationSettingsChange{Expected: before.Revision, Provider: "ntfy", Endpoint: "https://notify.example.invalid/" + strconv.Itoa(settings), CredentialAction: map[bool]string{true: "replace", false: "clear"}[token != ""], Token: token, Enabled: true, Recovery: recovery}))
		}
		state := func(name string) {
			t.Helper()
			exec(`UPDATE podcasts SET paused=? WHERE podcast_id=?`, name == "paused", id)
			switch name {
			case "settings":
				change("", true)
			case "token":
				change("corrected-token", true)
			case "silence": // no end messages any more
				change("another-token", false)
			case "active":
				exec(`UPDATE podcasts SET feed_failed_at=1,feed_failures=1,feed_failure_state='blocked' WHERE podcast_id=?`, id)
			case "unknown": // one failed look, not yet a problem
				exec(`UPDATE podcasts SET feed_failed_at=?,feed_failures=1,feed_failure_state='retry' WHERE podcast_id=?`, time.Now().UnixMilli(), id)
			case "over":
				exec(`UPDATE podcasts SET feed_failed_at=NULL,feed_failures=0,feed_failure_state='none' WHERE podcast_id=?`, id)
			}
			catMust(t, w.reconcile(time.Now(), id))
			for range 4 {
				exec(`UPDATE notification_incidents SET due_at=1 WHERE due_at IS NOT NULL`)
				s, e := loadNotificationSchedule(ctx, c, time.Now())
				catMust(t, e)
				catMust(t, w.deliverIncident(s, time.Now()))
			}
		}
		exec(`DELETE FROM notification_incidents`)
		change("", true)
		state("active")
		status = "receiver-failed"
		state("over")
		for _, name := range strings.Split(k.silent, ",") {
			state(name)
		}
		status = "accepted"
		state(k.then)
		var problems int
		catMust(t, c.read(ctx, func(q *sql.Conn) (e error) { problems, e = readNeedsOwner(ctx, q); return e }))
		if want := map[bool]int{true: 1}[k.then == "active"]; problems != want {
			t.Error(k.silent, k.then, "problems in the menu", problems)
		}
		if len(got) == 0 || got[0] != "opening" || !slices.Equal(got[1:], k.next) {
			t.Error(k.silent, k.then, got)
		}
		if k.then != "unknown" || k.silent != "unknown" {
			continue
		}
		// The same receiver isn't told again of what goes on, another one is.
		state("active")
		got = nil
		if state("token"); len(got) != 0 {
			t.Error("told again after a corrected token", got)
		}
		if state("settings"); !slices.Equal(got, []string{"opening"}) {
			t.Error("another receiver", got)
		}
	}
}

// Changed settings for the same receiver ask again at once and keep what it was
// told, except of notices whose choice changed.
func TestSettingsKeepSameReceiver(t *testing.T) {
	ctx := t.Context()
	app, _ := nativeManagementApp(t, nativeManagementFeed)
	c := app.Roots.catalogue
	change := func(notices noticeSchedule) string {
		t.Helper()
		s, e := loadNotificationSchedule(ctx, c, time.Now())
		catMust(t, e)
		catMust(t, saveNotificationSettings(ctx, c, notificationSettingsChange{Expected: s.Revision, Provider: "ntfy", Endpoint: "https://notify.example.invalid/events", CredentialAction: "replace", Token: strings.Repeat("t", len(s.Destination.Token)+1), Enabled: true, Recovery: true, Notices: &notices}))
		s, e = loadNotificationSchedule(ctx, c, time.Now())
		catMust(t, e)
		return s.Revision
	}
	revision := change(noticeSchedule{Mode: noticesEach, Zone: "UTC"})
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `INSERT INTO notification_incidents(scope,rule,occurrence,first_at,state,severity,affected_count,delivery_revision,delivered_severity,pending,due_at,event_at,attempts) VALUES('','storage',?1,0,'active',2,1,?3,1,'escalation',99,7,5),('','summary',?2,0,'active',1,1,?3,1,'',NULL,NULL,0)`, strings.Repeat("a", 32), strings.Repeat("b", 32), revision)
		return e
	}))
	rows := func() (problem, notice string) {
		catMust(t, c.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT max(CASE WHEN rule='storage' THEN v END),max(CASE WHEN rule='summary' THEN v END) FROM (SELECT rule,delivery_revision||' '||delivered_severity||' '||pending||' '||coalesce(due_at,'')||' '||attempts AS v FROM notification_incidents)`).Scan(&problem, &notice)
		}))
		return
	}
	message := func() (id string) {
		catMust(t, c.read(ctx, func(q *sql.Conn) error {
			v, e := scanNotificationIncident(q.QueryRowContext(ctx, `SELECT `+notificationIncidentColumns+` FROM notification_incidents WHERE rule='storage'`))
			id = v.event().ID
			return e
		}))
		return
	}
	waiting := message()
	revision = change(noticeSchedule{Mode: noticesEach, Zone: "UTC"})
	if message() != waiting {
		t.Error("the waiting message got another ID")
	}
	if problem, notice := rows(); problem != revision+" 1 escalation 7 0" || notice != revision+" 1   0" {
		t.Errorf("same notices: %q %q", problem, notice)
	}
	revision = change(noticeSchedule{Mode: noticesOff, Zone: "UTC"})
	if problem, notice := rows(); problem != revision+" 1 escalation 7 0" || notice != " 0   0" {
		t.Errorf("other notices: %q %q", problem, notice)
	}
}

// Settings of the same receiver are saved while a message is sent to it.
func TestSettingsSavedDuringMessage(t *testing.T) {
	for _, k := range []struct {
		during string // what else happens before the message is noted
		want   []string
	}{
		{"save", []string{"opening", "recovery"}},
		{"save,over", []string{"opening", "recovery"}},
		{"over,look,save", []string{"opening", "recovery"}},
		{"elsewhere", []string{"opening", "opening", "recovery"}},
		{"off,on", []string{"opening", "opening", "recovery"}},
		{"notices", []string{"opening", "recovery"}},
		{"over,look,off,on", []string{"opening"}},
		{"known,over", []string{"opening"}},
		{"known,over,look", []string{"opening"}},
		{"application", []string{"opening", "opening", "recovery"}},
		{"over,look,application", []string{"opening"}},
	} {
		t.Run(k.during, func(t *testing.T) {
			ctx := t.Context()
			app, id := nativeManagementApp(t, nativeManagementFeed)
			c := app.Roots.catalogue
			feed := func(state string, at any, n int) {
				catMust(t, c.write(ctx, func(tx *sql.Tx) error {
					_, e := tx.ExecContext(ctx, `UPDATE podcasts SET feed_failed_at=?,feed_failures=?,feed_failure_state=? WHERE podcast_id=?`, at, n, state, id)
					return e
				}))
			}
			host, provider, token := "a", "ntfy", 0
			save := func(enabled bool, notices *noticeSchedule) {
				token++
				old, e := loadNotificationSettings(ctx, c)
				catMust(t, e)
				catMust(t, saveNotificationSettings(ctx, c, notificationSettingsChange{Expected: old.Revision, Provider: provider, Endpoint: "https://notify.example.invalid/" + host, CredentialAction: "replace", Token: "synthetic-token-" + strings.Repeat("x", token), Enabled: enabled, Recovery: true, Notices: notices}))
			}
			if strings.Contains(k.during, "application") { // each token of Gotify stands for one
				host, provider = "message", "gotify"
			}
			save(true, nil)
			w := newNotificationWorker(ctx, app)
			var got []string
			w.send = func(_ context.Context, _ notificationDestination, ev notificationEvent, _ notificationAdmission) notificationResult {
				if ev.Category != "feed" {
					return notificationResult{Status: "accepted"}
				}
				got = append(got, ev.Transition)
				if len(got) == 1 {
					for _, op := range strings.Split(k.during, ",") {
						switch op {
						case "known":
							acknowledge(t, c, id, problemFeed, "", time.Now())
						case "save", "on", "application":
							save(true, nil)
						case "off":
							save(false, nil)
						case "elsewhere":
							host = "b"
							save(true, nil)
						case "notices":
							save(true, &noticeSchedule{Mode: "daily", Minute: 5, Zone: "UTC"})
						case "over":
							feed("none", nil, 0)
						case "look":
							catMust(t, w.reconcile(time.Now(), id))
						}
					}
				}
				return notificationResult{Status: "accepted"}
			}
			turn := func() {
				for range 4 {
					catMust(t, w.reconcile(time.Now(), id))
					s, e := loadNotificationSchedule(ctx, c, time.Now())
					catMust(t, e)
					catMust(t, w.deliverIncident(s, time.Now()))
				}
			}
			feed("blocked", 1, 1)
			turn()
			feed("none", nil, 0)
			turn()
			if !slices.Equal(got, k.want) {
				t.Error("sent", got, "expected", k.want)
			}
		})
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

// What a look saw counts for the message being sent only once it is saved, and
// the outcome of the message is saved later if the database is busy (|).
func TestFailedSaveDuringMessage(t *testing.T) {
	for _, k := range []struct {
		during string
		want   []string
	}{
		{"ack,look,undo fails,over,look", []string{"opening"}},
		{"ack fails,over,look", []string{"opening", "recovery"}},
		{"over,look", []string{"opening", "recovery"}},
		{"ack,look,over,look", []string{"opening"}},
		// What comes after an acknowledgement is a problem of its own.
		{"ack,look,undo,over,look", []string{"opening"}},
		{"ack,look,undo", []string{"opening", "opening"}},
		{"over,look,back,look,over,look", []string{"opening", "recovery"}},
		{"over,look|", []string{"opening", "recovery"}},
		{"|over,look", []string{"opening", "recovery"}},
		{"ack,look|over,look", []string{"opening"}},
		{"|ack,look,undo,look,over,look", []string{"opening"}},
	} {
		t.Run(k.during, func(t *testing.T) {
			ctx := t.Context()
			app, id := nativeManagementApp(t, nativeManagementFeed)
			c := app.Roots.catalogue
			feed := func(state string, at any, n int) {
				catMust(t, c.write(ctx, func(tx *sql.Tx) error {
					_, e := tx.ExecContext(ctx, `UPDATE podcasts SET feed_failed_at=?,feed_failures=?,feed_failure_state=? WHERE podcast_id=?`, at, n, state, id)
					return e
				}))
			}
			catMust(t, saveNotificationSettings(ctx, c, notificationSettingsChange{Provider: "ntfy", Endpoint: "https://notify.example.invalid/a", CredentialAction: "clear", Enabled: true, Recovery: true}))
			w := newNotificationWorker(ctx, app)
			failing := func(sql1 string, args ...any) {
				e := c.writeLook(ctx, func(tx *sql.Tx, s notificationSettings) error {
					if _, e := tx.ExecContext(ctx, sql1, args...); e != nil {
						return e
					}
					catMust(t, observePodcastNotifications(ctx, tx, s, id, time.Now()))
					return errors.New("synthetic: the save fails")
				})
				if e == nil || c.recoveryRequired() {
					t.Fatal("fixture", e)
				}
			}
			do := func(steps string) {
				for _, op := range strings.Split(steps, ",") {
					switch op {
					case "ack":
						acknowledge(t, c, id, problemFeed, "", time.Now())
					case "ack fails":
						failing(`INSERT INTO acknowledged_problems(podcast_id,kind,subject,cause,acknowledged_at) VALUES(?,'feed','','blocked',1)`, id)
					case "undo":
						undo(t, c, id, problemFeed, "", time.Now())
					case "undo fails":
						failing(`DELETE FROM acknowledged_problems WHERE podcast_id=?`, id)
					case "over":
						feed("none", nil, 0)
					case "back":
						feed("blocked", 1, 1)
					case "look":
						catMust(t, setAcknowledged(ctx, c, id, problemCover, "", "", true, time.Now()))
					}
				}
			}
			during, after, busy := strings.Cut(k.during, "|")
			var got []string
			w.send = func(_ context.Context, _ notificationDestination, ev notificationEvent, _ notificationAdmission) notificationResult {
				if ev.Category != "feed" {
					return notificationResult{Status: "accepted"}
				}
				if got = append(got, ev.Transition); len(got) == 1 {
					if do(during); busy {
						c.recordWait = 10 * time.Millisecond
						c.saving.Lock()
					}
				}
				return notificationResult{Status: "accepted"}
			}
			feed("blocked", 1, 1)
			for range 5 {
				catMust(t, w.reconcile(time.Now(), id))
				w.nextAttempt = time.Time{}
				e := w.deliver(time.Now())
				if errors.Is(e, errWriterBusy) && busy {
					busy = false
					c.saving.Unlock()
					do(after)
					e = nil
				}
				catMust(t, e)
			}
			if busy {
				t.Fatal("the database was never busy")
			}
			if !slices.Equal(got, k.want) {
				t.Error("sent", got, "expected", k.want)
			}
		})
	}
}

// The end of a problem that was acknowledged while it was uncertain is not told.
func TestAcknowledgedWhileUncertain(t *testing.T) {
	ctx := t.Context()
	app, id := nativeManagementApp(t, nativeManagementFeed)
	c := app.Roots.catalogue
	catMust(t, saveNotificationSettings(ctx, c, notificationSettingsChange{Provider: "ntfy", Endpoint: "https://notify.example.invalid/a", CredentialAction: "clear", Enabled: true, Recovery: true}))
	w := newNotificationWorker(ctx, app)
	var got []string
	w.send = func(_ context.Context, _ notificationDestination, ev notificationEvent, _ notificationAdmission) notificationResult {
		if ev.Category == "feed" {
			got = append(got, ev.Transition)
		}
		return notificationResult{Status: "accepted"}
	}
	step := func(state string, at any, n int) {
		catMust(t, c.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, `UPDATE podcasts SET feed_failed_at=?,feed_failures=?,feed_failure_state=? WHERE podcast_id=?`, at, n, state, id)
			return e
		}))
		for range 3 {
			catMust(t, w.reconcile(time.Now(), id))
			s, e := loadNotificationSchedule(ctx, c, time.Now())
			catMust(t, e)
			catMust(t, w.deliverIncident(s, time.Now()))
		}
	}
	step("blocked", time.Now().UnixMilli(), 1)
	step("retry", time.Now().UnixMilli(), 2)
	acknowledge(t, c, id, problemFeed, "", time.Now())
	step("none", nil, 0)
	if len(got) != 1 {
		t.Error("told although it was acknowledged", got)
	}
}

// An end keeps its ID while it isn't certain, so that a receiver that has it
// already recognises it. A problem that is back has another one.
func TestUncertainEndKeepsItsID(t *testing.T) {
	for _, during := range []bool{false, true} { // or it is uncertain while the end is sent
		t.Run(strconv.FormatBool(during), func(t *testing.T) {
			ctx := t.Context()
			app, id := nativeManagementApp(t, nativeManagementFeed)
			c := app.Roots.catalogue
			catMust(t, saveNotificationSettings(ctx, c, notificationSettingsChange{Provider: "ntfy", Endpoint: "https://notify.example.invalid/a", CredentialAction: "clear", Enabled: true, Recovery: true}))
			w := newNotificationWorker(ctx, app)
			now := time.Now()
			look := func(state string, at any, n int) {
				t.Helper()
				catMust(t, c.write(ctx, func(tx *sql.Tx) error {
					_, e := tx.ExecContext(ctx, `UPDATE podcasts SET feed_failed_at=?,feed_failures=?,feed_failure_state=? WHERE podcast_id=?`, at, n, state, id)
					return e
				}))
				catMust(t, w.reconcile(now, id))
			}
			var got, ids []string
			status := "accepted"
			w.send = func(_ context.Context, _ notificationDestination, ev notificationEvent, _ notificationAdmission) notificationResult {
				if ev.Category != "feed" {
					return notificationResult{Status: "accepted"}
				}
				got, ids = append(got, ev.Transition), append(ids, ev.ID)
				if during && len(got) == 2 {
					look("retry", now.UnixMilli(), 1)
				}
				return notificationResult{Status: status}
			}
			send := func() {
				t.Helper()
				for range 3 {
					now = now.Add(2 * time.Minute)
					s, e := loadNotificationSchedule(ctx, c, now)
					catMust(t, e)
					catMust(t, w.deliverIncident(s, now))
				}
			}
			look("blocked", 1, 1)
			send()
			if !during {
				status = notificationUndecided
			}
			look("none", nil, 0)
			s, e := loadNotificationSchedule(ctx, c, now)
			catMust(t, e)
			catMust(t, w.deliverIncident(s, now))
			look("retry", now.UnixMilli(), 1)
			status = "accepted"
			look("none", nil, 0)
			send()
			look("blocked", 1, 1)
			send()
			want := []string{"opening", "recovery", "recovery", "opening"}
			if during {
				want = []string{"opening", "recovery", "opening"}
			}
			if !slices.Equal(got, want) || ids[1] != ids[len(ids)-2] || ids[0] == ids[len(ids)-1] {
				t.Error(got, ids)
			}
			// Back before its end was told: it is a problem of its own as well.
			look("none", nil, 0)
			look("retry", now.UnixMilli(), 1)
			look("blocked", 1, 1)
			send()
			if n := len(ids); got[n-1] != "opening" || slices.Contains(ids[:n-1], ids[n-1]) {
				t.Error(got, ids)
			}
		})
	}
}

// The receiver asks for a pause, and the database is busy when that is saved.
func TestReceiverPauseSavedLate(t *testing.T) {
	for _, status := range []string{"rate-limited", "authentication-rejected"} {
		for _, busy := range []bool{false, true} {
			ctx := t.Context()
			app, id := nativeManagementApp(t, nativeManagementFeed)
			c := app.Roots.catalogue
			c.recordWait = time.Millisecond
			catMust(t, saveNotificationSettings(ctx, c, notificationSettingsChange{Provider: "ntfy", Endpoint: "https://notify.example.invalid/a", CredentialAction: "clear", Enabled: true, Recovery: true}))
			w := newNotificationWorker(ctx, app)
			catMust(t, c.write(ctx, func(tx *sql.Tx) error {
				_, e := tx.ExecContext(ctx, `UPDATE podcasts SET feed_failed_at=1,feed_failures=1,feed_failure_state='blocked',cover_failed_at=1,cover_failures=1,cover_failure_state='blocked',image_url='https://a.example.invalid/c.jpg' WHERE podcast_id=?`, id)
				return e
			}))
			catMust(t, w.reconcile(time.Now(), id))
			var got []string
			w.send = func(_ context.Context, _ notificationDestination, ev notificationEvent, _ notificationAdmission) notificationResult {
				got = append(got, ev.Category)
				if len(got) == 1 && busy {
					c.saving.Lock()
				}
				return notificationResult{Status: status, RetryAfter: time.Hour}
			}
			for range 4 {
				w.nextAttempt = time.Time{}
				e := w.deliver(time.Now())
				if errors.Is(e, errWriterBusy) && busy {
					c.saving.Unlock()
					e = nil
				}
				catMust(t, e)
			}
			if len(got) != 1 {
				t.Error("the pause was not kept", status, busy, got)
			}
		}
	}
}

// What is seen between a sent message and the late save of its outcome.
func TestLooksBeforeLateSave(t *testing.T) {
	for _, k := range []struct {
		first   string // before the message whose save is late
		between string
		soon    string // right after the save
		after   string
		want    []string
	}{
		{"fail,turn,ok", "fail,ok", "", "", []string{"opening", "recovery"}},
		{"fail,turn,ok", "fail,unknown", "", "ok", []string{"opening", "recovery"}},
		{"fail,turn,ok", "unknown,ok", "", "", []string{"opening", "recovery"}},
		{"fail,turn,ok", "fail", "", "", []string{"opening", "recovery", "opening"}},
		{"fail,turn,ok", "fail", "", "ok", []string{"opening", "recovery", "opening", "recovery"}},
		{"fail", "ok,fail,ok", "", "", []string{"opening", "recovery"}},
		{"fail", "ok,fail,unknown", "", "ok", []string{"opening", "recovery"}},
		{"fail", "ack,undo,ok", "", "", []string{"opening"}},
		{"fail", "ack,ok,fail", "", "", []string{"opening", "opening"}},
		{"fail", "pause,resume,ok", "", "", []string{"opening"}},
		{"fail", "ok,delete", "", "", []string{"opening"}},
		{first: "fail", between: "ack,undo", soon: "ok", want: []string{"opening"}},
		{first: "fail", between: "ok,fail", soon: "ok", want: []string{"opening", "recovery"}},
	} {
		t.Run(k.first+"|"+k.between+"|"+k.soon+"|"+k.after, func(t *testing.T) {
			ctx := t.Context()
			app, id := nativeManagementApp(t, nativeManagementFeed)
			c := app.Roots.catalogue
			c.recordWait = time.Millisecond
			catMust(t, saveNotificationSettings(ctx, c, notificationSettingsChange{Provider: "ntfy", Endpoint: "https://notify.example.invalid/a", CredentialAction: "clear", Enabled: true, Recovery: true}))
			w := newNotificationWorker(ctx, app)
			exec := func(q string, args ...any) {
				catMust(t, c.write(ctx, func(tx *sql.Tx) error { _, e := tx.ExecContext(ctx, q, args...); return e }))
			}
			var got []string
			late, locked := false, false
			w.send = func(_ context.Context, _ notificationDestination, ev notificationEvent, _ notificationAdmission) notificationResult {
				if ev.Category != "feed" {
					return notificationResult{Status: "accepted"}
				}
				got = append(got, ev.Transition)
				if late {
					late, locked = false, true
					c.saving.Lock()
				}
				return notificationResult{Status: "accepted"}
			}
			turn := func() {
				w.nextAttempt = time.Time{}
				e := w.deliver(time.Now())
				if locked {
					locked = false
					c.saving.Unlock()
					if !errors.Is(e, errWriterBusy) {
						t.Fatal("not busy", e)
					}
					return
				}
				catMust(t, e)
			}
			do := func(steps string) {
				if steps == "" {
					return
				}
				for _, op := range strings.Split(steps, ",") {
					set := func(at any, n int, state string) {
						exec(`UPDATE podcasts SET feed_failed_at=?,feed_failures=?,feed_failure_state=? WHERE podcast_id=?`, at, n, state, id)
					}
					switch op {
					case "fail":
						set(1, 1, "blocked")
					case "ok":
						set(nil, 0, "none")
					case "unknown":
						set(time.Now().UnixMilli(), 1, "retry")
					case "ack":
						acknowledge(t, c, id, problemFeed, "", time.Now())
					case "undo":
						undo(t, c, id, problemFeed, "", time.Now())
					case "pause":
						exec(`UPDATE podcasts SET paused=1 WHERE podcast_id=?`, id)
					case "resume":
						exec(`UPDATE podcasts SET paused=0 WHERE podcast_id=?`, id)
					case "delete":
						exec(`DELETE FROM notification_incidents WHERE podcast_id=?`, id)
						exec(`UPDATE podcasts SET paused=1 WHERE podcast_id=?`, id)
					case "turn":
						turn()
						continue
					}
					catMust(t, w.reconcile(time.Now(), id))
				}
			}
			do(k.first)
			late = true
			turn()
			do(k.between)
			turn()
			do(k.soon)
			for range 3 {
				do("turn")
			}
			do(k.after)
			for range 4 {
				catMust(t, w.reconcile(time.Now(), id))
				do("turn")
			}
			if !slices.Equal(got, k.want) {
				t.Error("sent", got, "expected", k.want)
			}
		})
	}
}

// A pause that the receiver asked for holds for every message, whatever became
// of the one that met it, and whatever else is changed for the same receiver.
func TestReceiverPauseOutlivesMessage(t *testing.T) {
	const limited, refused = "rate-limited", "authentication-rejected"
	for _, k := range []struct {
		status, during, after string
		late                  bool // the outcome can't be saved at once
		sent                  int  // before the hour is over; 3 for all
	}{
		{limited, "ack", "", false, 1},
		{limited, "ack", "", true, 1},
		{limited, "over", "", false, 1},
		{limited, "over", "", true, 1},
		{limited, "title", "", false, 1},
		{limited, "title", "", true, 1},
		{limited, "over,title", "", false, 1},
		{limited, "off,on", "", true, 1},
		{limited, "", "title", false, 1},
		{limited, "", "off,on", false, 1},
		{limited, "elsewhere", "", false, 3},
		{limited, "", "elsewhere", false, 3},
		{refused, "ack", "", false, 1},
		{refused, "over", "", true, 1},
		{refused, "title", "", false, 3}, // it may be right with the changed settings
		{refused, "", "title", false, 3},
		{"test", "", "", false, 0},
		{"test", "", "", true, 0},
	} {
		t.Run(fmt.Sprint(k), func(t *testing.T) {
			ctx := t.Context()
			app, id := nativeManagementApp(t, nativeManagementFeed)
			c := app.Roots.catalogue
			exec := func(q string) {
				t.Helper()
				catMust(t, c.write(ctx, func(tx *sql.Tx) error { _, e := tx.ExecContext(ctx, q, id); return e }))
			}
			change := notificationSettingsChange{Provider: "webhook", Endpoint: "https://notify.example.invalid/a", CredentialAction: "clear", Enabled: true, Recovery: true}
			do := func(steps string) {
				t.Helper()
				for _, op := range strings.Split(steps, ",") {
					switch op {
					case "":
						continue
					case "ack":
						acknowledge(t, c, id, problemFeed, "", time.Now())
						continue
					case "over":
						exec(`UPDATE podcasts SET feed_failed_at=NULL,feed_failures=0,feed_failure_state='none' WHERE podcast_id=?`)
						catMust(t, setAcknowledged(ctx, c, id, problemHeld, "", "", true, time.Now()))
						continue
					case "title":
						change.IncludeTitle = !change.IncludeTitle
					case "off", "on":
						change.Enabled = op == "on"
					case "elsewhere":
						change.Endpoint = "https://notify.example.invalid/b"
					}
					old, e := loadNotificationSettings(ctx, c)
					catMust(t, e)
					change.Expected = old.Revision
					catMust(t, saveNotificationSettings(ctx, c, change))
				}
			}
			do("save")
			w := newNotificationWorker(ctx, app)
			exec(`UPDATE podcasts SET feed_failed_at=1,feed_failures=1,feed_failure_state='blocked',cover_failed_at=2,cover_failures=1,cover_failure_state='blocked',image_url='https://a.example.invalid/c.jpg' WHERE podcast_id=?`)
			now := time.Now()
			catMust(t, w.reconcile(now, id))
			exec(`UPDATE notification_incidents SET due_at=1 WHERE rule='feed' AND podcast_id=?`)
			sent, locked := 0, false
			w.send = func(_ context.Context, _ notificationDestination, ev notificationEvent, _ notificationAdmission) notificationResult {
				first := sent == 0
				if ev.Category == "test" {
					first = true
				} else if sent++; !first {
					return notificationResult{Status: "accepted"}
				}
				if do(k.during); k.late {
					c.recordWait = time.Millisecond
					locked = true
					c.saving.Lock()
				}
				if k.status == "test" {
					return notificationResult{Status: limited, RetryAfter: time.Hour}
				}
				return notificationResult{Status: k.status, RetryAfter: time.Hour}
			}
			if k.status == "test" {
				s, e := loadNotificationSettings(ctx, c)
				catMust(t, e)
				_, e = claimNotificationTest(ctx, c, s.Revision, now)
				catMust(t, e)
			}
			for turn := range 8 {
				if turn > 1 && turn < 7 {
					catMust(t, w.reconcile(now, id))
				}
				w.nextAttempt = time.Time{}
				e := w.deliver(now)
				if locked {
					c.saving.Unlock()
					if locked = false; !errors.Is(e, errWriterBusy) {
						t.Fatal("not busy", e)
					}
					continue
				}
				catMust(t, e)
				if turn == 1 {
					do(k.after)
				}
			}
			s, e := loadNotificationSettings(ctx, c)
			catMust(t, e)
			if paused := s.Failure != "" && s.BlockedUntil.Int64 > now.Add(50*time.Minute).UnixMilli(); k.sent < 3 && sent != k.sent || k.sent == 3 && sent < 2 || paused != (k.sent < 3) {
				t.Error("sent", sent, "paused", paused, s.Failure)
			}
		})
	}
}

// A pause that a receiver asks for in its answer to a test isn't lost to what
// is saved around it.
func TestReceiverPauseAfterTest(t *testing.T) {
	for _, k := range []string{
		"test limited, title during it",
		"test limited, title before its late save",
		"test limited, elsewhere during it",
		"message accepted, saved after the pause of a test",
		"message failed, saved after the pause of a test",
	} {
		t.Run(k, func(t *testing.T) {
			ctx := t.Context()
			app, id := nativeManagementApp(t, nativeManagementFeed)
			c := app.Roots.catalogue
			c.recordWait = time.Millisecond
			change := notificationSettingsChange{Provider: "webhook", Endpoint: "https://notify.example.invalid/a", CredentialAction: "clear", Enabled: true, Recovery: true}
			save := func() {
				old, e := loadNotificationSettings(ctx, c)
				catMust(t, e)
				change.Expected = old.Revision
				change.IncludeTitle = !change.IncludeTitle
				if old.Revision != "" && strings.Contains(k, "elsewhere") {
					change.Endpoint = "https://notify.example.invalid/b"
				}
				catMust(t, saveNotificationSettings(ctx, c, change))
			}
			save()
			w := newNotificationWorker(ctx, app)
			now := time.Now()
			catMust(t, c.write(ctx, func(tx *sql.Tx) error {
				_, e := tx.ExecContext(ctx, `UPDATE podcasts SET feed_failed_at=1,feed_failures=1,feed_failure_state='blocked',cover_failed_at=2,cover_failures=1,cover_failure_state='blocked',image_url='https://a.example.invalid/c.jpg' WHERE podcast_id=?`, id)
				return e
			}))
			catMust(t, w.reconcile(now, id))
			claim := func() {
				s, e := loadNotificationSettings(ctx, c)
				catMust(t, e)
				_, e = claimNotificationTest(ctx, c, s.Revision, now)
				catMust(t, e)
			}
			late, locked, paused, after := false, false, false, 0
			status := "accepted"
			w.send = func(_ context.Context, _ notificationDestination, ev notificationEvent, _ notificationAdmission) notificationResult {
				if ev.Category != "test" {
					if paused {
						after++
					}
					if late {
						late, locked = false, true
						c.saving.Lock()
					}
					return notificationResult{Status: status}
				}
				paused = true
				if strings.Contains(k, "during") {
					save()
				}
				if strings.Contains(k, "before") {
					locked = true
					c.saving.Lock()
				}
				return notificationResult{Status: "rate-limited", RetryAfter: time.Hour}
			}
			turn := func() {
				w.nextAttempt = time.Time{}
				e := w.deliver(now)
				if locked {
					locked = false
					c.saving.Unlock()
					if errors.Is(e, errWriterBusy) {
						e = nil
					}
				}
				catMust(t, e)
			}
			if strings.HasPrefix(k, "message") {
				if strings.Contains(k, "failed") {
					status = "receiver-failed"
				}
				late = true
				turn()
			}
			claim()
			turn()
			if strings.Contains(k, "before") {
				save()
			}
			for range 5 {
				catMust(t, w.reconcile(now, id))
				turn()
			}
			if (after > 0) != strings.Contains(k, "elsewhere") {
				t.Error(after, "messages in the pause")
			}
		})
	}
}

// No test goes to a receiver that asked for a pause, and the page says so.
func TestNoTestInReceiverPause(t *testing.T) {
	ctx := t.Context()
	app, _ := nativeManagementApp(t, nativeManagementFeed)
	c := app.Roots.catalogue
	exec := func(q string, args ...any) {
		t.Helper()
		catMust(t, c.write(ctx, func(tx *sql.Tx) error { _, e := tx.ExecContext(ctx, q, args...); return e }))
	}
	change := notificationSettingsChange{Provider: "webhook", Endpoint: "https://notify.example.invalid/a", CredentialAction: "clear"}
	load := func() notificationSettings {
		t.Helper()
		s, e := loadNotificationSettings(ctx, c)
		catMust(t, e)
		return s
	}
	save := func() {
		t.Helper()
		change.Expected = load().Revision
		catMust(t, saveNotificationSettings(ctx, c, change))
	}
	save()
	w := newNotificationWorker(ctx, app)
	app.notifications = w
	g := testGate(t, app)
	h, session := g.middleware(app.routes()), sessionFor(t, g)
	w.ready.Store(true)
	sent, status := 0, "rate-limited"
	var answered time.Time
	w.send = func(context.Context, notificationDestination, notificationEvent, notificationAdmission) notificationResult {
		sent++
		time.Sleep(100 * time.Millisecond) // the pause counts from the answer
		answered = time.Now()
		return notificationResult{Status: status, RetryAfter: time.Hour}
	}
	turn := func() {
		t.Helper()
		w.nextAttempt = time.Time{}
		catMust(t, w.deliver(time.Now()))
	}
	claim := func() error {
		exec(`UPDATE notification_settings SET test_not_before=1 WHERE test_not_before IS NOT NULL`)
		_, e := claimNotificationTest(ctx, c, load().Revision, time.Now())
		return e
	}
	catMust(t, claim())
	turn()
	if s := load(); sent != 1 || s.TestResult != status || s.BlockedUntil.Int64 < answered.Add(time.Hour).UnixMilli() || s.LastFailure.Int64 < answered.UnixMilli() {
		t.Fatal("the pause doesn't count from the answer", sent, s.BlockedUntil, s.LastFailure, answered)
	}
	check := func(paused bool) {
		t.Helper()
		r := protectedRequest(http.MethodGet, "/settings/notifications", nil)
		r.AddCookie(session.cookie)
		page := request(h, r).Body.String()
		if strings.Contains(page, "Send test notification") == paused || strings.Contains(page, "The receiver asked for a pause.") != paused {
			t.Error("wrong page, paused:", paused)
		}
		if e := claim(); errors.Is(e, errNotificationPaused) != paused || !paused && e != nil {
			t.Error("wrong answer to a test, paused:", paused, e)
		}
		if paused {
			if w := request(h, postRequest("/settings/notifications", session, url.Values{"action": {"test"}, "revision": {load().Revision}})); w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), "The receiver asked for a pause.") {
				t.Error("wrong refusal", w.Code)
			}
		}
	}
	check(true)
	change.IncludeTitle = true
	save()
	check(true)

	// Set back, the clock doesn't make the pause longer than an hour.
	exec(`UPDATE notification_settings SET blocked_until=?`, time.Now().Add(100*time.Hour).UnixMilli())
	turn()
	if until := time.UnixMilli(load().BlockedUntil.Int64); until.After(time.Now().Add(time.Hour + time.Second)) {
		t.Error("paused until", until)
	}

	// The pause was asked for after the test had been requested.
	paused := load().BlockedUntil.Int64
	exec(`UPDATE notification_settings SET blocked_until=1`)
	check(false)
	exec(`UPDATE notification_settings SET blocked_until=?`, paused)
	turn()
	if s := load(); sent != 1 || s.TestResult != "rate-limited" || s.BlockedUntil.Int64 != paused {
		t.Error("tested in the pause", sent, s.TestResult, s.BlockedUntil)
	}

	// Another refusal is what a test is for, and so is another receiver.
	exec(`UPDATE notification_settings SET failure='authentication-rejected'`)
	status = "accepted"
	check(false)
	turn()
	exec(`UPDATE notification_settings SET failure='rate-limited'`)
	change.Endpoint = "https://notify.example.invalid/b"
	save()
	check(false)
	turn()
	if sent != 3 {
		t.Error("not tested", sent)
	}
}
