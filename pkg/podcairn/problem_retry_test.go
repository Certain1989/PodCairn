package podcairn

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// What was acknowledged stays quiet through further attempts, checks of a feed
// whose addresses change every time, and restarts, for as long as it fails.
// Once it works again nothing is left of it, acknowledged or not.
func TestAcknowledgementOutlastsRetries(t *testing.T) {
	for name, acknowledged := range map[string]bool{"acknowledged": true, "open": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			problemRetries(t, acknowledged)
		})
	}
}

func problemRetries(t *testing.T, acknowledged bool) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	two := `<item><guid>two</guid><title>Two</title><enclosure url="https://media.invalid/two.mp3" type="audio/mpeg"/></item>`
	picture := noteTestPNG(t, 64)
	round, status := 0, http.StatusNotFound
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.HasPrefix(req.URL.Path, "/feed"):
			return syntheticResponse(req, []byte(fmt.Sprintf(`<rss xmlns:podcast="`+podcastNamespace+`" xmlns:itunes="`+itunesNS+`"><channel><title>Synthetic</title><description>Round %[1]d</description><itunes:image href="https://pictures.invalid/cover.jpg"/>
<item><guid>one</guid><title>One</title><enclosure url="https://media.invalid/one.mp3?key=%[1]d" type="audio/mpeg"/><podcast:transcript url="https://extras.invalid/one.txt?key=%[2]d" type="text/plain"/></item>
%[3]s</channel></rss>`, round, round/3, two)), "application/rss+xml"), nil
		case strings.HasSuffix(req.URL.Path, ".txt") && !strings.HasSuffix(req.URL.RawQuery, fmt.Sprint("=", round/3)):
			w := syntheticResponse(req, nil, "") // an address that the feed has replaced
			w.StatusCode = http.StatusNotFound
			return w, nil
		case status == http.StatusOK && strings.HasSuffix(req.URL.Path, ".txt"):
			return syntheticResponse(req, []byte("Synthetic words"), "text/plain"), nil
		case status == http.StatusOK && strings.HasSuffix(req.URL.Path, ".jpg"):
			return syntheticResponse(req, picture, "image/png"), nil
		case status == http.StatusOK || strings.HasPrefix(req.URL.Path, "/one.mp3"):
			return syntheticResponse(req, audio, "audio/mpeg"), nil
		case status == 0:
			return nil, errors.New("connection reset")
		}
		w := syntheticResponse(req, nil, "")
		w.StatusCode = status
		return w, nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed")
	catMust(t, e)
	defer func() { r.Close() }()

	clock := time.Now()
	var app *App
	restart := func() {
		t.Helper()
		catMust(t, r.Close())
		r, e = acquireArchiveRoots(ctx, config, media, false)
		catMust(t, e)
		app = &App{Roots: r, DataDir: anchorDir(r.media), Client: client, Heartbeat: NewPollHeartbeat()}
		app.scheduler = newScheduler(ctx, app)
		app.scheduler.retryClock = func() time.Time { return clock }
		app.notifications = newNotificationWorker(ctx, app)
	}
	restart()
	// A feed check at which everything is due once. What failed before has
	// lasted for two hours more by then.
	check := func() (open []problemItem, known, banner int) {
		t.Helper()
		round++
		clock = clock.Add(2 * time.Hour)
		write := func(query string) {
			t.Helper()
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.ExecContext(ctx, query); return e }))
		}
		write(`UPDATE companion_assets SET retry_at=max(1,retry_at-7200000) WHERE state='pending' AND retry_at>0`)
		observe := func() {
			t.Helper()
			catMust(t, app.notifications.reconcile(time.Now(), id))
		}
		if !app.scheduler.refreshArchive(id, newPassBudget(), nil) {
			t.Fatal("feed not read")
		}
		app.scheduler.mediaReady[id] = true
		observe()
		for range 4 {
			app.scheduler.acquireReady(newPassBudget())
			observe()
		}
		for _, v := range [][2]string{{"podcasts", "feed_failed_at"}, {"podcasts", "cover_failed_at"}, {"episodes", "acquisition_failed_at"}, {"companion_assets", "failed_at"}} {
			write(`UPDATE ` + v[0] + ` SET ` + v[1] + `=` + v[1] + `-7200000 WHERE ` + v[1] + ` IS NOT NULL`)
		}
		write(`UPDATE server_answers SET first_at=first_at-7200000,last_at=last_at-7200000`)
		observe()
		for _, i := range podcastItems(t, r.catalogue, id, time.Now()) {
			if i.Acknowledged.IsZero() && i.rule != "" {
				open = append(open, i)
			} else {
				known++
			}
		}
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) (e error) { banner, e = readNeedsOwner(ctx, q); return e }))
		return
	}
	acknowledgeAll := func() {
		t.Helper()
		restart()
		for _, kind := range []string{problemCover, problemEpisode, problemExtra} {
			if len(openProblems(podcastItems(t, r.catalogue, id, time.Now()), kind, "")) > 0 {
				acknowledge(t, r.catalogue, id, kind, "", time.Now())
			}
		}
	}
	for range 3 {
		check()
	}
	raised := func(answer int) {
		t.Helper()
		status = answer
		want := 2
		if answer == http.StatusNotFound {
			want = 1 // the episode; a cover or an extra that is gone needs nobody
		}
		if open, _, banner := check(); len(open) < want || banner != 1 {
			t.Fatalf("answer %d not raised: banner %d, open %+v", answer, banner, open)
		}
	}
	quiet := func(answers ...int) {
		t.Helper()
		for _, status = range answers {
			if open, known, banner := check(); len(open) != 0 || known < 3 || banner != 0 {
				t.Fatalf("answer %d: known %d, banner %d, open %+v", status, known, banner, open)
			}
		}
	}
	solved := func() {
		t.Helper()
		status = http.StatusOK
		for i := range 10 { // one failing extra per feed check
			open, known, banner := check()
			if len(open)+known+banner == 0 {
				return
			}
			if i == 9 {
				t.Fatalf("not solved: known %d, banner %d, open %+v", known, banner, open)
			}
		}
	}
	raised(404)
	if acknowledged {
		acknowledgeAll()
		quiet(404, 503, 0)
		restart()
		quiet(404)
		for range 4 { // refused access is news, once for each
			raised(403)
		}
		acknowledgeAll()
		quiet(404, 403)
	}
	solved()
}

