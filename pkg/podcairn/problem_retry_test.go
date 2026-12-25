package podcairn

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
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
		if !app.scheduler.refreshArchive(id, newPassBudget(app.DataDir), nil) {
			t.Fatal("feed not read")
		}
		app.scheduler.mediaReady[id] = true
		observe()
		for range 4 {
			app.scheduler.acquireReady(newPassBudget(app.DataDir))
			observe()
		}
		for _, v := range [][2]string{{"podcasts", "feed_failed_at"}, {"podcasts", "cover_failed_at"}, {"episodes", "acquisition_failed_at"}, {"companion_assets", "failed_at"}} {
			write(`UPDATE ` + v[0] + ` SET ` + v[1] + `=` + v[1] + `-7200000 WHERE ` + v[1] + ` IS NOT NULL`)
		}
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
			acknowledge(t, r.catalogue, id, kind, "", time.Now())
		}
	}
	for range 3 {
		check()
	}
	raised := func(answer int) {
		t.Helper()
		status = answer
		if open, _, banner := check(); len(open) < 2 || banner != 1 {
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
