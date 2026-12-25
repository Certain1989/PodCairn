package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func syntheticResponse(req *http.Request, body []byte, contentType string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Request: req, ContentLength: int64(len(body)), Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(bytes.NewReader(body))}
}

func TestNativeArtworkRequiresAcceptedSource(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	var artwork bytes.Buffer
	catMust(t, png.Encode(&artwork, image.NewRGBA(image.Rect(0, 0, 16, 16))))
	var fetched []string
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/old-feed":
			return syntheticResponse(req, nativeTestFeed(1), "application/rss+xml"), nil
		case "/new-feed", "/third-feed":
			body := bytes.ReplaceAll(nativeTestFeed(1), []byte("/art.png"), []byte(req.URL.Path+".png"))
			return syntheticResponse(req, body, "application/rss+xml"), nil
		default:
			fetched = append(fetched, req.URL.Path)
			return syntheticResponse(req, artwork.Bytes(), "image/png"), nil
		}
	})
	id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/old-feed")
	catMust(t, e)
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	catMust(t, e)
	path := filepath.Join(media, folder, coverFilename)
	rotate := func(locator string) {
		t.Helper()
		catMust(t, editCatalogueMeta(ctx, r, id, func(m *PodcastMeta) bool { m.FeedURL = locator; return true }))
	}
	rotate("https://media.invalid/new-feed")
	if _, e = nextCatalogueJob(ctx, r.catalogue, id); !errors.Is(e, sql.ErrNoRows) {
		t.Fatal("superseded episode admitted", e)
	}
	_, e = acquireCatalogueCover(ctx, r, client, id, newPassBudget(media))
	catMust(t, e)
	if len(fetched) != 0 {
		t.Fatal("unaccepted artwork contacted")
	}
	if _, e = os.Lstat(path); !os.IsNotExist(e) {
		t.Fatal("unaccepted artwork published", e)
	}
	catalogueCount(t, r.catalogue, "path_claims", 0)
	catalogueCount(t, r.catalogue, "artwork_evidence", 0)
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	done, e := acquireCatalogueCover(ctx, r, client, id, newPassBudget(media))
	catMust(t, e)
	if !done || len(fetched) != 1 || fetched[0] != "/new-feed.png" {
		t.Fatal("accepted replacement artwork not acquired")
	}
	original, e := os.ReadFile(path)
	catMust(t, e)
	catalogueCount(t, r.catalogue, "path_claims", 1)
	catalogueCount(t, r.catalogue, "artwork_evidence", 1)
	rotate("https://media.invalid/third-feed")
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	_, e = acquireCatalogueCover(ctx, r, client, id, newPassBudget(media))
	catMust(t, e)
	after, e := os.ReadFile(path)
	catMust(t, e)
	if len(fetched) != 1 || !bytes.Equal(original, after) {
		t.Fatal("archived artwork replaced")
	}
	catalogueCount(t, r.catalogue, "path_claims", 1)
	catalogueCount(t, r.catalogue, "artwork_evidence", 1)
}

func TestNativeArtworkRechecksScopeAfterResponse(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	var artwork bytes.Buffer
	catMust(t, png.Encode(&artwork, image.NewRGBA(image.Rect(0, 0, 16, 16))))
	var id string
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/feed" {
			return syntheticResponse(req, nativeTestFeed(0), "application/rss+xml"), nil
		}
		// Deliberate test seam: invalidate the accepted snapshot during I/O.
		// The production coordinator holds the podcast lock across the fetch.
		catMust(t, rotateCatalogueSource(ctx, r.catalogue, id, "https://media.invalid/replacement"))
		return syntheticResponse(req, artwork.Bytes(), "image/png"), nil
	})
	var e error
	id, e = createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed")
	catMust(t, e)
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	catMust(t, e)
	if done, e := acquireCatalogueCover(ctx, r, client, id, newPassBudget(media)); done || !errors.Is(e, errAcquisitionHeld) {
		t.Fatal("stale response accepted", done, e)
	}
	if _, e = os.Lstat(filepath.Join(media, folder, coverFilename)); !os.IsNotExist(e) {
		t.Fatal("superseded response published", e)
	}
	catalogueCount(t, r.catalogue, "path_claims", 0)
	catalogueCount(t, r.catalogue, "artwork_evidence", 0)
	entries, e := os.ReadDir(filepath.Join(media, archivePrivate, archiveStaging))
	catMust(t, e)
	if len(entries) != 0 {
		t.Fatal("owned stage not cleaned")
	}
}

