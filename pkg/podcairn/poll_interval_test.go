package podcairn

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestPollIntervalPerPodcast(t *testing.T) {
	app, id := nativeManagementApp(t, nativeManagementFeed)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	c := app.Roots.catalogue
	path := "/podcasts/" + publicID(id) + "/poll-interval"
	before, e := loadCatalogueMeta(t.Context(), c, id)
	catMust(t, e)
	if before.PollMinutes != 0 || app.scheduler.pollTick(time.Hour) != time.Hour {
		t.Fatal("own interval by default")
	}
	for _, bad := range []string{"", "-5", "7", "x"} {
		if w := request(h, postRequest(path, s, currentPauseForm(t, c, id, url.Values{"poll_minutes": {bad}}))); w.Code != 400 {
			t.Fatalf("%q accepted: %d", bad, w.Code)
		}
	}
	// The choice is only about scheduling: it works during a download and
	// keeps the accepted snapshot.
	unlock, ok := tryLockPodcast(id)
	if !ok {
		t.Fatal("busy")
	}
	w := request(h, postRequest(path, s, currentPauseForm(t, c, id, url.Values{"poll_minutes": {"15"}})))
	unlock()
	if w.Code != http.StatusSeeOther {
		t.Fatalf("save: %d", w.Code)
	}
	after, e := loadCatalogueMeta(t.Context(), c, id)
	catMust(t, e)
	if after.PollMinutes != 15 || after.Generation != before.Generation || !app.scheduler.pollReview.Load() {
		t.Fatalf("stored %d", after.PollMinutes)
	}
	if app.scheduler.pollTick(time.Hour) != 15*time.Minute || app.scheduler.pollTick(time.Minute) != time.Minute {
		t.Fatal("tick does not follow the shortest interval")
	}
	r := protectedRequest("GET", "/podcasts/"+publicID(id), nil)
	r.AddCookie(s.cookie)
	if body := request(h, r).Body.String(); !strings.Contains(body, "Look for new episodes<span>every 15 minutes</span>") || !strings.Contains(body, `<option value="15" selected>`) {
		t.Fatal("interval not shown")
	}
	stale := currentPauseForm(t, c, id, url.Values{"poll_minutes": {"0"}})
	stale.Set("generation", "99")
	if w := request(h, postRequest(path, s, stale)); w.Code != 409 {
		t.Fatalf("stale form: %d", w.Code)
	}
	if w := request(h, postRequest(path, s, currentPauseForm(t, c, id, url.Values{"poll_minutes": {"0"}}))); w.Code != http.StatusSeeOther || app.scheduler.pollTick(time.Hour) != time.Hour {
		t.Fatalf("reset: %d", w.Code)
	}
}

func TestPollDue(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	s := &archiveScheduler{pollInterval: time.Hour, pollEvery: 5 * time.Minute, polled: map[string]polledFeed{"a": {start, 3, 1}}}
	for _, v := range []struct {
		id      string
		minutes int
		gen     uint64
		after   time.Duration
		due     bool
	}{
		{"new", 0, 3, 0, true},
		{"a", 0, 3, 55 * time.Minute, false},
		{"a", 0, 3, 59 * time.Minute, true}, // a late previous pass does not cost a turn
		{"a", 5, 3, 5 * time.Minute, true},
		{"a", 1440, 3, 23 * time.Hour, false},
		{"a", 1440, 3, 24 * time.Hour, true},
		{"a", 1440, 4, time.Minute, true}, // changed settings need a new snapshot
	} {
		m := PodcastMeta{PollMinutes: v.minutes, Generation: v.gen, SourceGeneration: 1}
		if got := s.pollDue(v.id, &m, start.Add(v.after)); got != v.due {
			t.Errorf("%+v: due=%v", v, got)
		}
	}
}

// A pass skips a feed whose own interval has not elapsed, and a failed
// refresh is not counted as a check.
func TestPollPassHonoursOwnInterval(t *testing.T) {
	app, id := nativeManagementApp(t, nativeManagementFeed)
	s := app.scheduler
	s.pollInterval, s.pollEvery = time.Minute, time.Minute
	catMust(t, setPollMinutes(t.Context(), app.Roots.catalogue, bulkTarget{ID: id, Generation: metaOf(t, app, id).Generation, Source: metaOf(t, app, id).SourceGeneration}, 1440))
	calls := 0
	serve := app.Client
	app.Client = fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return nil, http.ErrHandlerTimeout
		}
		return serve.Do(req)
	})
	clock := time.Now()
	s.retryClock = func() time.Time { return clock }
	pass := func(after time.Duration) {
		p := s.startPoll()
		if p == nil {
			t.Fatal("no pass")
		}
		p.started = p.started.Add(after)
		for !s.stepPoll(p) {
		}
	}
	pass(0)
	if _, ok := s.polled[id]; ok || calls == 0 {
		t.Fatal("failed refresh recorded as a check")
	}
	clock = clock.Add(2 * time.Hour) // past the retry delay
	pass(0)
	seen := calls
	if _, ok := s.polled[id]; !ok {
		t.Fatal("successful refresh not recorded")
	}
	pass(time.Hour)
	if calls != seen {
		t.Fatal("feed checked before its own interval elapsed")
	}
	pass(24 * time.Hour)
	if calls == seen {
		t.Fatal("due feed not checked")
	}
}

func metaOf(t *testing.T, app *App, id string) PodcastMeta {
	t.Helper()
	m, e := loadCatalogueMeta(t.Context(), app.Roots.catalogue, id)
	catMust(t, e)
	return m
}
