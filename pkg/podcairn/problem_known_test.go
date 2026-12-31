package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// knownProblemArchive has three waiting episodes in one podcast.
func knownProblemArchive(t *testing.T) (*App, string, []string) {
	t.Helper()
	var items strings.Builder
	for i := 1; i <= 3; i++ {
		fmt.Fprintf(&items, `<item><guid>g%d</guid><title>Episode %d</title><enclosure url="https://example.invalid/%[1]d.mp3" type="audio/mpeg"/></item>`, i, i)
	}
	app, id := nativeManagementApp(t, `<rss><channel><title>Synthetic</title>`+items.String()+`</channel></rss>`)
	var episodes []string
	catMust(t, app.Roots.catalogue.read(t.Context(), func(q *sql.Conn) error {
		rows, e := q.QueryContext(t.Context(), `SELECT episode_id FROM episodes ORDER BY guid`)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if e = rows.Scan(&id); e != nil {
				return e
			}
			episodes = append(episodes, id)
		}
		return rows.Err()
	}))
	if len(episodes) != 3 {
		t.Fatal("episodes", len(episodes))
	}
	return app, id, episodes
}

func failEpisode(t *testing.T, c *catalogue, podcast, episode string, status int, now time.Time) {
	t.Helper()
	m, e := loadCatalogueMeta(t.Context(), c, podcast)
	catMust(t, e)
	_, e = recordEpisodeNotificationFailure(t.Context(), c, catalogueJob{id: episode, podcast: podcast, source: int64(m.SourceGeneration), generation: int64(m.Generation)}, &mediaHTTPFailure{status: status}, now)
	catMust(t, e)
}

func podcastItems(t *testing.T, c *catalogue, podcast string, now time.Time) []problemItem {
	t.Helper()
	v := &knownProblems{}
	catMust(t, c.read(t.Context(), func(q *sql.Conn) error {
		known, e := readAcknowledgements(t.Context(), q, podcast)
		if e != nil {
			return e
		}
		if v.items, e = readProblemItems(t.Context(), q, podcast, now); e == nil {
			matchAcknowledgements(v, known)
		}
		return e
	}))
	return v.items
}

func acknowledge(t *testing.T, c *catalogue, podcast, kind, cause string, now time.Time) {
	t.Helper()
	seen := problemsSeen(openProblems(podcastItems(t, c, podcast, now), kind, cause))
	catMust(t, setAcknowledged(t.Context(), c, podcast, kind, cause, seen, false, now))
}

func undo(t *testing.T, c *catalogue, podcast, kind, cause string, now time.Time) {
	t.Helper()
	seen := acknowledgedSeen(acknowledgedHere(podcastItems(t, c, podcast, now), kind, cause))
	catMust(t, setAcknowledged(t.Context(), c, podcast, kind, cause, seen, true, now))
}

// observeProblems does what the worker does every few minutes.
func observeProblems(t *testing.T, c *catalogue, podcast string, now time.Time) {
	t.Helper()
	catMust(t, c.write(t.Context(), func(tx *sql.Tx) error {
		s, e := readNotificationSettings(t.Context(), tx)
		if e != nil {
			return e
		}
		return observePodcastNotifications(t.Context(), tx, s, podcast, now)
	}))
}

func pruneRecords(t *testing.T, c *catalogue, podcast string, now time.Time) {
	t.Helper()
	catMust(t, c.write(t.Context(), func(tx *sql.Tx) error {
		_, e := pruneProblemRecords(t.Context(), tx, tx, podcast, now)
		return e
	}))
}