// A poll request remains in flight until the test releases it. Ticks become
// overdue on every turn. Verify queue progress, continuation of an approved
// deletion, media acquisition and forward feed cursor while the queue remains
// nonempty. No production timing constants are shortened.
func TestNativeSchedulerServicesOverduePollsAndQueuedWork(t *testing.T) {
	r, _, _, retiring, generation := deletionFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	catMust(t, beginDeletion(ctx, r, retiring, generation, 2))
	unlock, ok := tryLockPodcast(retiring)
	if !ok {
		t.Fatal("cannot hold initial deletion pass")
	}
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	seed := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, nativeTestFeed(3), "application/rss+xml"), nil
	})
	var ids []string
	for i := range 8 {
		id, e := createCatalogueSubscription(ctx, r, seed, fmt.Sprintf("https://media.invalid/feed-%d", i))
		catMust(t, e)
		ids = append(ids, id)
	}
	var count atomic.Int32
	var reject atomic.Bool
	base := nativeTestClient(t, ctx, &count, &reject)
	entered := make(chan string)
	permit := make(chan struct{})
	client := &checkedClient{ctx: ctx, http: &http.Client{Transport: acquisitionTransport(func(req *http.Request) (*http.Response, error) {
		if !strings.HasPrefix(req.URL.Path, "/feed-") {
			return base.http.Transport.RoundTrip(req)
		}
		select {
		case entered <- req.URL.Path:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
		select {
		case <-permit:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
		return syntheticResponse(req, nativeTestFeed(3), "application/rss+xml"), nil
	})}}
	app := &App{Roots: r, DataDir: anchorDir(r.media), Client: client, Heartbeat: NewPollHeartbeat()}
	s := newScheduler(ctx, app)
	// All seeded feeds already have accepted snapshots and eligible media.
	for _, id := range ids {
		s.mediaReady[id] = true
	}
	s.mediaDue = true
	app.scheduler = s
	stopped := make(chan struct{})
	go func() { defer close(stopped); s.runNative(10*time.Millisecond, 10*time.Millisecond) }()
	defer func() {
		cancel()
		select {
		case <-stopped:
			if app.activity.schedulerStatus(time.Now(), nil).State != "stopped" {
				t.Error("coordinator stop not observed")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("scheduler did not stop")
		}
	}()
	// This is an ordering/fairness test, not a ten-second polling SLA.
	// Each released feed is followed by real catalogue commits, verification,
	// media proof and possibly deletion; race-instrumented I/O can take
	// longer than ten seconds even while those turns make progress. Keep a
	// finite per-transition watchdog and require the same queue, cursor,
	// deletion and media invariants at every subsequent request.
	const turnWatchdog = 30 * time.Second
	waitFeed := func(turn int) string {
		t.Helper()
		started := time.Now()
		timer := time.NewTimer(turnWatchdog)
		defer timer.Stop()
		select {
		case path := <-entered:
			t.Logf("poll turn %d entered %s after %s", turn, path, time.Since(started))
			return path
		case <-stopped:
			t.Fatalf("scheduler stopped before poll turn %d", turn)
		case <-timer.C:
			probeCtx, stop := context.WithTimeout(ctx, time.Second)
			n, err := nativeTestArchived(probeCtx, r)
			stop()
			t.Fatalf("poll turn %d did not advance in %s (archived=%d, catalogue error=%v, queued=%t)", turn, turnWatchdog, n, err, s.hasQueued())
		}
		return ""
	}
	seen := map[string]bool{waitFeed(0): true}
	// Actual blocked transport, observed at current and simulated future
	// times: no test sleep of the production stall threshold is necessary.
	if app.activity.schedulerStatus(time.Now(), nil).State != "busy" || app.activity.schedulerStatus(time.Now().Add(2*schedulerBusyWindow), nil).State != "stalled" {
		t.Fatal("blocked coordinator progress not distinguished")
	}
	// The startup deletion pass was deliberately busy. Only continuation
	// scheduling can finish it after the first feed is released.
	unlock()
	unlock = nil
	// Seed one archive-wide and three episode-specific verification jobs per
	// subscription. All refer to actual accepted episodes. Under race
	// instrumentation a locally busy poll can yield more than one queue
	// turn; keep enough distinct work to maintain the sustained fixture.
	var jobs []schedulerJob
	for _, id := range ids {
		jobs = append(jobs, schedulerJob{kind: "verify", podcastID: id})
	}
	catMust(t, r.catalogue.read(context.WithValue(ctx, catalogueQueuedContext{}, true), func(q *sql.Conn) error {
		rows, e := q.QueryContext(ctx, `SELECT podcast_id,episode_id FROM episodes WHERE phase='pending' ORDER BY podcast_id,ordinal`)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var id, episode string
			if e = rows.Scan(&id, &episode); e != nil {
				return e
			}
			jobs = append(jobs, schedulerJob{kind: "verify", podcastID: id, episode: episode})
		}
		return rows.Err()
	}))
	jobIDs, e := s.enqueue(jobs)
	catMust(t, e)
	for i := range 5 {
		time.Sleep(30 * time.Millisecond) // multiple real ticks while feed is held
		select {
		case permit <- struct{}{}:
		case <-time.After(10 * time.Second):
			t.Fatal("feed did not release")
		}
		path := waitFeed(i + 1)
		if seen[path] {
			t.Fatal("poll pass restarted instead of preserving cursor")
		}
		seen[path] = true
		// A job for the active media archive may be deferred, but another
		// queued job must have completed on each released coordinator turn.
		complete := 0
		for _, jobID := range jobIDs {
			if s.jobStatus(jobID) == "complete" {
				complete++
			}
		}
		// The poll pass may have queued the check of a podcast that was
		// receiving media before these jobs. That one coordinator turn has
		// two feed requests and no verification.
		checks := 0
		s.mu.Lock()
		for jobID, info := range s.navigation {
			if info.kind == "Feed refresh" && s.status[jobID] != "queued" {
				checks++
			}
		}
		s.mu.Unlock()
		turns := i + 1 - checks
		if checks > 1 || complete < turns-checks {
			t.Fatalf("queued verification starved: %d completed after %d turns with %d queued feed checks", complete, turns, checks)
		}
		if !s.hasQueued() {
			t.Fatal("sustained queue fixture exhausted")
		}
		// Unlike the old serial path, the next feed request may start before
		// publication completes. Require publication while that request is
		// still gated, without allowing it to consume another coordinator turn.
		deadline := time.Now().Add(turnWatchdog)
		for {
			n, err := nativeTestArchived(context.WithValue(ctx, catalogueQueuedContext{}, true), r)
			s.mu.Lock()
			// Only the next gated feed should remain active; publication
			// alone precedes the final intent cleanup and worker completion.
			joined := len(s.active) == 1
			s.mu.Unlock()
			if err == nil && n >= turns && joined {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("media continuation starved: %d episodes after %d turns (%v)", n, turns, err)
			}
			time.Sleep(10 * time.Millisecond)
		}
		catalogueCount(t, r.catalogue, "deletion_intents", 0)
	}
}

func TestNativePollPassKeepsBudgetAndActualCursor(t *testing.T) {
	for _, feeds := range []int{2, 25, 30} {
		t.Run(fmt.Sprint(feeds), func(t *testing.T) { testPollPassKeepsBudgetAndActualCursor(t, feeds) })
	}
}

func testPollPassKeepsBudgetAndActualCursor(t *testing.T, feeds int) {
	t.Helper()
	r, _, _ := syntheticArchive(t)
	ctx := t.Context()
	var fetched []string
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		fetched = append(fetched, req.URL.String())
		return syntheticResponse(req, nativeTestFeed(0), "application/rss+xml"), nil
	})
	for i := range feeds + 3 {
		_, e := createCatalogueSubscription(ctx, r, client, fmt.Sprintf("https://media.invalid/feed-%d", i))
		catMust(t, e)
	}
	ids, e := catalogueIDs(ctx, r.catalogue)
	catMust(t, e)
	catMust(t, editCatalogueMeta(ctx, r, ids[0], func(m *PodcastMeta) bool { m.Paused = true; return true }))
	fetched = nil
	budgets := defaultResourceBudgets()
	budgets.PollFeeds, budgets.PassMiB = feeds, 8192
	_, e = budgets.checked()
	catMust(t, e)
	s := newScheduler(ctx, &App{Roots: r, DataDir: anchorDir(r.media), Client: client, Heartbeat: NewPollHeartbeat(), budgets: budgets})
	p := s.startPoll()
	budget := p.budget
	// The paused entry has a bounded local reconciliation turn, but may
	// consume neither an upstream request nor the active-feed budget.
	if done := s.stepPoll(p); done || len(fetched) != 0 || p.budget != budget || budget.attempts != 0 || s.nativePollAfter != ids[0] {
		t.Fatal("paused entry consumed the feed budget or skipped its cursor")
	}
	for i := 1; i <= feeds; i++ {
		done := s.stepPoll(p)
		if len(fetched) != i || p.budget != budget || budget.attempts != i || done != (i == feeds) {
			t.Fatal("poll slice lost budget, work limit or cursor")
		}
	}
	if s.nativePollAfter != ids[feeds] {
		t.Fatal("cursor skipped or repeated entries")
	}
	m, e := loadCatalogueMeta(ctx, r.catalogue, ids[feeds+1])
	catMust(t, e)
	next := s.startPoll()
	s.stepPoll(next)
	if len(fetched) != feeds+1 || fetched[feeds] != m.FeedURL {
		t.Fatal("next poll did not resume at first unvisited entry")
	}
}

