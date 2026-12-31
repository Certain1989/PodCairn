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

func TestAudioAddress(t *testing.T) {
	for _, v := range []struct {
		a, b string
		same bool
	}{
		{"https://a.invalid/e/1.mp3?token=1", "https://a.invalid/e/1.mp3?token=2", true},
		{"https://a.invalid/e/1.mp3", "https://track.invalid/r/a.invalid/e/1.mp3", true},
		{"https://one.invalid/x/a.invalid/e/1.mp3", "https://two.invalid/y/z/a.invalid/e/1.mp3?s=1", true},
		{"https://a.invalid/e/1.mp3", "https://a.invalid/e/1-fixed.mp3", false},
		{"https://a.invalid/e/1.mp3", "https://b.invalid/e/1.mp3", false},
	} {
		ah, ap := audioAddress(v.a)
		bh, bp := audioAddress(v.b)
		if (ah == bh && ap == bp) != v.same {
			t.Errorf("%s and %s: %s/%s %s/%s", v.a, v.b, ah, ap, bh, bp)
		}
	}
}

func TestAudioChangeStates(t *testing.T) {
	const original = "https://a.invalid/1.mp3"
	now := time.UnixMilli(1000)
	start := audioChange{locator: original, state: audioChangeSettled, length: 10}
	step := func(v audioChange, address string, length int64, state string, changed bool) audioChange {
		t.Helper()
		next, ok := v.next(original, EpisodeEntry{EnclosureURL: address, EnclosureLength: length}, now)
		if ok != changed || next.state != state {
			t.Fatalf("%s: %+v %v", address, next, ok)
		}
		return next
	}
	step(start, original+"?t=2", 11, audioChangeSettled, false)
	step(start, "https://b.invalid/2.mp3", 11, audioChangeSettled, true)
	v := step(start, "https://a.invalid/2.mp3", 12, audioChangeObserved, true)
	if v.previousLength != 10 || v.length != 12 || v.seen != 1000 {
		t.Fatalf("%+v", v)
	}
	// An address that never lasts starts over and keeps the last real length.
	v = step(v, "https://a.invalid/3.mp3", 13, audioChangeObserved, true)
	if v.previousLength != 10 || v.length != 13 {
		t.Fatalf("%+v", v)
	}
	v.state = audioChangeOpen
	step(v, "https://a.invalid/3.mp3?x", 13, audioChangeOpen, false)
	step(v, original, 10, audioChangeSettled, true)
	v.state = audioChangeDismissed
	step(v, "https://a.invalid/4.mp3", 14, audioChangeObserved, true)
	// Choosing another format of the same item is not a change.
	if _, ok := start.next(original, EpisodeEntry{EnclosureURL: "https://a.invalid/1.flac", editions: []string{original, "https://a.invalid/1.flac"}}, now); ok {
		t.Fatal("format choice counted as a change")
	}
}