// One recording that the publisher no longer has doesn't hold up the others,
// and is asked for again at a growing distance instead of at every pass.
func TestMissingRecordingHoldsNobodyUp(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	defer r.Close()
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	var items strings.Builder
	for i := 1; i <= 9; i++ {
		fmt.Fprintf(&items, `<item><guid>%[1]d</guid><title>Episode %[1]d</title><enclosure url="https://media.invalid/%[1]d.mp3" type="audio/mpeg"/></item>`, i)
	}
	asked, answer := map[string]int{}, http.StatusNotFound
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		name := strings.TrimPrefix(req.URL.Path, "/")
		if name == "feed" {
			return syntheticResponse(req, []byte(`<rss><channel><title>Synthetic</title>`+items.String()+`</channel></rss>`), "application/rss+xml"), nil
		}
		asked[name]++
		if strings.Contains("1.mp3 2.mp3 4.mp3 5.mp3 7.mp3", name) && answer != http.StatusOK {
			w := syntheticResponse(req, nil, "")
			w.StatusCode = answer
			return w, nil
		}
		return syntheticResponse(req, audio, "audio/mpeg"), nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed")
	catMust(t, e)
	app := &App{Roots: r, DataDir: anchorDir(r.media), Client: client, Heartbeat: NewPollHeartbeat()}
	app.scheduler = newScheduler(ctx, app)
	archived := func() (n int) {
		t.Helper()
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT count(*) FROM episodes WHERE podcast_id=? AND phase='archived'`, id).Scan(&n)
		}))
		return
	}
	pass := func() {
		app.scheduler.mediaReady[id] = true
		app.scheduler.acquireReady(newPassBudget())
	}
	shift := func(minutes int) {
		t.Helper()
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, `UPDATE server_answers SET first_at=first_at-?1,last_at=last_at-?1; UPDATE episodes SET acquisition_failed_at=acquisition_failed_at-?1`, minutes*60000)
			return e
		}))
	}
	pass()
	if n := archived(); n != 4 || asked["1.mp3"] != 1 || asked["7.mp3"] != 1 {
		t.Fatal("missing recordings held up the others", n, asked)
	}
	if app.scheduler.retryBlocked(id, "media", time.Now()) {
		t.Fatal("the podcast waits")
	}
	pass()
	if asked["1.mp3"] != 1 {
		t.Fatal("asked again at once", asked)
	}
	shift(2)
	pass()
	pass()
	if asked["1.mp3"] != 2 || asked["7.mp3"] != 2 {
		t.Fatal("not asked again after a while", asked)
	}
	shift(1) // it has been gone for two minutes at the last answer
	pass()
	if asked["1.mp3"] != 2 {
		t.Fatal("the distance doesn't grow", asked)
	}
	if !app.scheduler.mediaReady[id] {
		t.Fatal("not asked again before the next look at the feed")
	}
	shift(600)
	pass()
	shift(359)
	pass()
	if asked["1.mp3"] != 3 {
		t.Fatal("asked again within six hours", asked)
	}
	shift(2)
	answer = http.StatusOK
	pass()
	if n := archived(); n != 9 {
		t.Fatal("not archived when it is back", n, asked)
	}
}

// The recording has two addresses, and their answers differ all day.
func TestMissingRecordingAtTwoAddresses(t *testing.T) {
	ctx := t.Context()
	app, id := nativeManagementApp(t, nativeManagementFeed)
	c := app.Roots.catalogue
	j, e := selectCatalogueJob(ctx, c, id, 0, false)
	catMust(t, e)
	catMust(t, c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT source_generation,generation FROM podcasts WHERE podcast_id=?`, id).Scan(&j.source, &j.generation)
	}))
	start, answers := time.Now(), []int{http.StatusInternalServerError, http.StatusNotFound}
	day := func(n int, step time.Duration) (asked int) {
		t.Helper()
		for at := time.Duration(0); at < 24*time.Hour; at += step {
			now := start.Add(time.Duration(n)*24*time.Hour + at)
			var waits bool
			catMust(t, c.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, `SELECT `+goneEpisodeSQL("?3")+` FROM episodes e WHERE e.podcast_id=?1 AND e.episode_id=?2`, id, j.id, now.UnixMilli()).Scan(&waits)
			}))
			if waits {
				continue
			}
			asked++
			for _, status := range answers {
				_, e := recordEpisodeNotificationFailure(ctx, c, j, &mediaHTTPFailure{status: status}, now)
				catMust(t, e)
			}
		}
		return asked
	}
	if asked := day(0, time.Minute); asked < 5 || asked > 30 {
		t.Error("asked on the first day", asked)
	}
	for n := 1; n < 7; n++ {
		if asked := day(n, 10*time.Minute); asked < 3 || asked > 4 {
			t.Error("asked in the first week", n, asked)
		}
	}
	// The server that fails as well may have it again soon.
	if asked := day(7, 10*time.Minute); asked < 3 || asked > 4 {
		t.Error("asked after a week", asked)
	}
	answers = answers[1:]
	for n := 8; n < 14; n++ { // the week begins when nothing else was answered
		if asked := day(n, 10*time.Minute); asked < 3 || asked > 4 {
			t.Error("asked in the first week without a recording", n, asked)
		}
	}
	day(14, 10*time.Minute)
	day(15, 10*time.Minute)
	for n := 16; n < 19; n++ {
		if asked := day(n, 10*time.Minute); asked != 1 {
			t.Error("asked after a week without a recording", n, asked)
		}
	}
}