func TestPausedAndRetiredNamespaceRecovery(t *testing.T) {
	for _, retired := range []bool{false, true} {
		t.Run(fmt.Sprint("retired=", retired), func(t *testing.T) {
			ctx := t.Context()
			r, _, media := syntheticArchive(t)
			raw := nativeIngestFixture(t, r, media, 1)
			job, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), job))
			catMust(t, editCatalogueMeta(ctx, r, testPodcastID, func(m *PodcastMeta) bool {
				m.Paused, m.Retired = true, retired
				return true
			}))
			g := newRSSNativeTLS(t, r)
			g.action(t, "/settings/distribution", "enable", "", 303)
			path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
			g.action(t, path, "enable", "", 303)
			cred := g.action(t, path, "create", "", 200)
			g.feed(t, testPodcastID, cred, 1)
			var requests int
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				requests++
				return nil, errors.New("unexpected upstream request")
			})
			s := newScheduler(ctx, &App{Roots: r, Client: client, Heartbeat: NewPollHeartbeat()})
			alias := filepath.Join(media, "EXAMPLE")
			catMust(t, os.Mkdir(alias, 0750))
			s.pollArchive()
			code, _, _ := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
			if code != 401 {
				t.Fatalf("ambiguous namespace admitted: %d", code)
			}
			catMust(t, os.Remove(alias))
			s.pollArchive()
			g.feed(t, testPodcastID, cred, 1)
			m, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			if !m.Paused || m.Retired != retired || m.Invalid || requests != 0 {
				t.Fatal("local reconciliation changed scheduling or did not recover")
			}
		})
	}
}

