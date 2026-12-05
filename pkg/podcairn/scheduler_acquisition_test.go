package podcairn

import (
	"context"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A real media response is held after receipt starts. Unrelated polling and
// queued management must finish without waiting for it, and the same archive
// must not have a second writer. Shutdown joins the cancelled media worker
// before reopening the catalogue and resuming from the durable state.
func TestSchedulerBlockedAcquisitionDoesNotBlockOtherArchives(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		name := "complete"
		if interrupted {
			name = "cancel-and-restart"
		}
		t.Run(name, func(t *testing.T) {
			r, config, media := syntheticArchive(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			raw, e := os.ReadFile("testdata/episode.mp3")
			catMust(t, e)
			feed := []byte(`<rss version="2.0"><channel><title>First archive</title><item><guid>one</guid><title>One</title><enclosure url="https://media.invalid/audio" type="audio/mpeg"/></item></channel></rss>`)
			other := []byte(`<rss version="2.0"><channel><title>Second archive</title></channel></rss>`)
			var polls atomic.Int32
			var audio atomic.Int32
			entered, release := make(chan struct{}), make(chan struct{})
			var closeRelease sync.Once
			unblock := func() { closeRelease.Do(func() { close(release) }) }
			defer unblock()
			var block, holdPoll atomic.Bool
			block.Store(true)
			pollHeld, pollRelease := make(chan struct{}), make(chan struct{})
			var releasePollOnce sync.Once
			releasePoll := func() { releasePollOnce.Do(func() { close(pollRelease) }) }
			defer releasePoll()
			client := &checkedClient{ctx: ctx, http: &http.Client{Transport: acquisitionTransport(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/a":
					return syntheticResponse(req, feed, "application/rss+xml"), nil
				case "/b":
					polls.Add(1)
					if holdPoll.CompareAndSwap(true, false) {
						close(pollHeld)
						select {
						case <-pollRelease:
						case <-req.Context().Done():
							return nil, req.Context().Err()
						}
					}
					return syntheticResponse(req, other, "application/rss+xml"), nil
				case "/audio":
					n := audio.Add(1)
					if block.Load() && n == 1 {
						close(entered)
						select {
						case <-release:
						case <-req.Context().Done():
							return nil, req.Context().Err()
						}
					}
					return syntheticResponse(req, raw, "audio/mpeg"), nil
				default:
					return nil, errOutboundPolicy
				}
			})}}
			a, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/a")
			catMust(t, e)
			b, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/b")
			catMust(t, e)
			ma, e := loadCatalogueMeta(ctx, r.catalogue, a)
			catMust(t, e)
			mb, e := loadCatalogueMeta(ctx, r.catalogue, b)
			catMust(t, e)
			app := &App{Roots: r, DataDir: media, Client: client, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat()}
			s := newScheduler(ctx, app)
			app.scheduler = s
			stopped := make(chan struct{})
			go func() { defer close(stopped); s.runNative(time.Second, time.Hour) }()
			join := func() {
				cancel()
				select {
				case <-stopped:
				case <-time.After(30 * time.Second):
					t.Fatal("scheduler did not join acquisition")
				}
			}
			defer join()
			select {
			case <-entered:
			case <-time.After(30 * time.Second):
				t.Fatal("media request not reached")
			}
			before := polls.Load()
			ids, e := s.enqueue([]schedulerJob{{kind: "refresh", slug: a, generation: ma.Generation, sourceGeneration: ma.SourceGeneration}, {kind: "refresh", slug: b, generation: mb.Generation, sourceGeneration: mb.SourceGeneration}})
			catMust(t, e)
			deadline := time.Now().Add(15 * time.Second)
			for s.jobStatus(ids[1]) != "complete" || polls.Load() < before+2 {
				if time.Now().After(deadline) {
					t.Fatalf("other archive starved: job=%s polls=%d (before %d)", s.jobStatus(ids[1]), polls.Load(), before)
				}
				time.Sleep(10 * time.Millisecond)
			}
			if s.jobStatus(ids[0]) != "queued" || audio.Load() != 1 {
				t.Fatal("active archive work overlapped")
			}
			// Gate the next unrelated poll after the queued job and prior
			// poll progressed. Both transports are now blocked outside the
			// catalogue, so the HTTP assertion tests archive exclusion rather
			// than racing the ordinary immediate catalogue admission policy.
			holdPoll.Store(true)
			select {
			case <-pollHeld:
			case <-time.After(30 * time.Second):
				t.Fatal("unrelated scheduled poll did not continue")
			}
			// Same-archive control must not report a pause that could not be
			// committed under its exclusive publication lock.
			g := testGate(t, app)
			session := sessionFor(t, g)
			h := g.middleware(app.routes())
			w := request(h, postRequest("/podcasts/"+publicID(a)+"/pause", session, pauseForm(ma, nil)))
			if w.Code != 409 || !strings.Contains(w.Body.String(), "settings not changed; retry") {
				t.Fatalf("busy pause response: %d %s", w.Code, w.Body.String())
			}
			unchanged, e := loadCatalogueMeta(context.WithValue(ctx, schedulerCatalogueContext{}, true), r.catalogue, a)
			catMust(t, e)
			if unchanged.Paused || unchanged.Generation != ma.Generation {
				t.Fatal("busy pause changed durable state")
			}
			releasePoll()
			if !interrupted {
				unblock()
				deadline = time.Now().Add(30 * time.Second)
				for {
					n, err := nativeTestArchived(context.WithValue(ctx, catalogueQueuedContext{}, true), r)
					if err == nil && n == 1 && s.jobStatus(ids[0]) == "complete" {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("publication/queued refresh incomplete: %d %v %s", n, err, s.jobStatus(ids[0]))
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			join()
			if interrupted {
				n, e := nativeTestArchived(context.Background(), r)
				catMust(t, e)
				if n != 0 {
					t.Fatal("cancelled response published")
				}
				catMust(t, r.Close())
				reopened, e := acquireArchiveRoots(context.Background(), config, media, false)
				catMust(t, e)
				defer reopened.Close()
				catMust(t, recoverAcquisitions(context.Background(), reopened))
				block.Store(false)
				restart := context.Background()
				client.ctx = restart
				resumed := newScheduler(restart, &App{Roots: reopened, DataDir: media, Client: client, Heartbeat: NewPollHeartbeat()})
				resumed.pollArchive()
				n, e = nativeTestArchived(restart, reopened)
				catMust(t, e)
				if n != 1 {
					t.Fatalf("restart did not complete eligible original: %d", n)
				}
				r = reopened
			}
			m, e := loadCatalogueMeta(context.Background(), r.catalogue, a)
			catMust(t, e)
			changed, e := setCataloguePauseExpected(context.Background(), r, a, true, &bulkTarget{a, m.Generation, m.SourceGeneration}, true)
			catMust(t, e)
			if !changed {
				t.Fatal("pause retry not committed")
			}
		})
	}
}