// A repair whose recording the publisher doesn't have stops no download.
func TestMissingRepairSourceHoldsNobodyUp(t *testing.T) {
	r, _, episode, _, raw, _, item := upstreamRepairFixture(t)
	fixture := repairFixtureClient(t, item.Enclosure.URL, raw)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() == item.Enclosure.URL {
			w := syntheticResponse(req, nil, "")
			w.StatusCode = 404
			return w, nil
		}
		return fixture.Do(req)
	})
	app := &App{Roots: r, DataDir: anchorDir(r.media), Client: client}
	job := schedulerJob{kind: "repair-preview", podcastID: testPodcastID, episode: episode, repair: repairJobSpec{authority: browserRepairAuthority("synthetic"), mode: "missing-exact", source: "upstream"}}
	report, e := executeRepairJob(t.Context(), app, job)
	if e == nil && report.Status == "awaiting-confirmation" {
		t.Fatal("repaired from a missing recording")
	}
	if e = nativeRetryGate(t.Context(), r.catalogue, testPodcastID, "media", time.Now()); e != nil {
		t.Error("the podcast waits:", e)
	}
}

// A missing recording asks for the owner once. After an acknowledgement or a new
// attempt it is only noted, and the attempts go on.
func TestMissingRecordingGoesQuiet(t *testing.T) {
	for _, action := range []string{"retry", "acknowledge"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			r, _, _ := syntheticArchive(t)
			defer r.Close()
			audio, e := os.ReadFile("testdata/media/plain.mp3")
			catMust(t, e)
			asked, answer := 0, http.StatusNotFound
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/feed" {
					return syntheticResponse(req, []byte(`<rss><channel><title>Synthetic</title><item><guid>one</guid><title>One</title><enclosure url="https://media.invalid/one.mp3" type="audio/mpeg"/></item></channel></rss>`), "application/rss+xml"), nil
				}
				if asked++; answer == http.StatusOK {
					return syntheticResponse(req, audio, "audio/mpeg"), nil
				}
				w := syntheticResponse(req, nil, "")
				w.StatusCode = answer
				return w, nil
			})
			id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed")
			catMust(t, e)
			app := &App{Roots: r, DataDir: anchorDir(r.media), Client: client, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat()}
			app.scheduler = newScheduler(ctx, app)
			g := testGate(t, app)
			h, s := g.middleware(app.routes()), sessionFor(t, g)
			pass := func() {
				t.Helper()
				app.scheduler.mediaReady[id] = true
				app.scheduler.acquireReady(newPassBudget())
				observeProblems(t, r.catalogue, id, time.Now())
			}
			later := func(hours int) {
				t.Helper()
				catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
					_, e := tx.ExecContext(ctx, `UPDATE server_answers SET first_at=first_at-?1,last_at=last_at-?1; UPDATE episodes SET acquisition_failed_at=acquisition_failed_at-?1`, hours*3600000)
					return e
				}))
			}
			page := func(wants ...string) string {
				t.Helper()
				body := testDocument(t, h, s, "/problems").Body.String()
				_, body, _ = strings.Cut(body, `data-view-region="problems"`)
				body, _, _ = strings.Cut(body, `id="limits"`)
				for _, want := range wants {
					want, not := strings.CutPrefix(want, "!")
					if strings.Contains(body, want) == not {
						t.Fatalf("%q, not wanted: %v\n%s", want, not, body)
					}
				}
				return body
			}
			pass()
			later(8)
			pass()
			later(8)
			pass()
			body := page("Needs you", "“Episode” can’t be downloaded.", "HTTP 404", ">Try again<", ">Acknowledge<", "!is not available")
			_, form, _ := strings.Cut(body, `name="action" value="`+action+`"`)
			_, form, _ = strings.Cut(form, `name="seen" value="`)
			seen, _, _ := strings.Cut(form, `"`)
			before := asked
			later(1)               // too early for the next attempt by itself
			if action == "retry" { // another recording makes the podcast wait
				catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
					_, e := tx.ExecContext(ctx, `INSERT INTO upstream_retry(podcast_id,operation,failures,retry_at) VALUES(?,'media',1,?) ON CONFLICT DO UPDATE SET retry_at=excluded.retry_at`, id, time.Now().Add(time.Hour).UnixMilli())
					return e
				}))
			}
			w := request(h, postRequest("/podcasts/"+publicID(id)+"/problems", s, url.Values{"action": {action}, "kind": {problemEpisode}, "seen": {seen}}))
			if want := map[string]int{"retry": http.StatusAccepted, "acknowledge": http.StatusSeeOther}[action]; w.Code != want {
				t.Fatal(w.Code, w.Body.String())
			}
			if action == "retry" {
				job := app.scheduler.queue[0]
				app.scheduler.queue = nil
				app.scheduler.runJob(job)
			}
			pass()
			if want := map[string]int{"retry": 1}[action]; asked != before+want {
				t.Fatal("asked", asked-before)
			}
			quiet := []string{"!Needs you", "“Episode” is not available.", "HTTP 404", "!>Acknowledged", "!Sorting itself out", "!>Try again<"}
			page(quiet...)
			if body := testDocument(t, h, s, "/podcasts/"+publicID(id)).Body.String(); !strings.Contains(body, "Archived, but 1 recording is not available") {
				t.Fatal(body)
			}
			before = asked
			later(8)
			pass()
			if asked != before+1 {
				t.Fatal("not asked again by itself", asked-before)
			}
			page(quiet...)
			later(8)
			answer = http.StatusForbidden
			pass()
			page("Needs you", "HTTP 403", "!>Try again<", ">Acknowledge<")
			answer = http.StatusOK
			app.scheduler.retryClock = func() time.Time { return time.Now().Add(2 * time.Hour) }
			pass()
			page("!Needs you", "!is not available", `!id="acknowledged"`)
		})
	}
}