// Real archive files and a real native poll cycle. A single deletion worker
// must complete every bounded pass while unrelated feeds continue progressing.
func TestNativeLargeDeletionKeepsPolling(t *testing.T) {
	const count = 1001
	r, media := rssScaleArchive(t, count, 0)
	ctx, cancel := context.WithTimeout(t.Context(), patience(90*time.Second))
	defer cancel()
	catMust(t, editCatalogueMeta(ctx, r, testPodcastID, func(m *PodcastMeta) bool { return setRetirement(m, true) }))
	m, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, beginDeletion(ctx, r, testPodcastID, m.Generation, count))
	seed := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, nativeTestFeed(0), "application/rss+xml"), nil
	})
	id, e := createCatalogueSubscription(ctx, r, seed, "https://media.invalid/other-feed")
	catMust(t, e)
	var polls atomic.Int32
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/other-feed" {
			polls.Add(1)
			return syntheticResponse(req, nativeTestFeed(0), "application/rss+xml"), nil
		}
		return nil, errors.New("synthetic optional asset unavailable")
	})
	app := &App{Roots: r, DataDir: media, Client: client, Heartbeat: NewPollHeartbeat()}
	s := newScheduler(ctx, app)
	app.scheduler = s
	stopped := make(chan struct{})
	start := time.Now()
	go func() { defer close(stopped); s.runNative(25*time.Millisecond, 20*time.Millisecond) }()
	defer func() {
		cancel()
		<-stopped
	}()
	readCtx := context.WithValue(ctx, schedulerCatalogueContext{}, true)
	var sawPollDuringDeletion bool
	for {
		var pending int
		e := r.catalogue.read(readCtx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, "SELECT count(*) FROM deletion_intents WHERE podcast_id=?", testPodcastID).Scan(&pending)
		})
		if e == nil && pending == 0 {
			break
		}
		if e == nil && polls.Load() > 0 {
			sawPollDuringDeletion = true
		}
		if e != nil && !errors.Is(e, errWriterBusy) {
			catMust(t, e)
		}
		if ctx.Err() != nil {
			t.Fatal("large approved deletion did not complete", ctx.Err())
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-stopped
	if !sawPollDuringDeletion || polls.Load() == 0 {
		t.Fatal("unrelated polls did not progress during deletion")
	}
	if _, e := os.Lstat(filepath.Join(media, "Example")); !os.IsNotExist(e) {
		t.Fatal("approved archive still present", e)
	}
	catalogueCount(t, r.catalogue, "deletion_files", 0)
	catalogueCount(t, r.catalogue, "podcasts", 1)
	if _, e := loadCatalogueMeta(t.Context(), r.catalogue, id); e != nil {
		t.Fatal("unrelated archive affected", e)
	}
	t.Logf("removed all %d owned files while servicing %d unrelated feed requests in %s", count, polls.Load(), time.Since(start))
}

