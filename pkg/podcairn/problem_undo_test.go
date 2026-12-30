package podcairn

import (
	"context"
	"database/sql"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// extrasLab archives one episode whose extras get chosen answers, hour by hour.
type extrasLab struct {
	t      *testing.T
	ctx    context.Context
	app    *App
	id     string
	clock  time.Time
	answer map[string]int
}

func newExtrasLab(t *testing.T) *extrasLab {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	t.Cleanup(func() { r.Close() })
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	l := &extrasLab{t: t, ctx: ctx}
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		name := strings.TrimPrefix(req.URL.Path, "/")
		switch name {
		case "feed":
			return syntheticResponse(req, []byte(`<rss xmlns:podcast="`+podcastNamespace+`" xmlns:itunes="`+itunesNS+`"><channel><title>Synthetic</title><itunes:image href="https://media.invalid/cover1.jpg"/>
<item><guid>one</guid><title>One</title><enclosure url="https://media.invalid/one.mp3" type="audio/mpeg"/><podcast:transcript url="https://media.invalid/first1.txt" type="text/plain"/><podcast:transcript url="https://media.invalid/words.srt" type="application/x-subrip"/><podcast:chapters url="https://media.invalid/chapters.json" type="application/json+chapters"/></item></channel></rss>`), "application/rss+xml"), nil
		case "one.mp3":
			return syntheticResponse(req, audio, "audio/mpeg"), nil
		}
		status := l.answer[name]
		if status == 200 {
			return syntheticResponse(req, []byte("Synthetic words"), "text/plain"), nil
		}
		w := syntheticResponse(req, nil, "")
		w.StatusCode = status
		return w, nil
	})
	l.id, e = createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed")
	catMust(t, e)
	l.app = &App{Roots: r, DataDir: anchorDir(r.media), Client: client, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat()}
	l.app.scheduler = newScheduler(ctx, l.app)
	l.clock = time.Now()
	l.app.scheduler.retryClock = func() time.Time { return l.clock }
	return l
}
func (l *extrasLab) exec(q string, args ...any) {
	l.t.Helper()
	catMust(l.t, l.app.Roots.catalogue.write(l.ctx, func(tx *sql.Tx) error { _, e := tx.ExecContext(l.ctx, q, args...); return e }))
}
func (l *extrasLab) hours(n int) {
	l.t.Helper()
	for range n {
		l.clock = l.clock.Add(time.Hour)
		l.app.scheduler.refreshArchive(l.id, newPassBudget(), nil)
		for range 4 {
			l.app.scheduler.mediaReady[l.id] = true
			l.app.scheduler.acquireReady(newPassBudget())
		}
		l.exec(`UPDATE podcasts SET cover_failed_at=cover_failed_at-3600000 WHERE cover_failed_at IS NOT NULL`)
		l.exec(`UPDATE companion_assets SET failed_at=failed_at-3600000,retry_at=1 WHERE state='pending' AND failures>0`)
		l.exec(`UPDATE companion_declarations SET retry_at=0 WHERE retry_at>0 AND current_id IS NULL`)
		l.exec(`UPDATE server_answers SET first_at=first_at-3600000,last_at=last_at-3600000`)
		observeProblems(l.t, l.app.Roots.catalogue, l.id, time.Now())
	}
}
func (l *extrasLab) banner() (n int) {
	catMust(l.t, l.app.Roots.catalogue.read(l.ctx, func(q *sql.Conn) (e error) { n, e = readNeedsOwner(l.ctx, q); return e }))
	return
}

// Undo at the extras that can't be downloaded leaves the acknowledgement of one
// that stands under "Not available" at the moment.
func TestUndoLeavesUnavailableExtras(t *testing.T) {
	l := newExtrasLab(t)
	c := l.app.Roots.catalogue
	l.answer = map[string]int{"cover1.jpg": 404, "first1.txt": 403, "words.srt": 403, "chapters.json": 403}
	l.hours(3)
	acknowledge(t, c, l.id, problemExtra, "", time.Now())
	catalogueCount(t, c, "acknowledged_problems", 3)
	l.exec(`UPDATE server_answers SET first_at=first_at-86400000,last_at=last_at-86400000`)
	l.answer["chapters.json"] = 404
	l.hours(1)
	catMust(t, setAcknowledged(l.ctx, c, l.id, problemExtra, "", "", true, time.Now()))
	acknowledge(t, c, l.id, problemExtra, "", time.Now()) // both again
	l.answer["chapters.json"] = 403
	l.hours(1)
	if n := l.banner(); n != 0 {
		t.Error("Undo at two extras took back the acknowledgement of a third one")
	}
}

// Undo works although the address that was acknowledged is gone and only another
// one of the same extra is listed.
func TestUndoWithAnotherAddress(t *testing.T) {
	l := newExtrasLab(t)
	c := l.app.Roots.catalogue
	l.answer = map[string]int{"cover1.jpg": 404, "first1.txt": 403, "words.srt": 404, "chapters.json": 404}
	l.hours(3)
	acknowledge(t, c, l.id, problemExtra, "", time.Now())
	l.exec(`UPDATE server_answers SET first_at=first_at-86400000,last_at=last_at-86400000`)
	l.answer["first1.txt"], l.answer["words.srt"] = 404, 403
	l.hours(2)
	if l.banner() != 0 {
		t.Fatal("fixture: not covered")
	}
	catMust(t, setAcknowledged(l.ctx, c, l.id, problemExtra, "", "", true, time.Now()))
	if l.banner() != 1 {
		t.Error("Undo did nothing")
	}
}