// A publisher that signs its addresses anew at every check doesn't hide that a
// download keeps failing. Another feed starts from nothing.
func TestRenewedAddressStillCountsAsFailing(t *testing.T) {
	app, id, episodes := knownProblemArchive(t)
	c := app.Roots.catalogue
	now := time.Now()
	check := func(what string, want notificationObservation) {
		t.Helper()
		if got := notificationEvidenceForTest(t, c, id, "media", now); got != want {
			t.Fatalf("%s: got %+v want %+v", what, got, want)
		}
	}
	signature := 0
	refresh := func() {
		t.Helper()
		signature++
		var items strings.Builder
		for i := 1; i <= 3; i++ {
			fmt.Fprintf(&items, `<item><guid>g%d</guid><title>Episode %[1]d</title><enclosure url="https://example.invalid/%[1]d.mp3?Signature=synthetic%016[2]d" type="audio/mpeg"/></item>`, i, signature)
		}
		client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
			return syntheticResponse(req, []byte(`<rss><channel><title>Synthetic</title>`+items.String()+`</channel></rss>`), "application/rss+xml"), nil
		})
		catMust(t, refreshCatalogue(t.Context(), app.Roots, client, id, nil))
	}
	state := func() (s string) {
		t.Helper()
		catMust(t, c.read(t.Context(), func(q *sql.Conn) error {
			return q.QueryRowContext(t.Context(), `SELECT acquisition_failure_state FROM episodes WHERE episode_id=?`, episodes[0]).Scan(&s)
		}))
		return s
	}
	for hours := 5; hours > 0; hours-- {
		failEpisode(t, c, id, episodes[0], 404, now.Add(-time.Duration(hours)*time.Hour))
		refresh()
	}
	check("a failure before every check", notificationImpaired(1, 1))
	acknowledge(t, c, id, problemEpisode, "", now)
	refresh()
	failEpisode(t, c, id, episodes[0], 404, now)
	check("acknowledged", notificationSuppressed)

	failEpisode(t, c, id, episodes[0], 403, now)
	refresh()
	if s := state(); s != "stale" {
		t.Fatal("a new signature after a refusal", s)
	}
	failEpisode(t, c, id, episodes[0], 404, now)
	catMust(t, c.write(t.Context(), func(tx *sql.Tx) error {
		m := matchedEpisode{id: episodes[0], currentLocator: "https://example.invalid/old", source: sql.NullInt64{Int64: 1, Valid: true}}
		resume, e := addressRenewed(t.Context(), tx, m, "https://example.invalid/new", 2)
		catMust(t, e)
		_, e = tx.Exec(`UPDATE episodes SET acquisition_failure_state='stale' WHERE episode_id=?`, m.id)
		catMust(t, e)
		return resume()
	}))
	if s := state(); s != "stale" {
		t.Fatal("another feed", s)
	}
}

// An acknowledgement covers exactly what was shown: another episode, another
// cause, or the same problem after it was solved all come up again.
func TestAcknowledgeCoversExactlyWhatWasShown(t *testing.T) {
	app, id, episodes := knownProblemArchive(t)
	c := app.Roots.catalogue
	start := time.Now().Add(-6 * time.Hour)
	now := time.Now()
	check := func(what string, want notificationObservation) {
		t.Helper()
		if got := notificationEvidenceForTest(t, c, id, "media", now); got != want {
			t.Fatalf("%s: got %+v want %+v", what, got, want)
		}
	}
	twice := func(episode string, status int) {
		failEpisode(t, c, id, episode, status, start)
		failEpisode(t, c, id, episode, status, start.Add(time.Hour))
	}
	twice(episodes[0], 404)
	check("one missing episode", notificationImpaired(1, 1))
	acknowledge(t, c, id, problemEpisode, "", now)
	check("acknowledged", notificationSuppressed)
	failEpisode(t, c, id, episodes[0], 410, now)
	check("the same answer in other words", notificationSuppressed)
	twice(episodes[1], 404)
	check("a second episode", notificationImpaired(1, 1))

	// The cause changes: the file exists, but access is refused.
	failEpisode(t, c, id, episodes[0], 403, now)
	check("another cause", notificationImpaired(1, 2))
	pruneRecords(t, c, id, now)
	catalogueCount(t, c, "acknowledged_problems", 0)

	acknowledge(t, c, id, problemEpisode, "", now)
	catalogueCount(t, c, "acknowledged_problems", 2)
	check("both", notificationSuppressed)
	// While it is tried again, an episode is neither held nor failing.
	set := func(query string, args ...any) {
		t.Helper()
		catMust(t, c.write(t.Context(), func(tx *sql.Tx) error { _, e := tx.Exec(query, args...); return e }))
	}
	set(`UPDATE episodes SET acquisition_failures=0,acquisition_failed_at=NULL,acquisition_failure_state='none' WHERE episode_id=?`, episodes[1])
	pruneRecords(t, c, id, now)
	catalogueCount(t, c, "acknowledged_problems", 2)
	set(`UPDATE episodes SET phase='skipped' WHERE episode_id=?`, episodes[1])
	pruneRecords(t, c, id, now)
	catalogueCount(t, c, "acknowledged_problems", 1)
	catalogueCount(t, c, "server_answers", 1)

	// Undo raises it at once.
	undo(t, c, id, problemEpisode, causeGone, now)
	catalogueCount(t, c, "acknowledged_problems", 1) // Undo at the missing recordings
	undo(t, c, id, problemEpisode, "", now)
	check("undone", notificationImpaired(1, 1))
	catMust(t, c.fullIntegrity(t.Context()))
}

