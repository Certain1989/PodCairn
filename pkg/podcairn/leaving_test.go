package podcairn

import (
	"database/sql"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// The check says that everything is here only when a recent read of the whole
// feed proves it, and otherwise names exactly what is missing.
func TestReadyToLeaveNative(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	item := func(name, date string) string {
		return `<item><guid>guid-` + name + `</guid><title>Episode ` + name + `</title><pubDate>` + date + ` 12:00:00 GMT</pubDate><enclosure url="https://media.invalid/` + name + `.mp3" type="audio/mpeg"/></item>`
	}
	items := []string{item("one", "Thu, 01 Jan 2026"), item("two", "Thu, 08 Jan 2026"), `<item><guid>text</guid><title>Notice</title></item>`}
	refuse, conditional := map[string]bool{}, 0
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		var w *http.Response
		switch {
		case refuse[req.URL.Path]:
			w = syntheticResponse(req, nil, "")
			w.StatusCode = http.StatusNotFound
		case req.URL.Path != "/feed":
			// Different bytes for every episode.
			tagged := append(append([]byte("ID3\x04\x00\x00\x00\x00\x00\x14TIT2\x00\x00\x00\x0a\x00\x00\x03"), []byte((req.URL.Path + "         ")[:9])...), audio...)
			w = syntheticResponse(req, tagged, "audio/mpeg")
		default:
			if req.Header.Get("If-None-Match") != "" {
				conditional++
			}
			w = syntheticResponse(req, []byte(`<rss><channel><title>Synthetic</title>`+strings.Join(items, "")+`</channel></rss>`), "application/rss+xml")
			w.Header.Set("ETag", `"synthetic"`)
		}
		return w, nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed")
	catMust(t, e)
	app := &App{Roots: r, DataDir: anchorDir(r.media), Client: client, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat(), coverSlots: make(chan struct{}, 2)}
	app.scheduler = newScheduler(ctx, app)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	path := "/podcasts/" + publicID(id) + "/leaving"
	page := func(wants ...string) {
		t.Helper()
		w := testDocument(t, h, s, path)
		if w.Code != http.StatusOK {
			t.Fatal(w.Code, w.Body.String())
		}
		_, body, _ := strings.Cut(w.Body.String(), "<h1>")
		for _, want := range wants {
			if not, unwanted := strings.CutPrefix(want, "!"); unwanted == strings.Contains(body, strings.TrimPrefix(not, "!")) {
				t.Fatalf("%q in %s", want, body)
			}
		}
	}
	check := func(want string) {
		t.Helper()
		if w := request(h, postRequest(path, s, nil)); w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), path) {
			t.Fatal(w.Code, w.Body.String())
		}
		job, ok := app.scheduler.pop()
		if !ok {
			t.Fatal("no job")
		}
		app.scheduler.runJob(job)
		if got := app.scheduler.jobStatus(job.id); got != want {
			t.Fatal("check", got)
		}
	}

	page("Not everything is here yet", "was not read for this check yet", "2 episodes are not downloaded yet.", "Episode one", "Episode two")
	sampleDownload(t, r, client, id)
	page("Not confirmed", "2 files are due for verification.", "!Everything is here", "!Not everything")
	check("complete")
	page("Everything is here, but not all of it is verified", "2 files are due for verification.")
	_, e = verifyPodcast(ctx, r, id, "")
	catMust(t, e)
	if conditional != 0 {
		t.Fatal("a check must read the whole feed")
	}
	page("<h2 id=\"leaving-result\">Everything is here</h2>", "All 2 episodes", "1 entry without audio", "!Not confirmed", "!What is missing")

	// A new episode whose file is gone.
	items, refuse["/three.mp3"] = append(items, item("three", "Thu, 15 Jan 2026")), true
	check("complete")
	failEpisode(t, r.catalogue, id, func() (episode string) {
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT episode_id FROM episodes WHERE guid='guid-three'`).Scan(&episode)
		}))
		return episode
	}(), http.StatusNotFound, time.Now())
	page("Not everything is here yet", "1 episode is not downloaded yet.", "can’t archive it.", "!archive them", "HTTP 404", "Episode three", "!Episode one", "!Everything is here")

	// Skipping it on purpose is said as well.
	if w := request(h, postRequest("/podcasts/"+publicID(id)+"/skip", s, url.Values{"pattern": {"three"}})); w.Code != http.StatusSeeOther {
		t.Fatal("filter", w.Code)
	}
	check("complete")
	page("Everything is here, except what your filters skip", "Left out on purpose", "Episode three")

	// An episode that left the feed is kept, and does not count as listed.
	items = append(items[1:3:3], items[3])
	check("complete")
	page("1 of them no longer in the feed", "Everything is here")

	// Without an answer, or a while later, nothing is certain.
	refuse["/feed"] = true
	check("failed")
	page("Not confirmed", "last try to read the feed failed", "!Everything is here")
	refuse["/feed"] = false
	app.scheduler.retryClock = func() time.Time { return time.Now().Add(2 * time.Hour) }
	check("complete")
	v, e := readLeaving(ctx, app, id, time.Now().Add(leavingProof+time.Minute))
	if e != nil || v.Complete() || v.Unproven == "" {
		t.Fatal("old read counts as proof", e, v)
	}

	// An emptied feed proves nothing.
	items = items[1:2]
	check("complete")
	page("Not confirmed", "lists no episodes", "!Everything is here")

	catMust(t, editCatalogueMeta(ctx, r, id, func(m *PodcastMeta) bool { m.Paused = true; return true }))
	page("This podcast is paused", "!Check again")
	if w := request(h, postRequest(path, s, nil)); w.Code != http.StatusConflict {
		t.Fatal("paused podcast checked", w.Code)
	}
}
