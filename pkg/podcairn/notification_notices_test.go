package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestQuietSinceFollowsTheRhythm(t *testing.T) {
	day := 24 * time.Hour
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	dates := func(gaps ...int) []time.Time {
		out, at := []time.Time{start}, start
		for _, g := range gaps {
			at = at.Add(-time.Duration(g) * day)
			out = append(out, at)
		}
		return out
	}
	for _, v := range []struct {
		name string
		gaps []int
		days int // 0: never
	}{
		{"weekly", []int{7, 7, 7, 7, 7}, 45},
		{"monthly", []int{30, 31, 30, 31}, 122},
		{"seasons", []int{7, 7, 120, 7, 7, 7}, 180},
		{"too few", []int{7, 7, 7}, 0},
	} {
		q, ok := quietSince(dates(v.gaps...))
		if ok != (v.days != 0) || ok && q.since.Sub(q.last) != max(time.Duration(v.days)*day, 0) && v.name != "monthly" {
			t.Errorf("%s: %v %v", v.name, q.since.Sub(q.last)/day, ok)
		}
	}
}

func TestShowComplete(t *testing.T) {
	for raw, want := range map[string]bool{
		`<itunes:complete>Yes</itunes:complete>`:                               true,
		`<itunes:complete>no</itunes:complete>`:                                false,
		`<podcast:updateFrequency complete="true">x</podcast:updateFrequency>`: true,
		``: false,
	} {
		feed, e := ParseFeed([]byte(`<rss xmlns:itunes="` + itunesNS + `" xmlns:podcast="` + podcastNamespace + `"><channel><title>T</title>` + raw + `</channel></rss>`))
		catMust(t, e)
		if feed.Channel.complete() != want {
			t.Error(raw)
		}
	}
}

func noticeArchive(t *testing.T, podcasts int) (*App, []string, [][]string) {
	t.Helper()
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	var ids []string
	var episodes [][]string
	for p := range podcasts {
		var items strings.Builder
		for i := range 6 {
			fmt.Fprintf(&items, `<item><guid>g%d</guid><title>E%d</title><pubDate>%s</pubDate><enclosure url="https://media.invalid/%d/%d.mp3" type="audio/mpeg"/></item>`, i, i, time.Now().Add(-time.Duration(i)*7*24*time.Hour).UTC().Format(time.RFC1123Z), p, i)
		}
		feed := `<rss><channel><title>Show ` + string(rune('A'+p)) + `</title>` + items.String() + `</channel></rss>`
		id, e := createCatalogueSubscription(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) {
			return syntheticResponse(req, []byte(feed), "application/rss+xml"), nil
		}), fmt.Sprintf("https://media.invalid/feed%d?token=private-value-%d", p, p))
		catMust(t, e)
		ids = append(ids, id)
		var list []string
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			var raw string
			if e := q.QueryRowContext(ctx, `SELECT json_group_array(episode_id) FROM (SELECT episode_id FROM episodes WHERE podcast_id=? ORDER BY published DESC)`, id).Scan(&raw); e != nil {
				return e
			}
			return json.Unmarshal([]byte(raw), &list)
		}))
		episodes = append(episodes, list)
	}
	return &App{Roots: r}, ids, episodes
}

func openAudioChange(t *testing.T, c *catalogue, podcast, episode string, at time.Time) {
	t.Helper()
	// Only the note matters here; the whole path has its own test.
	_, e := c.db.ExecContext(t.Context(), `INSERT INTO audio_changes(episode_id,podcast_id,locator,state,seen_at,first_at,confirmed_at,changes) VALUES(?,?,'https://media.invalid/other.mp3','open',?,?,?,1)`, episode, podcast, at.UnixMilli(), at.UnixMilli(), at.UnixMilli())
	catMust(t, e)
}