// Every item that raises an incident is counted by the rule itself, too.
func TestProblemItemsAgreeWithEvidence(t *testing.T) {
	app, id, episodes := knownProblemArchive(t)
	c := app.Roots.catalogue
	now := time.Now()
	for i, status := range []int{404, 403} {
		failEpisode(t, c, id, episodes[i], status, now.Add(-3*time.Hour))
		failEpisode(t, c, id, episodes[i], status, now.Add(-2*time.Hour))
	}
	m, e := loadCatalogueMeta(t.Context(), c, id)
	catMust(t, e)
	catMust(t, recordSubscriptionFailure(t.Context(), c, id, "feed", int64(m.SourceGeneration), int64(m.Generation), &mediaHTTPFailure{status: 401}, now))
	catMust(t, c.write(t.Context(), func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE episodes SET phase='held',error_code='unqualified-media' WHERE episode_id=?`, episodes[2])
		return e
	}))
	raised := map[string]int64{}
	for _, item := range podcastItems(t, c, id, now) {
		if item.rule != "" {
			raised[item.rule]++
		}
	}
	if len(raised) != 2 {
		t.Fatal("raised", raised)
	}
	for rule, n := range raised {
		if got := notificationEvidenceForTest(t, c, id, rule, now); got.state != "active" || got.count != n {
			t.Fatalf("%s: %d items, evidence %+v", rule, n, got)
		}
	}
}

func TestAcknowledgeOnTheProblemsPage(t *testing.T) {
	app, id, episodes := knownProblemArchive(t)
	c := app.Roots.catalogue
	now := time.Now()
	fail := func(episode string) {
		failEpisode(t, c, id, episode, 404, now.Add(-3*time.Hour))
		failEpisode(t, c, id, episode, 404, now.Add(-2*time.Hour))
		observeProblems(t, c, id, now)
	}
	fail(episodes[0])
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	page := func(path string) string {
		t.Helper()
		w := testDocument(t, h, s, path)
		if w.Code != http.StatusOK {
			t.Fatal(path, w.Code)
		}
		return w.Body.String()
	}
	hidden := func(body, action string) url.Values {
		t.Helper()
		_, form, ok := strings.Cut(body, `name="action" value="`+action+`"`)
		if !ok {
			t.Fatal("no form to", action)
		}
		form, _, _ = strings.Cut(form, "</form>")
		v := url.Values{"action": {action}}
		for _, m := range regexp.MustCompile(`name="(\w+)" value="([^"]*)"`).FindAllStringSubmatch(form, -1) {
			v.Set(m[1], m[2])
		}
		return v
	}
	path := "/podcasts/" + publicID(id) + "/problems"
	body := page("/problems")
	for _, want := range []string{"“Episode 1” can’t be downloaded.", "HTTP 404", "Needs you"} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in %s", want, body)
		}
	}
	form := hidden(body, "acknowledge")
	fail(episodes[1]) // after the page was shown
	if w := request(h, postRequest(path, s, form)); w.Code != http.StatusConflict {
		t.Fatal("changed problem acknowledged", w.Code)
	}
	if w := request(h, postRequest(path, testSession{s.cookie, "wrong"}, form)); w.Code != http.StatusForbidden {
		t.Fatal("CSRF", w.Code)
	}
	for _, bad := range []url.Values{{"action": {"acknowledge"}, "kind": {"other"}}, {"action": {"ignore"}, "kind": {"episode"}}} {
		if w := request(h, postRequest(path, s, bad)); w.Code != http.StatusBadRequest {
			t.Fatal("invalid form accepted", w.Code)
		}
	}
	catalogueCount(t, c, "acknowledged_problems", 0)
	if !strings.Contains(page("/"), "does not solve itself") {
		t.Fatal("no banner before")
	}
	body = page("/problems")
	if w := request(h, postRequest(path, s, hidden(body, "acknowledge"))); w.Code != http.StatusSeeOther {
		t.Fatal("not acknowledged", w.Code, w.Body.String())
	}
	body = page("/problems")
	if strings.Contains(body, `id="needs-you"`) || strings.Contains(body, `id="acknowledged"`) || !strings.Contains(body, `id="not-available"`) || !strings.Contains(body, "2 recordings are not available.") {
		t.Fatal("still needs the operator", body)
	}
	if strings.Contains(page("/"), "does not solve itself") {
		t.Fatal("banner stays")
	}
	form = hidden(body, "undo")
	undo(t, c, id, problemEpisode, causeGone, now)
	acknowledge(t, c, id, problemEpisode, "", now.Add(time.Second)) // again, in another tab
	if w := request(h, postRequest(path, s, form)); w.Code != http.StatusConflict {
		t.Fatal("undone although acknowledged again since", w.Code)
	}
	form = hidden(page("/problems"), "undo")
	fail(episodes[2]) // acknowledged after the page was shown
	acknowledge(t, c, id, problemEpisode, "", now)
	if w := request(h, postRequest(path, s, form)); w.Code != http.StatusConflict {
		t.Fatal("undone although not shown", w.Code)
	}
	catalogueCount(t, c, "acknowledged_problems", 3)
	if w := request(h, postRequest(path, s, hidden(page("/problems"), "undo"))); w.Code != http.StatusSeeOther {
		t.Fatal("not undone", w.Code)
	}
	if !strings.Contains(page("/problems"), `id="needs-you"`) || !strings.Contains(page("/"), "does not solve itself") {
		t.Fatal("undo does not bring it back")
	}
}