func TestNativeScheduledVerificationProgressDuringOverduePolls(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, _ := rssScaleArchive(t, 1, 0)
	feed := []byte(`<rss version="2.0"><channel><title>Synthetic archive</title></channel></rss>`)
	seed := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, feed, "application/rss+xml"), nil
	})
	for i := range 6 {
		_, e := createCatalogueSubscription(ctx, r, seed, fmt.Sprintf("https://media.invalid/feed-%d", i))
		catMust(t, e)
	}
	entered, permit := make(chan struct{}), make(chan struct{})
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if !strings.HasPrefix(req.URL.Path, "/feed") {
			return syntheticResponse(req, nil, "application/octet-stream"), nil
		}
		select {
		case entered <- struct{}{}:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
		select {
		case <-permit:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
		return syntheticResponse(req, feed, "application/rss+xml"), nil
	})
	app := &App{Roots: r, DataDir: anchorDir(r.media), Client: client, Heartbeat: NewPollHeartbeat()}
	s := newScheduler(ctx, app)
	app.scheduler = s
	s.verifyInterval = time.Hour
	done := make(chan struct{})
	go func() { defer close(done); s.runNative(10*time.Millisecond, 10*time.Millisecond) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("coordinator failed to stop")
		}
	}()
	waitFeed := func() {
		t.Helper()
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("poll stalled")
		}
	}
	waitFeed()
	for i := 0; i < 4; i++ {
		time.Sleep(30 * time.Millisecond)
		select {
		case permit <- struct{}{}:
		case <-time.After(10 * time.Second):
			t.Fatal("poll did not release")
		}
		waitFeed()
	}
	// The next poll remains blocked. Scheduled verification must already
	// have been admitted between actual poll turns, not after queue idle.
	deadline := time.Now().Add(5 * time.Second)
	for {
		var n int
		e := r.catalogue.read(context.WithValue(ctx, catalogueQueuedContext{}, true), func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT count(*) FROM episodes WHERE checked_at IS NOT NULL`).Scan(&n)
		})
		if e == nil && n > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("continuous due polls starved scheduled verification", e)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