// A note that arises between the due time and the summary neither delays the
// summary nor makes one due.
func TestSummaryIsNotDelayedByLaterNote(t *testing.T) {
	app, ids, episodes := noticeArchive(t, 2)
	ctx, c := t.Context(), app.Roots.catalogue
	s, e := loadNotificationSettings(ctx, c)
	catMust(t, e)
	catMust(t, saveNotificationSettings(ctx, c, notificationSettingsChange{Expected: s.Revision, Provider: "webhook", Endpoint: "https://notify.example.invalid/events", CredentialAction: "clear", Enabled: true, Notices: &noticeSchedule{noticesDaily, 0, "UTC"}}))
	due := time.Now().UTC().Truncate(24 * time.Hour)
	covered := func() (at int64) {
		t.Helper()
		catMust(t, c.read(ctx, func(q *sql.Conn) error {
			return readNoticeSummary(ctx, q, due.Add(5*time.Minute), func(_, _ string, o notificationObservation) error { at = o.evidence; return nil })
		}))
		return at
	}
	openAudioChange(t, c, ids[0], episodes[0][0], due.Add(2*time.Minute))
	if at := covered(); at != 0 {
		t.Fatal("summary before its time", at)
	}
	openAudioChange(t, c, ids[0], episodes[0][1], due.Add(-time.Hour))
	if at := covered(); at != due.UnixMilli() {
		t.Fatal("due summary delayed", at)
	}
}

func TestNoticesAreSentOncePerOccasion(t *testing.T) {
	app, ids, episodes := noticeArchive(t, 2)
	ctx, c := t.Context(), app.Roots.catalogue
	w := newNotificationWorker(ctx, app)
	var sent []notificationEvent
	w.send = func(_ context.Context, _ notificationDestination, event notificationEvent, admit notificationAdmission) notificationResult {
		if _, e := admit(ctx, notificationDestination{Provider: "webhook", Endpoint: "https://notify.example.invalid/events"}); e != nil {
			return notificationResult{Status: "destination-denied"}
		}
		event, ok := normalizeNotificationEvent(event)
		if !ok {
			return notificationResult{Status: "invalid-event"}
		}
		if noticeRule(event.Category) {
			sent = append(sent, event)
		}
		return notificationResult{Status: "accepted"}
	}
	save := func(mode string) {
		t.Helper()
		s, e := loadNotificationSettings(ctx, c)
		catMust(t, e)
		catMust(t, saveNotificationSettings(ctx, c, notificationSettingsChange{Expected: s.Revision, Provider: "webhook", Endpoint: "https://notify.example.invalid/events", CredentialAction: "clear", Enabled: true, IncludeTitle: true, Notices: &noticeSchedule{mode, 0, "UTC"}}))
	}
	now := time.Now()
	run := func() []notificationEvent {
		t.Helper()
		sent = nil
		for range 12 {
			w.nextGlobal, w.nextScopes, w.nextNotices, w.nextAttempt = time.Time{}, time.Time{}, time.Time{}, time.Time{}
			catMust(t, w.step(now))
		}
		return sent
	}
	old := now.Add(-48 * time.Hour)
	openAudioChange(t, c, ids[0], episodes[0][0], old)
	save(noticesOff)
	if got := run(); len(got) != 0 {
		t.Fatalf("sent while off %+v", got)
	}

	save(noticesEach)
	if got := run(); len(got) != 1 || got[0].Category != decisionRule || got[0].Count != 1 || got[0].Severity != "info" {
		t.Fatalf("first occasion %+v", got)
	}
	openAudioChange(t, c, ids[0], episodes[0][1], old.Add(time.Hour))
	openAudioChange(t, c, ids[0], episodes[0][2], old.Add(time.Hour))
	if got := run(); len(got) != 1 || got[0].Count != 3 {
		t.Fatalf("new occasion %+v", got)
	}
	if got := run(); len(got) != 0 {
		t.Fatalf("repeated %+v", got)
	}

	save(noticesDaily)
	openAudioChange(t, c, ids[1], episodes[1][0], old)
	got := run()
	if len(got) != 1 || got[0].Category != summaryRule || got[0].Count != 4 || got[0].PodcastCount != 2 || len(got[0].Podcasts) != 2 || got[0].Podcasts[0].NewAudio != 3 {
		t.Fatalf("summary %+v", got)
	}
	raw, e := json.Marshal(got)
	catMust(t, e)
	if strings.Contains(string(raw), "invalid") || strings.Contains(string(raw), "private-value") {
		t.Fatal("private value in a notice", string(raw))
	}
	if line := got[0].Podcasts[0].line(); line != "Show A: new audio from the publisher for 3 episodes" {
		t.Fatal(line)
	}
	if got = run(); len(got) != 0 {
		t.Fatalf("summary repeated %+v", got)
	}
	now = now.Add(24 * time.Hour)
	if got = run(); len(got) != 0 {
		t.Fatalf("unchanged summary repeated on the next day %+v", got)
	}
	openAudioChange(t, c, ids[1], episodes[1][1], time.Now().Add(time.Minute))
	if got = run(); len(got) != 0 {
		// The due time is midnight UTC, always after the new change above.
		if len(got) != 1 || got[0].Count != 5 {
			t.Fatalf("next summary %+v", got)
		}
	} else {
		t.Fatal("new decision missing from the next summary")
	}
	_, e = c.db.ExecContext(ctx, `DELETE FROM audio_changes`)
	catMust(t, e)
	now = now.Add(24 * time.Hour)
	if got = run(); len(got) != 0 {
		t.Fatalf("summary without content %+v", got)
	}
}

