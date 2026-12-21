package podcairn

import (
	"context"
	"net/http"
	"os"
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
	t.Run("media-result-projection", func(t *testing.T) {
		for _, tc := range []struct {
			name                                               string
			disposition                                        mediaTurnDisposition
			clearReadiness, progress, priorProgress            bool
			afterOrdinal                                       uint32
			wantBlocked, wantFinished, wantReady, wantProgress bool
		}{
			{"continue", mediaContinue, false, false, false, 12, false, false, true, false},
			{"companion-progress", mediaContinue, false, true, false, 12, false, false, true, true},
			{"defer-after-progress", mediaDeferPodcast, false, true, false, 12, true, false, true, true},
			{"paused", mediaContinue, true, false, true, 12, false, false, false, true},
			{"no-eligible-audio", mediaDeferPodcast, true, false, false, 0, true, false, false, false},
			{"budget-ended", mediaFinishPass, false, false, true, 12, false, true, true, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				const id, other = "synthetic-podcast", "unrelated-podcast"
				s := &archiveScheduler{mediaReady: map[string]bool{id: true, other: true}, mediaAfter: map[string]uint32{id: 7, other: 9}}
				pass := &nativeMediaPass{
					progress: tc.priorProgress,
					blocked:  map[string]bool{}, coverDone: map[string]bool{},
					inventoried: map[string]bool{}, companionDone: map[string]bool{},
				}
				s.applyMediaResult(pass, mediaWorkResult{
					mediaWork:   mediaWork{podcastID: id, coverDone: true, inventoried: true, companionDone: true, afterOrdinal: tc.afterOrdinal},
					disposition: tc.disposition, clearReadiness: tc.clearReadiness, progress: tc.progress,
				})
				if pass.blocked[id] != tc.wantBlocked || pass.finished != tc.wantFinished || s.mediaReady[id] != tc.wantReady || pass.progress != tc.wantProgress {
					t.Fatal("turn disposition changed coordinator scheduling")
				}
				if !pass.coverDone[id] || !pass.inventoried[id] || !pass.companionDone[id] || s.mediaAfter[id] != tc.afterOrdinal {
					t.Fatal("turn continuation state lost")
				}
				if !s.mediaReady[other] || s.mediaAfter[other] != 9 || pass.blocked[other] {
					t.Fatal("turn affected unrelated archive")
				}
			})
		}
	})
	for _, interrupted := range []bool{false, true} {
		name := "complete"
		if interrupted {
			name = "cancel-and-restart"
		}
		t.Run(name, func(t *testing.T) {
			r, config, media := syntheticArchive(t)
			ctx, cancel := context.WithCancel(t.Context())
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
			ids, e := s.enqueue([]schedulerJob{{kind: "refresh", podcastID: a, generation: ma.Generation, sourceGeneration: ma.SourceGeneration}, {kind: "refresh", podcastID: b, generation: mb.Generation, sourceGeneration: mb.SourceGeneration}})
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
			// A pause during a download is saved without interrupting it, and
			// can be taken back the same way.
			g := testGate(t, app)
			session := sessionFor(t, g)
			h := g.middleware(app.routes())
			w := request(h, postRequest("/podcasts/"+publicID(a)+"/pause", session, pauseForm(ma, nil)))
			if w.Code != 303 {
				t.Fatalf("busy pause response: %d %s", w.Code, w.Body.String())
			}
			saved, e := loadCatalogueMeta(context.WithValue(ctx, schedulerCatalogueContext{}, true), r.catalogue, a)
			catMust(t, e)
			if !saved.Paused || saved.Generation != ma.Generation {
				t.Fatal("pause during a download not saved, or it invalidated the download")
			}
			if w = request(h, postRequest("/podcasts/"+publicID(a)+"/resume", session, pauseForm(ma, nil))); w.Code != 303 {
				t.Fatalf("busy resume response: %d %s", w.Code, w.Body.String())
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
				n, e := nativeTestArchived(t.Context(), r)
				catMust(t, e)
				if n != 0 {
					t.Fatal("cancelled response published")
				}
				catMust(t, r.Close())
				reopened, e := acquireArchiveRoots(t.Context(), config, media, false)
				catMust(t, e)
				defer reopened.Close()
				catMust(t, recoverAcquisitions(t.Context(), reopened))
				block.Store(false)
				restart := t.Context()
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
			m, e := loadCatalogueMeta(t.Context(), r.catalogue, a)
			catMust(t, e)
			changed, e := setCataloguePauseExpected(t.Context(), r, a, true, &bulkTarget{a, m.Generation, m.SourceGeneration}, true)
			catMust(t, e)
			if !changed {
				t.Fatal("pause retry not committed")
			}
		})
	}
}