// A subscription that ran out is asked once a day, not at every check, and
// nothing is paused or deleted.
func TestEndedAccessIsAskedOnceADay(t *testing.T) {
	ctx := t.Context()
	app, id, episodes := knownProblemArchive(t)
	c := app.Roots.catalogue
	start := time.Now().Add(-10 * 24 * time.Hour)
	m, e := loadCatalogueMeta(ctx, c, id)
	catMust(t, e)
	fail := func(cause error, at time.Time) {
		t.Helper()
		catMust(t, recordSubscriptionFailure(ctx, c, id, "feed", int64(m.SourceGeneration), int64(m.Generation), cause, at))
	}
	waits := func(kind string, at time.Time, want bool) {
		t.Helper()
		if got, e := refusedToday(ctx, c, id, kind, at); e != nil || got != want {
			t.Fatalf("%s after %s: waits=%v, want %v (%v)", kind, at.Sub(start), got, want, e)
		}
	}
	refused := &mediaHTTPFailure{status: http.StatusForbidden}
	fail(refused, start)
	waits(problemFeed, start.Add(time.Hour), false)
	fail(&mediaHTTPFailure{status: http.StatusUnauthorized}, start.Add(71*time.Hour))
	waits(problemFeed, start.Add(71*time.Hour+time.Minute), false) // not three days yet
	fail(refused, start.Add(73*time.Hour))
	waits(problemFeed, start.Add(74*time.Hour), true)
	waits(problemFeed, start.Add(97*time.Hour), false) // a day later
	waits(problemFeed, start.Add(72*time.Hour), false) // the clock was set back
	waits(problemCover, start.Add(74*time.Hour), false)

	// An episode that was refused waits as well; the others are still tried.
	now := time.Now()
	fail(refused, now.Add(-time.Hour))
	failEpisode(t, c, id, episodes[0], 403, now.Add(-time.Hour))
	j, e := selectCatalogueJob(ctx, c, id, 0, false)
	catMust(t, e)
	if j.id == "" || j.id == episodes[0] {
		t.Fatal("refused episode is asked again", j.id)
	}
	observeProblems(t, c, id, now)
	p, e := readProblemOverview(ctx, app, "", "")
	catMust(t, e)
	if len(p.Owner) != 1 || p.Owner[0].Sentences[0].Text != "Access may have ended." || !p.Owner[0].Sentences[0].Pause || !strings.Contains(p.Owner[0].Sentences[0].Detail, "HTTP 403") {
		t.Fatalf("problems: %+v", p.Owner)
	}
	after, e := loadCatalogueMeta(ctx, c, id)
	catMust(t, e)
	if after.Paused || after.Retired {
		t.Fatal("paused by itself")
	}

	// Another answer, or a new address, starts over.
	fail(&mediaHTTPFailure{status: http.StatusBadGateway}, now)
	waits(problemFeed, now, false)
	fail(refused, now)
	waits(problemFeed, now, false)
	catMust(t, rotateCatalogueSource(ctx, c, id, "https://example.invalid/new"))
	catalogueCount(t, c, "server_answers", 0)
}