func TestQuietPodcastNotice(t *testing.T) {
	app, ids, _ := noticeArchive(t, 1)
	ctx, c, id := t.Context(), app.Roots.catalogue, ids[0]
	quiet := func(at time.Time) bool {
		t.Helper()
		var v *quietPodcast
		catMust(t, c.read(ctx, func(q *sql.Conn) error {
			var e error
			v, e = readQuietPodcast(ctx, q, id, at)
			return e
		}))
		return v != nil
	}
	later := time.Now().Add(60 * 24 * time.Hour)
	if quiet(time.Now()) || quiet(time.Now().Add(30*24*time.Hour)) || !quiet(later) {
		t.Fatal("quiet time not recognised")
	}
	for _, change := range []string{`complete=1`, `complete=0,paused=1`, `paused=0,added_at=` + fmt.Sprint(later.UnixMilli())} {
		catMust(t, c.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, `UPDATE podcasts SET `+change+` WHERE podcast_id=?`, id)
			return e
		}))
		if quiet(later) {
			t.Fatal("quiet despite " + change)
		}
	}
}

func TestNoticeSettingsForm(t *testing.T) {
	ctx := t.Context()
	app, _ := nativeManagementApp(t, nativeManagementFeed)
	c := app.Roots.catalogue
	app.notifications = newNotificationWorker(ctx, app)
	app.notifications.ready.Store(true)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	session := sessionFor(t, g)
	const path = "/settings/notifications"
	save := func(change url.Values) int {
		t.Helper()
		s, e := loadNotificationSettings(ctx, c)
		catMust(t, e)
		form := url.Values{"action": {"save"}, "revision": {s.Revision}, "provider": {"gotify"}, "endpoint": {"https://notify.example.invalid/message"}, "token": {"synthetic-notification-credential"}, "credential": {"replace"}, "recovery": {"yes"}, "confirm": {"yes"}}
		for k, v := range change {
			form[k] = v
		}
		return request(h, postRequest(path, session, form)).Code
	}
	stored := func() noticeSchedule {
		t.Helper()
		s, e := loadNotificationSettings(ctx, c)
		catMust(t, e)
		return s.Notices
	}
	if code := save(nil); code != 303 || stored().Mode != "off" {
		t.Fatal("notices are not off by default", code, stored())
	}
	daily := url.Values{"notices": {"daily"}, "notices-time": {"07:45"}, "notices-zone": {"Europe/Berlin"}}
	if code := save(daily); code != 303 || stored() != (noticeSchedule{Mode: "daily", Minute: 465, Zone: "Europe/Berlin"}) {
		t.Fatal("daily summary not stored", code, stored())
	}
	page := testDocument(t, h, session, path).Body.String()
	if !strings.Contains(page, `value="07:45"`) || !strings.Contains(page, `value="Europe/Berlin"`) {
		t.Fatal("stored choice not shown")
	}
	for _, bad := range []url.Values{
		{"notices": {"hourly"}, "notices-time": {"07:45"}, "notices-zone": {"UTC"}},
		{"notices": {"daily"}, "notices-time": {"25:00"}, "notices-zone": {"UTC"}},
		{"notices": {"daily"}, "notices-time": {"07:45"}, "notices-zone": {"Nowhere/Else"}},
	} {
		if code := save(bad); code != 400 {
			t.Error("invalid choice", bad, code)
		}
	}
	// A form without the choice, such as an older open page, keeps it.
	if code := save(nil); code != 303 || stored().Mode != "daily" {
		t.Fatal("missing choice changed the stored one", code, stored())
	}
}
