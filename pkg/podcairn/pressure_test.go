package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Use actual accepted publisher snapshots and retained artwork, rather than
// the obsolete filesystem index. Large descriptions put real pressure on
// catalogue evidence and page rendering while a checked feed request is live.
func TestCombinedNativePressure(t *testing.T) {
	r, _, media := syntheticArchive(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var feed strings.Builder
	feed.WriteString(`<rss><channel><title>Synthetic archive</title><image><url>https://example.com/art.png</url></image>`)
	for i := range 240 {
		fmt.Fprintf(&feed, `<item><guid>row-%d</guid><title>Recording %d</title><description>%s</description><enclosure url="https://example.com/audio/%d" type="audio/mpeg"/></item>`, i, i, strings.Repeat("d", 32<<10), i)
	}
	feed.WriteString(`</channel></rss>`)
	var picture bytes.Buffer
	catMust(t, png.Encode(&picture, image.NewGray(image.Rect(0, 0, 4000, 4000))))
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/art.png" {
			return syntheticResponse(req, picture.Bytes(), "image/png"), nil
		}
		return syntheticResponse(req, []byte(feed.String()), "application/rss+xml"), nil
	})
	pollID, e := createCatalogueSubscription(ctx, r, client, "https://example.com/feed")
	catMust(t, e)
	viewID, e := createCatalogueSubscription(ctx, r, client, "https://example.com/view")
	catMust(t, e)
	done, e := acquireCatalogueCover(ctx, r, client, viewID, newPassBudget(media))
	catMust(t, e)
	if !done {
		t.Fatal("cover not acquired")
	}
	folder, e := catalogueFolder(ctx, r.catalogue, viewID)
	catMust(t, e)
	coverPath := filepath.Join(media, folder, coverFilename)
	cover, e := os.ReadFile(coverPath)
	catMust(t, e)
	catMust(t, editCatalogueMeta(ctx, r, viewID, func(m *PodcastMeta) bool { m.Paused = true; return true }))
	snapshot := func() string {
		t.Helper()
		var state strings.Builder
		catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
			rows, e := c.QueryContext(ctx, `SELECT podcast_id,episode_id,ordinal,phase,coalesce(title,''),coalesce(description,'') FROM episodes ORDER BY podcast_id,ordinal`)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var id, ep, phase, title, description string
				var ordinal int
				if e = rows.Scan(&id, &ep, &ordinal, &phase, &title, &description); e != nil {
					return e
				}
				fmt.Fprintf(&state, "%s %s %d %s %s %s\n", id, ep, ordinal, phase, title, catalogueDigest([]byte(description)))
			}
			return rows.Err()
		}))
		return state.String()
	}
	before := snapshot()
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/feed" {
			t.Error("unexpected synthetic fetch")
			http.NotFound(w, req)
			return
		}
		close(entered)
		select {
		case <-release:
		case <-req.Context().Done():
			return
		}
		_, _ = io.WriteString(w, feed.String())
	}))
	defer srv.Close()
	defer unblock()
	checked := fixtureCheckedClient(ctx, srv)
	// The feed answers only after every page below, so its limit must be as patient.
	answer := &checked.http.Transport.(*http.Transport).ResponseHeaderTimeout
	*answer = patience(*answer)
	app := &App{Roots: r, DataDir: anchorDir(r.media), Client: checked, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat(), coverSlots: make(chan struct{}, 2)}
	app.scheduler = newScheduler(ctx, app)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	if w := request(h, protectedRequest("GET", "/healthz", nil)); w.Code != 200 {
		t.Fatal("auth warmup failed")
	}
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		p := app.scheduler.startPoll()
		if p != nil {
			for !app.scheduler.stepPoll(p) {
			}
		}
	}()
	defer func() { unblock(); cancel(); <-pollDone }()
	select {
	case <-entered:
	case <-time.After(patience(5 * time.Second)):
		t.Fatal("poll not active")
	}
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Go(func() {
			req := protectedRequest("GET", "/healthz", nil)
			req.SetBasicAuth("test", fmt.Sprintf("synthetic-wrong-password-%d", i))
			req.Header.Set("X-Forwarded-For", fmt.Sprintf("192.0.2.%d", 10+i))
			if w := request(h, req); w.Code != 401 {
				t.Errorf("rejected auth status %d", w.Code)
			}
		})
	}
	deadline := time.Now().Add(patience(2 * time.Second))
	for len(g.hashSlots) != 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(g.hashSlots) != 2 {
		t.Fatal("both hash slots were not occupied")
	}
	wg.Go(func() {
		deadline := time.Now().Add(patience(5 * time.Second))
		for {
			w := request(h, protectedRequest("GET", "/podcasts/"+publicID(viewID), nil))
			if w.Code == 200 && strings.Contains(w.Body.String(), "Recording") {
				return
			}
			// Catalogue admission can refuse a contended read; never accept
			// a partial success or an indefinite retry as qualification.
			if w.Code != 503 || time.Now().After(deadline) {
				t.Errorf("real catalogue view failed: %d", w.Code)
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
	wg.Go(func() {
		deadline := time.Now().Add(patience(5 * time.Second))
		for {
			w := request(h, protectedRequest("GET", "/podcasts/"+publicID(viewID)+"/cover.jpg", nil))
			if w.Code == 200 && w.Header().Get("Content-Type") == "image/jpeg" {
				return
			}
			if w.Code != 503 && (w.Code != 200 || w.Header().Get("Content-Type") != "image/svg+xml") || time.Now().After(deadline) {
				t.Errorf("owned cover decode failed: %d", w.Code)
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
	wg.Wait()
	unblock()
	select {
	case <-pollDone:
	case <-time.After(patience(15 * time.Second)):
		t.Fatal("poll failed to finish")
	}
	if _, ok := app.Heartbeat.LastPolled(pollID); !ok || app.Heartbeat.Failed(pollID) {
		t.Fatal("poll failed under pressure")
	}
	if snapshot() != before {
		t.Fatal("quiet pressure altered episode identity or metadata")
	}
	repairBytes(t, coverPath, cover)
	catalogueCount(t, r.catalogue, "episodes", 480)
}

func importRequest(t *testing.T, session testSession, locators ...string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("csrf", session.token); err != nil {
		t.Fatal(err)
	}
	f, err := writer.CreateFormFile("opml", "synthetic.opml")
	if err != nil {
		t.Fatal(err)
	}
	var xml strings.Builder
	xml.WriteString(`<opml version="2.0"><body>`)
	for _, locator := range locators {
		fmt.Fprintf(&xml, `<outline type="rss" xmlUrl="%s"/>`, locator)
	}
	xml.WriteString(`</body></opml>`)
	if _, err := io.WriteString(f, xml.String()); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	req := protectedRequest("POST", "/opml/import", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.AddCookie(session.cookie)
	return req
}

func TestConcurrentAddImportPauseDuringPoll(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	initial := []byte(`<rss><channel><title>Archive</title><item><guid>first</guid><title>Recording</title><enclosure url="https://example.com/media" type="audio/mpeg"/></item></channel></rss>`)
	id, err := createCatalogueSubscription(t.Context(), r, fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, initial, "application/rss+xml"), nil
	}), "https://example.com/feed")
	catMust(t, err)
	before, err := loadCatalogueMeta(t.Context(), r.catalogue, id)
	catMust(t, err)
	app := &App{Roots: r, DataDir: anchorDir(r.media), Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat(), coverSlots: make(chan struct{}, 2)}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered, cancelled := make(chan struct{}), make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed":
			close(entered)
			<-r.Context().Done()
			close(cancelled)
		case "/alpha":
			_, _ = io.WriteString(w, `<rss><channel><title>First Archive</title></channel></rss>`)
		case "/beta":
			_, _ = io.WriteString(w, `<rss><channel><title>Second Archive</title></channel></rss>`)
		default:
			t.Error("unexpected fixture path")
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	app.Client = fixtureCheckedClient(ctx, srv)
	app.scheduler = newScheduler(ctx, app)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	session := sessionFor(t, g)
	if w := request(h, protectedRequest("GET", "/healthz", nil)); w.Code != 200 {
		t.Fatal("auth warmup failed")
	}
	done := make(chan struct{})
	go func() { defer close(done); app.scheduler.run(time.Hour) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(patience(5 * time.Second)):
			t.Error("scheduler did not join")
		}
	}()
	select {
	case <-entered:
	case <-time.After(patience(3 * time.Second)):
		t.Fatal("poll not active")
	}
	// Both queued operations overlap a live blocked refresh; the same source
	// must coalesce, and the pause cancels that refresh without waiting on it.
	add := postRequest("/podcasts", session, url.Values{"url": {"https://example.com/alpha"}})
	imp := importRequest(t, session, "https://example.com/alpha", "https://example.com/beta")
	var wg sync.WaitGroup
	for _, req := range []*http.Request{add, imp} {
		wg.Go(func() {
			if w := request(h, req); w.Code != 202 {
				t.Errorf("queue admission %d", w.Code)
			}
		})
	}
	wg.Wait()
	app.scheduler.mu.Lock()
	queued := len(app.scheduler.queue)
	app.scheduler.mu.Unlock()
	if queued != 2 {
		t.Fatalf("overlapping jobs not coalesced: %d", queued)
	}
	start := time.Now()
	if w := request(h, postRequest("/podcasts/"+publicID(id)+"/pause", session, currentPauseForm(t, app.Roots.catalogue, id, nil))); w.Code != 303 || time.Since(start) > patience(2*time.Second) {
		t.Fatalf("pause not prompt: %d", w.Code)
	}
	select {
	case <-cancelled:
	case <-time.After(patience(3 * time.Second)):
		t.Fatal("active poll not cancelled")
	}
	deadline := time.Now().Add(patience(5 * time.Second))
	for {
		app.scheduler.mu.Lock()
		count := len(app.scheduler.keys)
		app.scheduler.mu.Unlock()
		if count == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("queued jobs not joined")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Completed job status precedes the coordinator's remaining local
	// maintenance turns. Join before checking the final durable snapshot.
	cancel()
	select {
	case <-done:
	case <-time.After(patience(5 * time.Second)):
		t.Fatal("scheduler did not join")
	}
	ctx = t.Context()
	ids, err := catalogueIDs(ctx, r.catalogue)
	catMust(t, err)
	if len(ids) != 3 {
		t.Fatal("duplicate or missing archives", len(ids))
	}
	locators := map[string]int{}
	for _, current := range ids {
		m, e := loadCatalogueMeta(ctx, r.catalogue, current)
		catMust(t, e)
		locators[m.FeedURL]++
		if m.Invalid {
			t.Fatal("new archive incomplete")
		}
	}
	if locators["https://example.com/alpha"] != 1 || locators["https://example.com/beta"] != 1 {
		t.Fatal("duplicate subscription")
	}
	m, err := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, err)
	if !m.Paused || m.Generation != before.Generation+1 {
		t.Fatal("pause not persisted")
	}
	catalogueCount(t, r.catalogue, "episodes", 1)
	catalogueCount(t, r.catalogue, "intents", 0)
	catalogueCount(t, r.catalogue, "path_claims", 0)
	if _, ok := app.Heartbeat.LastPolled(id); ok {
		t.Fatal("cancelled poll marked successful")
	}
}

// Run the actual scheduler in a separate test process with a checked TLS
// fixture and a real SIGTERM. The production server uses the same signal
// context and joins this scheduler; the fixture does not run its listener.
func TestSchedulerSIGTERMDuringMedia(t *testing.T) {
	if root := os.Getenv("PODCAIRN_TEST_SIGNAL_ROOT"); root != "" {
		r, err := acquireArchiveRoots(t.Context(), filepath.Join(root, "config"), filepath.Join(root, "media"), false)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/feed":
				_, _ = io.WriteString(w, `<rss><channel><title>Archive</title><item><guid>synthetic-identity</guid><title>Recording</title><enclosure url="https://example.com/media" type="audio/mpeg"/></item></channel></rss>`)
			case "/media":
				w.Header().Set("Content-Type", "audio/mpeg")
				w.WriteHeader(200)
				w.(http.Flusher).Flush()
				if err := os.WriteFile(filepath.Join(root, "media-entered"), []byte("ready"), 0600); err != nil {
					t.Error(err)
					return
				}
				<-r.Context().Done()
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		app := &App{Roots: r, DataDir: anchorDir(r.media), Client: fixtureCheckedClient(ctx, srv), Heartbeat: NewPollHeartbeat()}
		app.scheduler = newScheduler(ctx, app)
		app.scheduler.run(time.Hour)
		if ctx.Err() == nil {
			t.Fatal("scheduler exited without signal")
		}
		return
	}
	r, config, media := syntheticArchive(t)
	root := filepath.Dir(config)
	id, err := createCatalogueSubscription(t.Context(), r, fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, []byte(`<rss><channel><title>Archive</title></channel></rss>`), "application/rss+xml"), nil
	}), "https://example.com/feed")
	catMust(t, err)
	folder, err := catalogueFolder(t.Context(), r.catalogue, id)
	catMust(t, err)
	catMust(t, r.Close())
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestSchedulerSIGTERMDuringMedia$", "-test.v")
	cmd.Env = append(os.Environ(), "PODCAIRN_TEST_SIGNAL_ROOT="+root)
	var logs bytes.Buffer
	cmd.Stdout = &logs
	cmd.Stderr = &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	waited := false
	defer func() {
		if !waited {
			_ = cmd.Process.Kill()
			<-done
		}
	}()
	// Child startup is slow under -race on small runners; this only bounds
	// a stuck child, not the shutdown behaviour under test.
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(root, "media-entered")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("media transfer not entered")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		waited = true
		if err != nil {
			t.Fatal("child did not exit normally", err, logs.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("scheduler failed to join after SIGTERM")
	}
	r, err = acquireArchiveRoots(t.Context(), config, media, false)
	catMust(t, err)
	defer r.Close()
	// Shutdown must release both root locks. No interrupted file may have
	// become an archived episode; normal restart reconciliation is safe.
	catMust(t, recoverAcquisitions(t.Context(), r))
	catalogueCount(t, r.catalogue, "episodes", 1)
	n, err := nativeTestArchived(t.Context(), r)
	catMust(t, err)
	if n != 0 {
		t.Fatal("interrupted media was claimed")
	}
	catalogueCount(t, r.catalogue, "path_claims", 0)
	catalogueCount(t, r.catalogue, "intents", 0)
	catalogueCount(t, r.catalogue, "protected_originals", 0)
	entries, err := os.ReadDir(filepath.Join(media, folder))
	catMust(t, err)
	if len(entries) != 0 {
		t.Fatal("interrupted final exists")
	}
}