// One podcast through the whole life of a replaced recording.
func TestReplacedAudioIsNotedKeptAndRemoved(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	original, newer := readSemanticFixture(t, "media/plain.mp3"), taggedMP3(t, "Corrected")
	item := func(n int, path, title, notes string, length int) string {
		return fmt.Sprintf(`<item><guid>g%d</guid><title>%s</title><description>%s</description><pubDate>Mon, 02 Jan 2023 15:04:0%d +0000</pubDate><enclosure url="https://media.invalid/%s" type="audio/mpeg" length="%d"/></item>`, n, title, notes, n, path, length)
	}
	feed := ""
	publish := func(items ...string) {
		feed = `<rss><channel><title>Show</title>` + strings.Join(items, "") + `</channel></rss>`
	}
	size := len(original)
	publish(item(1, "a/1.mp3", "One", "old", size), item(2, "a/2.mp3", "Two", "old", size))
	calls := map[string]int{}
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		calls[req.URL.Path]++
		switch {
		case req.URL.Path == "/feed":
			return syntheticResponse(req, []byte(feed), "application/rss+xml"), nil
		case strings.HasPrefix(req.URL.Path, "/b/"):
			return syntheticResponse(req, newer, "audio/mpeg"), nil
		}
		return syntheticResponse(req, original, "audio/mpeg"), nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed")
	catMust(t, e)
	for range 2 {
		j, e := nextCatalogueJob(ctx, r.catalogue, id)
		catMust(t, e)
		catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	}
	var one, two string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT (SELECT episode_id FROM episodes WHERE guid='g1'),(SELECT episode_id FROM episodes WHERE guid='g2')`).Scan(&one, &two)
	}))
	refresh := func() { t.Helper(); catMust(t, refreshCatalogue(ctx, r, client, id, nil)) }
	age := func() {
		t.Helper()
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, `UPDATE audio_changes SET seen_at=seen_at-90000000`)
			return e
		}))
	}
	view := func(episode string) episodeInspection {
		t.Helper()
		v, e := readEpisodeInspection(ctx, r.catalogue, id, episode, "")
		catMust(t, e)
		return v
	}
	shown := func(episode string) []audioChoice {
		t.Helper()
		choice, ok := parseAudioChoice(view(episode).Change.Choice)
		if !ok {
			t.Fatal("unusable form value")
		}
		return []audioChoice{choice}
	}
	count := func(query string) (n int) {
		t.Helper()
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error { return q.QueryRowContext(ctx, query).Scan(&n) }))
		return
	}

	// A new address with a new length is the same episode, not a conflict.
	publish(item(1, "b/1.mp3", "One", "new notes", len(newer)), item(2, "b/2.mp3", "Two", "old", len(newer)))
	refresh()
	if view(one).Change != nil || count(`SELECT count(*) FROM observations WHERE kind='conflict'`) != 0 {
		t.Fatal("unconfirmed change shown, or a conflict recorded")
	}
	refresh()
	if view(one).Change != nil {
		t.Fatal("change confirmed too early")
	}
	age()
	refresh()
	c := view(one).Change
	if c == nil || !c.Open() || c.Changes != 1 || c.Nearby != 1 || !c.Described || c.PreviousLength != int64(size) || c.Length != int64(len(newer)) || view(two).Change.Described {
		t.Fatalf("note %+v", c)
	}
	acquire := func() {
		t.Helper()
		for range 8 {
			done, e := acquireCompanion(ctx, r, client, id, newPassBudget())
			catMust(t, e)
			if done {
				return
			}
		}
		t.Fatal("downloads did not finish")
	}
	acquire()
	if calls["/b/1.mp3"] != 0 || calls["/a/1.mp3"] != 1 {
		t.Fatal("audio downloaded without a decision", calls)
	}
	catMust(t, decideAudioChanges(ctx, r.catalogue, id, shown(one), "", true))
	// Notes other than those on the page are not dismissed with them, whatever
	// the clock said.
	open := func() (all string) {
		t.Helper()
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) (e error) { _, all, e = openAudioChanges(ctx, q, id); return }))
		return
	}
	address := func(v string) {
		t.Helper()
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return exactlyOne(tx.ExecContext(ctx, `UPDATE audio_changes SET locator=? WHERE episode_id=?`, v, two))
		}))
	}
	page, all := shown(two), open()
	address("https://media.invalid/other/2.mp3")
	for _, keep := range []bool{true, false} {
		if e = decideAudioChanges(ctx, r.catalogue, id, page, "", keep); !errors.Is(e, errStaleSettings) {
			t.Fatal("decided about another version", e)
		}
	}
	if e = decideAudioChanges(ctx, r.catalogue, id, nil, all, false); !errors.Is(e, errStaleSettings) || view(two).Change.State != audioChangeOpen {
		t.Fatal("a note the operator did not see was dismissed", e)
	}
	address("https://media.invalid/b/2.mp3")
	// The same address is another question when it comes back later.
	again := func(n int) {
		t.Helper()
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return exactlyOne(tx.ExecContext(ctx, `UPDATE audio_changes SET changes=changes+? WHERE episode_id=?`, n, two))
		}))
	}
	again(2)
	if e = decideAudioChanges(ctx, r.catalogue, id, page, "", false); !errors.Is(e, errStaleSettings) {
		t.Fatal("decided about a later change to the same address", e)
	}
	if e = decideAudioChanges(ctx, r.catalogue, id, nil, all, false); !errors.Is(e, errStaleSettings) {
		t.Fatal("decided about a later change with the others", e)
	}
	again(-2)
	if e = decideAudioChanges(ctx, r.catalogue, id, nil, all, true); e == nil {
		t.Fatal("all new versions kept at once")
	}
	catMust(t, decideAudioChanges(ctx, r.catalogue, id, nil, all, false))
	acquire()
	// The kept version survives further feeds.
	publish(item(1, "b/1.mp3", "One", "newer notes", len(newer)))
	refresh()
	acquire()
	v := view(one)
	if v.Change.State != audioChangeKept || view(two).Change.State != audioChangeDismissed || len(v.Recordings) != 1 || !v.Recordings[0].Newer || v.Recordings[0].State != "Archived" || !v.Recordings[0].Removable || v.Recordings[0].Size != int64(len(newer)) || calls["/b/1.mp3"] != 1 || calls["/b/2.mp3"] != 0 {
		t.Fatalf("kept version %+v %v", v.Recordings, calls)
	}

	// Removal finishes after an interruption at any point and leaves the
	// original alone.
	files := func() (names []string) {
		t.Helper()
		d, e := protectedDirectory(ctx, r, id, false)
		catMust(t, e)
		defer d.Close()
		names, e = d.Readdirnames(-1)
		catMust(t, e)
		return
	}
	stopped := errors.New("stopped")
	for _, point := range []string{"recording-journaled", "recording-unlinked"} {
		recording := view(one).Recordings[0].ID
		if e = removeRecording(ctx, r, id, one, recording, func(at string) error {
			if at == point {
				return stopped
			}
			return nil
		}); !errors.Is(e, stopped) {
			t.Fatal(point, e)
		}
		if len(view(one).Recordings) == 1 && view(one).Recordings[0].Newer {
			t.Fatal("removed version still offered")
		}
		catMust(t, recoverRecordingRemovals(ctx, r))
		if len(files()) != 0 || len(view(one).Recordings) != 0 || view(one).Change.State != audioChangeDismissed || count(`SELECT count(*) FROM companion_removals`) != 0 {
			t.Fatal("removal incomplete after", point, files())
		}
		catMust(t, decideAudioChanges(ctx, r.catalogue, id, shown(one), "", true))
		acquire()
	}
	// Unexpected bytes are never deleted.
	recording := view(one).Recordings[0].ID
	d, e := protectedDirectory(ctx, r, id, false)
	catMust(t, e)
	defer d.Close()
	path := fmt.Sprintf("/proc/self/fd/%d/%s", d.Fd(), files()[0])
	catMust(t, os.WriteFile(path, []byte("changed"), 0600))
	if e = removeRecording(ctx, r, id, one, recording, nil); !errors.Is(e, errAcquisitionHeld) || len(files()) != 1 || count(`SELECT count(*) FROM companion_removals`) != 0 {
		t.Fatal("changed file removed", e)
	}
	catMust(t, os.WriteFile(path, newer, 0600))
	catMust(t, removeRecording(ctx, r, id, one, recording, nil))
	if e = removeRecording(ctx, r, id, one, recording, nil); !errors.Is(e, errStaleSettings) {
		t.Fatal("second removal", e)
	}
	catMust(t, r.catalogue.validate(ctx, true))
	if n := count(`SELECT count(*) FROM episodes WHERE phase='archived'`); n != 2 {
		t.Fatal("originals", n)
	}
	// The database knows exactly the states that the code uses.
	for state, valid := range map[string]bool{audioChangeObserved: true, audioChangeOpen: true, audioChangeKept: true, audioChangeDismissed: true, audioChangeSettled: true, "undecided": false, "": false} {
		undo := errors.New("undo")
		e := r.catalogue.write(ctx, func(tx *sql.Tx) error {
			if _, e := tx.ExecContext(ctx, `UPDATE audio_changes SET state=? WHERE episode_id=?`, state, one); e != nil {
				return e
			}
			return undo
		})
		if errors.Is(e, undo) != valid {
			t.Fatalf("state %q: %v", state, e)
		}
	}
	// A later change is a new question, and the count goes on.
	outdated := shown(one)
	publish(item(1, "b/3.mp3", "One", "newer notes", len(newer)))
	refresh()
	age()
	refresh()
	if c = view(one).Change; c == nil || !c.Open() || c.Changes != 2 || c.Described {
		t.Fatalf("second change %+v", c)
	}
	if e = decideAudioChanges(ctx, r.catalogue, id, outdated, "", true); !errors.Is(e, errStaleSettings) || view(one).Change.State != audioChangeOpen {
		t.Fatal("an outdated page decided about a newer version", e)
	}
	checkAudioChangePages(t, r, client, id, one, shown(one)[0])
}

func checkAudioChangePages(t *testing.T, r *archiveRoots, client HTTPClient, id, episode string, change audioChoice) {
	t.Helper()
	choice := change.String()
	app := &App{Roots: r, DataDir: anchorDir(r.media), Client: client, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat(), coverSlots: make(chan struct{}, 2)}
	app.scheduler = newScheduler(t.Context(), app)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	show := func(path string) string {
		r := protectedRequest("GET", path, nil)
		r.AddCookie(s.cookie)
		return request(h, r).Body.String()
	}
	base := "/podcasts/" + publicID(id)
	if b := show(base); !strings.Contains(b, "New audio from the publisher (1)") || strings.Contains(b, "media.invalid") {
		t.Fatal("podcast page without the note")
	}
	if b := show(base + "/episode/" + episode); !strings.Contains(b, "The publisher changed the audio") || !strings.Contains(b, "Keep new version") || strings.Contains(b, "media.invalid") {
		t.Fatal("episode page without the note")
	}
	if b := show(base); !strings.Contains(b, `value="`+choice+`"`) {
		t.Fatal("podcast page does not name the change")
	}
	var all string
	catMust(t, r.catalogue.read(t.Context(), func(q *sql.Conn) (e error) { _, all, e = openAudioChanges(t.Context(), q, id); return }))
	if b := show(base); !strings.Contains(b, `name="all" value="`+all+`"`) {
		t.Fatal("podcast page does not name all changes")
	}
	for _, v := range []struct {
		path string
		form url.Values
		code int
	}{
		{"/audio-changes", url.Values{"action": {"keep"}}, 400},
		{"/audio-changes", url.Values{"action": {"keep"}, "all": {"1"}}, 400},
		{"/audio-changes", url.Values{"action": {"other"}, "episode": {choice}}, 400},
		{"/audio-changes", url.Values{"action": {"dismiss"}, "episode": {strings.Repeat("0", 32) + "." + strings.Repeat("0", 32)}}, 409},
		{"/audio-changes", url.Values{"action": {"dismiss"}, "episode": {episode}}, 400},
		{"/audio-changes", url.Values{"action": {"dismiss"}, "all": {"yes"}}, 400},
		{"/audio-changes", url.Values{"action": {"dismiss"}, "all": {strings.Repeat("0", 32)}}, 409},
		{"/audio-changes", url.Values{"action": {"dismiss"}, "episode": {choice}, "from": {"episode"}}, 303},
		{"/audio-changes", url.Values{"action": {"dismiss"}, "episode": {choice}}, 409},
		{"/recordings/remove", url.Values{"episode": {episode}, "recording": {strings.Repeat("0", 64)}}, 400},
		{"/recordings/remove", url.Values{"episode": {episode}, "recording": {strings.Repeat("0", 64)}, "confirm": {"yes"}}, 409},
	} {
		if w := request(h, postRequest(base+v.path, s, v.form)); w.Code != v.code {
			t.Fatalf("%s %v: %d %s", v.path, v.form, w.Code, w.Body)
		}
	}
	if strings.Contains(show(base), "New audio from the publisher") {
		t.Fatal("dismissed note still listed")
	}
}