func TestAcknowledgementCoversCause(t *testing.T) {
	for _, v := range []struct {
		kind, acknowledged, now string
		want                    bool
	}{
		{problemEpisode, causeGone, causeGone, true},
		{problemEpisode, causeFailing, causeGone, true}, // the first answer since an upgrade
		{problemEpisode, causeRefused, causeServer, true},
		{problemEpisode, causeGone, causeUnknown, true},
		{problemEpisode, causeGone, causeRefused, false},
		{problemFeed, causeRefused, causeBlocked, false},
		{problemFile, "missing", "mismatch", false},
		{problemHeld, "length-mismatch", "unsupported-content-type", false},
	} {
		if got := (problemItem{Kind: v.kind, Cause: v.acknowledged}).covers(v.now); got != v.want {
			t.Errorf("%+v: %v", v, got)
		}
	}
}

// What the publisher no longer has is noted, apart from the problems, and
// nobody is asked to act on it.
func TestNotOfferedStandsApart(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	defer r.Close()
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	transcript, answer := "first", map[string]int{}
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		name := strings.TrimPrefix(req.URL.Path, "/")
		status := answer[name]
		if status == 0 {
			status = http.StatusNotFound
		}
		switch {
		case name == "feed":
			return syntheticResponse(req, []byte(`<rss xmlns:podcast="`+podcastNamespace+`" xmlns:itunes="`+itunesNS+`"><channel><title>Synthetic</title><itunes:image href="https://media.invalid/cover.jpg"/>
<item><guid>one</guid><title>One</title><enclosure url="https://media.invalid/one.mp3" type="audio/mpeg"/><podcast:transcript url="https://media.invalid/`+transcript+`.txt" type="text/plain"/><podcast:transcript url="https://media.invalid/words.srt" type="application/x-subrip"/></item></channel></rss>`), "application/rss+xml"), nil
		case name == "one.mp3":
			return syntheticResponse(req, audio, "audio/mpeg"), nil
		case status == http.StatusOK:
			return syntheticResponse(req, []byte("Synthetic words"), "text/plain"), nil
		}
		w := syntheticResponse(req, nil, "")
		w.StatusCode = status
		return w, nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed")
	catMust(t, e)
	app := &App{Roots: r, DataDir: anchorDir(r.media), Client: client, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat()}
	app.scheduler = newScheduler(ctx, app)
	clock := time.Now()
	app.scheduler.retryClock = func() time.Time { return clock }
	g := testGate(t, app)
	h, s := g.middleware(app.routes()), sessionFor(t, g)
	page := func(path string, wants ...string) {
		t.Helper()
		w := testDocument(t, h, s, path)
		_, body, _ := strings.Cut(w.Body.String(), "<main")
		if path == "/problems" {
			_, body, _ = strings.Cut(body, `data-view-region="problems"`)
			body, _, _ = strings.Cut(body, `id="limits"`)
			if strings.Count(body, ` id="`+publicID(id)+`"`) != 1 {
				t.Errorf("the podcast has no single place on the page: %s", body)
			}
		}
		for _, want := range wants {
			want, not := strings.CutPrefix(want, "!")
			if w.Code != http.StatusOK || strings.Contains(body, want) == not {
				t.Errorf("%s: %q, not wanted: %v\n%s", path, want, not, body)
			}
		}
	}
	// The picture of the podcast is its cover and an extra.
	// hours lets time pass, with a look at the feed in each hour.
	hours := func(n int) (banner int) {
		t.Helper()
		for range n {
			clock = clock.Add(time.Hour)
			if !app.scheduler.refreshArchive(id, newPassBudget(), nil) {
				t.Fatal("feed not read")
			}
			for range 4 {
				app.scheduler.mediaReady[id] = true
				app.scheduler.acquireReady(newPassBudget())
			}
			for _, query := range []string{
				`UPDATE podcasts SET cover_failed_at=cover_failed_at-3600000 WHERE cover_failed_at IS NOT NULL`,
				`UPDATE companion_assets SET failed_at=failed_at-3600000,retry_at=1 WHERE state='pending' AND failures>0`,
				`UPDATE companion_declarations SET retry_at=0 WHERE retry_at>0 AND current_id IS NULL`,
				`UPDATE server_answers SET first_at=first_at-3600000,last_at=last_at-3600000`,
			} {
				catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.ExecContext(ctx, query); return e }))
			}
			observeProblems(t, r.catalogue, id, time.Now())
		}
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) (e error) { banner, e = readNeedsOwner(ctx, q); return e }))
		return
	}

	if banner := hours(4); banner != 0 {
		t.Fatal("the owner is asked to act", banner)
	}
	_, e = verifyPodcast(ctx, r, id, "")
	catMust(t, e)
	page("/problems", "Not available from the publisher", "3 extras are not available.", "The cover is not available.", "HTTP 404", "Show extras", "!Needs you", "!Sorting itself out", "!Acknowledge<", "!could not be archived yet", "!needs a look", "!A download from another server failed", "!Everything’s fine")
	page("/problems?issue=unavailable", "3 extras are not available.")
	page("/", "Archived, some extras are missing", "!does not solve itself")
	page(problemDetailLink(publicID(id), "incomplete", 0), "The publisher’s server does not deliver it", "3 extras")

	// Neither does another login for the feed ask the owner to act.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { return storeFeedLogin(ctx, tx, id, nil) }))
	observeProblems(t, r.catalogue, id, time.Now())
	page("/problems", "3 extras are not available.", "The cover is not available.", "!Needs you")

	// A fault of the server changes nothing about that.
	answer["cover.jpg"], answer["words.srt"], answer["first.txt"] = 503, 500, 502
	if banner := hours(3); banner != 0 {
		t.Fatal("a fault of the server is news", banner)
	}
	page("/problems", "3 extras are not available.", "The cover is not available.", "!Needs you")

	// Refused access is a problem, and only of the thing that is refused.
	answer = map[string]int{"words.srt": 403}
	if banner := hours(3); banner != 1 {
		t.Fatal("refused access is not reported", banner)
	}
	page("/problems", "Needs you", "1 extra can’t be downloaded.", "HTTP 403", "2 extras are not available.", "!could not be archived yet")
	// A server that answers both in turn has one problem, not a new one each time.
	for _, status := range []int{404, 403, 503, 404, 500, 403, 404} {
		answer["words.srt"] = status
		if banner := hours(1); banner != 1 {
			t.Fatal("another problem at each answer", status, banner)
		}
	}
	answer["words.srt"] = 403
	hours(1)
	acknowledge(t, r.catalogue, id, problemExtra, "", time.Now())
	page("/problems", "!Needs you", ">Acknowledged<", "1 extra can’t be downloaded.", "2 extras are not available.", "!Sorting itself out")

	// The feed names another address, and the extra is archived from there.
	transcript, answer = "second", map[string]int{"second.txt": 200, "words.srt": 404}
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { // a day since the refusal
		_, e := tx.ExecContext(ctx, `UPDATE server_answers SET first_at=first_at-86400000,last_at=last_at-86400000`)
		return e
	}))
	if banner := hours(3); banner != 0 {
		t.Fatal("banner", banner)
	}
	page("/problems", "2 extras are not available.", "!Needs you", "!can’t be downloaded")
	page(problemDetailLink(publicID(id), "incomplete", 0), "2 extras")
	answer = map[string]int{"second.txt": 200, "words.srt": 200}
	hours(3)
	page("/problems", "1 extra is not available.", "The cover is not available.")
}