// A new login or address changes nothing about what was acknowledged, and an
// earlier refusal is not taken for an address that PodCairn may not use.
func TestNewAccessKeepsAcknowledgement(t *testing.T) {
	for name, change := range map[string]func(context.Context, *catalogue, string) error{
		"login": func(ctx context.Context, c *catalogue, id string) error {
			return c.write(ctx, func(tx *sql.Tx) error { return storeFeedLogin(ctx, tx, id, nil) })
		},
		"address": func(ctx context.Context, c *catalogue, id string) error {
			return rotateCatalogueSource(ctx, c, id, "https://example.invalid/new")
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, now := t.Context(), time.Now()
			app, id, episodes := knownProblemArchive(t)
			c := app.Roots.catalogue
			failEpisode(t, c, id, episodes[0], 403, now)
			acknowledge(t, c, id, problemEpisode, causeRefused, now)
			failEpisode(t, c, id, episodes[1], 401, now)
			// What was changed itself is reported if it is still refused.
			m, e := loadCatalogueMeta(ctx, c, id)
			catMust(t, e)
			catMust(t, recordSubscriptionFailure(ctx, c, id, "feed", int64(m.SourceGeneration), int64(m.Generation), &mediaHTTPFailure{status: 403}, now))
			acknowledge(t, c, id, problemFeed, "", now)
			catalogueCount(t, c, "acknowledged_problems", 2)
			catMust(t, change(ctx, c, id))
			observeProblems(t, c, id, now)
			for _, i := range podcastItems(t, c, id, now) {
				if i.Cause != causeUnknown || i.Acknowledged.IsZero() != (i.Subject != episodes[0]) {
					t.Fatalf("%+v", i)
				}
			}
			catalogueCount(t, c, "acknowledged_problems", 1)
		})
	}
}

