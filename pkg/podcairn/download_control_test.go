package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// gatedBody delivers half of a recording and then waits like a slow host.
type gatedBody struct {
	ctx     context.Context
	raw     []byte
	entered chan<- struct{}
	release <-chan struct{}
	offset  int
}

func (b *gatedBody) Read(p []byte) (int, error) {
	if b.offset == len(b.raw) {
		return 0, io.EOF
	}
	end := len(b.raw)
	if b.offset < end/2 {
		end /= 2
	} else {
		select {
		case b.entered <- struct{}{}:
		case <-b.ctx.Done():
		}
		select {
		case <-b.release:
		case <-b.ctx.Done():
			return 0, b.ctx.Err()
		}
	}
	n := copy(p, b.raw[b.offset:end])
	b.offset += n
	return n, nil
}
func (*gatedBody) Close() error { return nil }

// One archived episode, a second one held in the middle of its download, a
// third one waiting. Delivery and management of the podcast must keep working.
func TestControlsDuringDownload(t *testing.T) {
	for _, stop := range []bool{false, true} {
		name := "pause"
		if stop {
			name = "stop"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r, _, _ := syntheticArchive(t)
			raw, e := os.ReadFile("testdata/episode.mp3")
			catMust(t, e)
			entered, release := make(chan struct{}, 1), make(chan struct{})
			var gate atomic.Bool
			client := &checkedClient{ctx: ctx, http: &http.Client{Transport: acquisitionTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/feed" {
					return syntheticResponse(req, nativeTestFeed(3), "application/rss+xml"), nil
				}
				res := syntheticResponse(req, raw, "audio/mpeg")
				if gate.Load() && strings.HasPrefix(req.URL.Path, "/audio/") {
					res.Body = &gatedBody{ctx: req.Context(), raw: raw, entered: entered, release: release}
				}
				return res, nil
			})}}
			id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed")
			catMust(t, e)
			first, e := nextCatalogueJob(ctx, r.catalogue, id)
			catMust(t, e)
			catMust(t, ingestCatalogueEpisode(ctx, r, client, first))
			gate.Store(true)

			var s *archiveScheduler
			g := newRSSNativeTLSConfigured(t, r, func(_ *httptest.Server, app *App) {
				app.Client = client
				s = newScheduler(ctx, app)
				app.scheduler = s
			})
			done := make(chan struct{})
			go func() { defer close(done); s.runNative(time.Hour, time.Hour) }()
			defer func() { cancel(); <-done }()
			select {
			case <-entered:
			case <-time.After(30 * time.Second):
				t.Fatal("second download not reached")
			}

			page := "/podcasts/" + publicID(id)
			manage := page + "/distribution"
			g.action(t, "/settings/distribution", "enable", "", 303)
			g.action(t, manage, "enable", "", 303)
			cred := g.action(t, manage, "create", "", 200)
			g.feed(t, id, cred, 1)
			media := "/archive/" + id + "/media/" + first.id
			if code, _, b := g.exchange(t, "GET", media, cred, nil, nil); code != 200 || len(b) == 0 {
				t.Fatal("archived episode not delivered during a download", code)
			}
			fresh := g.action(t, manage, "rotate", cred.user, 200)
			if fresh.user != cred.user {
				t.Fatal("rotation changed the user name")
			}
			g.action(t, manage, "revoke", fresh.user, 303)

			m, e := loadCatalogueMeta(ctx, r.catalogue, id)
			catMust(t, e)
			act := func(name string, want int) {
				t.Helper()
				if code, _, b := g.exchange(t, "POST", page+"/"+name, rssTestCredential{}, nil, pauseForm(m, url.Values{})); code != want {
					t.Fatalf("%s: %d %s", name, code, b)
				}
			}
			if stop {
				act("stop", 303)
			} else {
				act("pause", 303)
				close(release)
			}
			want := 2
			if stop {
				want = 1
			}
			var archived, intents, pending int
			var paused bool
			deadline := time.Now().Add(30 * time.Second)
			for {
				catMust(t, r.catalogue.read(context.WithValue(ctx, catalogueQueuedContext{}, true), func(q *sql.Conn) error {
					return q.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM episodes WHERE phase='archived'),(SELECT count(*) FROM intents),(SELECT count(*) FROM episodes WHERE phase='pending'),(SELECT paused FROM podcasts)`).Scan(&archived, &intents, &pending, &paused)
				}))
				if archived == want && intents == 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("archived %d, unresolved %d, pending %d", archived, intents, pending)
				}
				time.Sleep(20 * time.Millisecond)
			}
			if !paused || pending != 3-want {
				t.Fatalf("paused %t, pending %d", paused, pending)
			}
			names, e := os.ReadDir(anchorDir(r.staging))
			catMust(t, e)
			for _, n := range names {
				if !n.IsDir() {
					t.Fatal("partial file left behind", n.Name())
				}
			}
			gate.Store(false)
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				reason, e := deletionEligibility(ctx, q, id, false)
				if reason != "" {
					t.Fatal("podcast not deletable afterwards: ", reason)
				}
				return e
			}))
			m, e = loadCatalogueMeta(ctx, r.catalogue, id)
			catMust(t, e)
			act("resume", 303)
		})
	}
}

func TestPodcastLockLending(t *testing.T) {
	const id = "lent"
	reclaimed := lendPodcast(id)
	reclaimed() // without a holder it does nothing
	unlock := lockPodcast(id)
	expired, cancel := context.WithCancel(t.Context())
	cancel()
	if _, ok := sharePodcast(expired, id); ok {
		t.Fatal("reader admitted during exclusive work")
	}
	reclaim := lendPodcast(id)
	read, ok := sharePodcast(t.Context(), id)
	if !ok {
		t.Fatal("reader refused while access was lent")
	}
	if _, ok = tryLockPodcast(id); ok {
		t.Fatal("second writer admitted")
	}
	back := make(chan struct{})
	go func() { reclaim(); close(back) }()
	for podcastLent(id) {
		time.Sleep(time.Millisecond)
	}
	if _, ok = sharePodcast(expired, id); ok {
		t.Fatal("new reader admitted after reclaiming")
	}
	select {
	case <-back:
		t.Fatal("reclaimed while a reader was active")
	default:
	}
	read()
	read() // a repeated release must not count twice
	<-back
	unlock()
	reclaim() // must not disturb the next holder
	if next, ok := tryLockPodcast(id); !ok {
		t.Fatal("lock not released")
	} else {
		next()
	}
	if n := podcastLockCount(); n != 0 {
		t.Fatal("lock entries leaked", n)
	}
}

func podcastLent(id string) bool {
	podcastLocks.mu.Lock()
	defer podcastLocks.mu.Unlock()
	return podcastLocks.m[id].lent
}

// A server that stops in the middle of a small picture blocks nobody.
func TestReadersAdmittedWhilePictureArrives(t *testing.T) {
	r, media := companionPendingFixture(t, `<itunes:image xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" href="https://example.invalid/art.gif"/>`)
	arriving, finish := make(chan struct{}, 1), make(chan struct{})
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		res := syntheticResponse(req, nil, "image/gif")
		res.ContentLength = -1
		res.Body = io.NopCloser(&gatedBody{ctx: req.Context(), raw: []byte("GIF89a......"), entered: arriving, release: finish})
		return res, nil
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for finished := false; !finished; { // the picture is one of several extras
			finished, _ = acquireCompanion(t.Context(), r, client, testPodcastID, newPassBudget(media))
		}
	}()
	<-arriving
	now, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	unlock, ok := waitPodcast(now, testPodcastID, podcastShared)
	if ok {
		unlock()
	}
	close(finish)
	<-done
	if !ok {
		t.Fatal("reader refused")
	}
}

// An app that loads the feed must not make a confirmed action fail, while a
// second holder still does.
func TestClaimWaitsForReaders(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	reader, ok := sharePodcast(ctx, testPodcastID)
	if !ok {
		t.Fatal("reader refused")
	}
	time.AfterFunc(50*time.Millisecond, reader)
	changed, e := changeCatalogueMeta(ctx, r, testPodcastID, func(m *PodcastMeta) (bool, error) { return m.addRule("synthetic"), nil })
	if catMust(t, e); !changed {
		t.Fatal("setting not changed")
	}
	unlock := lockPodcast(testPodcastID)
	start := time.Now()
	if _, ok := claimPodcast(ctx, testPodcastID); ok || time.Since(start) > sharePodcastWait/2 {
		t.Fatal("did not refuse at once beside another holder", ok)
	}
	// A deletion waits for both.
	m, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	time.AfterFunc(50*time.Millisecond, unlock)
	if e := beginConfirmedDeletion(ctx, r, testPodcastID, m.Generation, 0, true); errors.Is(e, errWriterBusy) {
		t.Fatal(e)
	}
	reader, ok = sharePodcast(ctx, testPodcastID)
	if !ok {
		t.Fatal("access not given up")
	}
	reader()
}