// The feed is refused and acknowledged, the server has a fault when the login
// is changed, and the new login is refused.
func TestRefusedNewLoginAfterFault(t *testing.T) {
	for _, fault := range []bool{false, true} {
		ctx := t.Context()
		app, id := nativeManagementApp(t, nativeManagementFeed)
		c := app.Roots.catalogue
		var source, generation int64
		catMust(t, c.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT source_generation,generation FROM podcasts WHERE podcast_id=?`, id).Scan(&source, &generation)
		}))
		now := time.Now().Add(-5 * time.Hour)
		refuse := func(status int) {
			now = now.Add(61 * time.Minute)
			catMust(t, recordSubscriptionFailure(ctx, c, id, "feed", source, generation, &mediaHTTPFailure{status: status}, now))
			pruneRecords(t, c, id, now)
		}
		refuse(http.StatusUnauthorized)
		acknowledge(t, c, id, problemFeed, "", now)
		if fault {
			refuse(http.StatusServiceUnavailable)
		}
		catMust(t, c.write(ctx, func(tx *sql.Tx) error {
			return storeFeedLogin(ctx, tx, id, &feedLogin{username: "someone", password: "new-synthetic-word"})
		}))
		pruneRecords(t, c, id, now)
		refuse(http.StatusUnauthorized)
		if len(openProblems(podcastItems(t, c, id, now), problemFeed, "")) != 1 {
			t.Error("the refusal of the new login is silent; a fault of the server came before the change:", fault)
		}
	}
}

// Asking again doesn't make the week shorter after which it is asked once a day,
// whether that is early or late in it. The recording is asked for at once.
func TestTryAgainKeepsTheWeek(t *testing.T) {
	for _, hours := range []int{0, 2, 145} {
		t.Run(strconv.Itoa(hours), func(t *testing.T) {
			app, id, episodes := knownProblemArchive(t)
			c := app.Roots.catalogue
			start := time.Now().Add(-200 * time.Hour)
			waits := func(at time.Time) (waits bool) {
				t.Helper()
				catMust(t, c.read(t.Context(), func(q *sql.Conn) error {
					return q.QueryRowContext(t.Context(), `SELECT `+goneEpisodeSQL("?2")+` FROM episodes e WHERE e.episode_id=?3`, id, at.UnixMilli(), episodes[0]).Scan(&waits)
				}))
				return
			}
			ask := func(from, to time.Duration) (at time.Duration) {
				t.Helper()
				for at = from; at <= to; at += 10 * time.Minute {
					if !waits(start.Add(at)) {
						failEpisode(t, c, id, episodes[0], 404, start.Add(at))
					}
				}
				return
			}
			// Another failure came first, which counts for the rest, not for the week.
			failEpisode(t, c, id, episodes[0], 500, start.Add(-10*time.Hour))
			pressed := time.Duration(hours) * time.Hour
			ask(0, pressed)
			now := start.Add(pressed + time.Second)
			catMust(t, askAgain(t.Context(), c, id, problemsSeen(openProblems(podcastItems(t, c, id, now), problemEpisode, causeGone)), now))
			if waits(now) {
				t.Error("not asked for at once")
			}
			failEpisode(t, c, id, episodes[0], 404, now)
			if !waits(now.Add(missingRest-time.Second)) || waits(now.Add(missingRest)) {
				t.Error("the wait forgot how long the download has been failing")
			}
			ask(pressed+10*time.Minute, 167*time.Hour)
			last := func() (last int64) {
				catMust(t, c.read(t.Context(), func(q *sql.Conn) error {
					return q.QueryRowContext(t.Context(), `SELECT last_at FROM server_answers WHERE subject=?`, episodes[0]).Scan(&last)
				}))
				return
			}
			if waits(time.UnixMilli(last()).Add(missingRest + time.Second)) {
				t.Error("asked only once a day before the week was over")
			}
			ask(167*time.Hour, 176*time.Hour)
			if !waits(time.UnixMilli(last()).Add(missingRest + time.Second)) {
				t.Error("still asked several times a day after a week")
			}
		})
	}
}

// Undo brings a missing recording back even if its server gave other answers
// until a moment before.
func TestUndoAfterEarlyTryAgain(t *testing.T) {
	app, id, episodes := knownProblemArchive(t)
	c := app.Roots.catalogue
	now := time.Now()
	for h := 5; h > 0; h-- {
		failEpisode(t, c, id, episodes[0], 500, now.Add(-time.Duration(h)*time.Hour))
	}
	failEpisode(t, c, id, episodes[0], 404, now.Add(-10*time.Minute))
	open := func() int { return len(openProblems(podcastItems(t, c, id, now), problemEpisode, "")) }
	if open() != 1 {
		t.Fatal("fixture")
	}
	catMust(t, askAgain(t.Context(), c, id, problemsSeen(openProblems(podcastItems(t, c, id, now), problemEpisode, causeGone)), now))
	undo(t, c, id, problemEpisode, causeGone, now)
	if open() != 1 {
		t.Error("Undo doesn't bring it back under Needs you")
	}
}

// Two decisions in the same moment, or after the clock was corrected, are still
// two: Try again asks only for what was shown, and an old page undoes nothing.
func TestDecisionsAtTheSameMoment(t *testing.T) {
	app, id, episodes := knownProblemArchive(t)
	c, now := app.Roots.catalogue, time.Now().Truncate(time.Millisecond)
	missing := func(n int) {
		failEpisode(t, c, id, episodes[n], http.StatusNotFound, now.Add(-2*time.Hour))
		failEpisode(t, c, id, episodes[n], http.StatusNotFound, now.Add(-time.Minute))
	}
	missing(0)
	open := func() []problemItem {
		return openProblems(podcastItems(t, c, id, now), problemEpisode, causeGone)
	}
	page := func() string {
		return acknowledgedSeen(acknowledgedHere(podcastItems(t, c, id, now), problemEpisode, causeGone))
	}
	catMust(t, setAcknowledged(t.Context(), c, id, problemEpisode, causeGone, problemsSeen(open()), false, now))
	before := page()
	missing(1)
	catMust(t, askAgain(t.Context(), c, id, problemsSeen(open()), now))
	asked := map[string]bool{}
	catMust(t, c.read(t.Context(), func(q *sql.Conn) error {
		rows, e := q.QueryContext(t.Context(), `SELECT subject FROM server_answers WHERE kind=? AND last_at>?`, problemEpisode, now.Add(time.Hour).UnixMilli())
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var subject string
			if e = rows.Scan(&subject); e != nil {
				return e
			}
			asked[subject] = true
		}
		return rows.Err()
	}))
	if len(asked) != 1 || !asked[episodes[1]] {
		t.Fatal("asked for", asked)
	}
	both := page()
	catMust(t, setAcknowledged(t.Context(), c, id, problemEpisode, causeGone, both, true, now))
	catMust(t, setAcknowledged(t.Context(), c, id, problemEpisode, causeGone, problemsSeen(open()), false, now))
	for _, old := range []string{before, both} {
		if e := setAcknowledged(t.Context(), c, id, problemEpisode, causeGone, old, true, now); !errors.Is(e, errProblemsChanged) {
			t.Fatal("an old page undid a new decision", e)
		}
	}
}

// Only a missing recording that is recorded as such holds nobody else up.
func TestMissingRecordingIsRecordedFirst(t *testing.T) {
	app, id, episodes := knownProblemArchive(t)
	c := app.Roots.catalogue
	m, e := loadCatalogueMeta(t.Context(), c, id)
	catMust(t, e)
	job := catalogueJob{id: episodes[0], podcast: id, source: int64(m.SourceGeneration), generation: int64(m.Generation)}
	gone := func(j catalogueJob, status int, now time.Time) bool {
		t.Helper()
		cause, e := recordEpisodeNotificationFailure(t.Context(), c, j, &mediaHTTPFailure{status: status}, now)
		catMust(t, e)
		var failure *mediaHTTPFailure
		if !errors.As(cause, &failure) {
			t.Fatal("cause lost", cause)
		}
		var v recordingGone
		return errors.As(cause, &v)
	}
	// It counts even if the next request is due already.
	if !gone(job, http.StatusNotFound, time.Now().Add(-48*time.Hour)) || !gone(job, http.StatusGone, time.Now()) {
		t.Error("recorded, but not passed on")
	}
	if gone(job, http.StatusForbidden, time.Now()) {
		t.Error("another answer")
	}
	job.generation++
	if gone(job, http.StatusNotFound, time.Now()) {
		t.Error("nothing was recorded")
	}
}

// An acknowledgement of an earlier run that ended by itself is not confused
// with a later one either, whatever the clock says then.
func TestEndedAcknowledgementKeepsItsTime(t *testing.T) {
	app, id, episodes := knownProblemArchive(t)
	c, now := app.Roots.catalogue, time.Now().Truncate(time.Millisecond)
	missing := func() {
		failEpisode(t, c, id, episodes[0], http.StatusNotFound, now.Add(-2*time.Hour))
		failEpisode(t, c, id, episodes[0], http.StatusNotFound, now.Add(-time.Minute))
	}
	missing()
	acknowledge(t, c, id, problemEpisode, causeGone, now)
	acknowledgementTimes.mu.Lock()
	acknowledgementTimes.times = map[int64]bool{} // the restart
	acknowledgementTimes.mu.Unlock()
	old := acknowledgedSeen(acknowledgedHere(podcastItems(t, c, id, now), problemEpisode, causeGone))
	write := func(statement string) {
		t.Helper()
		catMust(t, c.write(t.Context(), func(tx *sql.Tx) error { _, e := tx.ExecContext(t.Context(), statement); return e }))
	}
	write(`UPDATE episodes SET phase='skipped',acquisition_failures=0,acquisition_failed_at=NULL,acquisition_failure_state='none'`)
	pruneRecords(t, c, id, now)
	catalogueCount(t, c, "acknowledged_problems", 0)
	write(`UPDATE episodes SET phase='pending'`)
	missing()
	acknowledge(t, c, id, problemEpisode, causeGone, now)
	if e := setAcknowledged(t.Context(), c, id, problemEpisode, causeGone, old, true, now); !errors.Is(e, errProblemsChanged) {
		t.Fatal("an old page undid a new decision", e)
	}
	undo(t, c, id, problemEpisode, causeGone, now)
}
