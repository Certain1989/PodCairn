package podcairn

import (
	"bytes"
	"context"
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

func seedNearCapArchive(t *testing.T, root, slug string, paused bool) []byte {
	t.Helper()
	dir := PodcastDir(root, slug)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := SaveMeta(dir, &PodcastMeta{FeedURL: "https://example.com/feed", Title: "Archive", Author: "Author", Paused: paused}); err != nil {
		t.Fatal(err)
	}
	idx := &EpisodeIndex{}
	for i := range 240 {
		idx.Episodes = append(idx.Episodes, EpisodeEntry{GUID: fmt.Sprintf("row-%d", i), Title: "Recording", Description: strings.Repeat("d", 32<<10)})
	}
	data, err := encodeLegacyIndex(idx)
	if err != nil || len(data) < maxLegacyJSON*9/10 {
		t.Fatal("near-limit fixture invalid", err)
	}
	if err := SaveIndex(dir, idx); err != nil {
		t.Fatal(err)
	}
	return data
}

// This exercises real decoding/rendering, polling, large image decoding and
// both expensive password slots in one process, not just a blocked page gate.
func TestCombinedLegacyPressure(t *testing.T) {
	app, root := testApp(t)
	pollBytes := seedNearCapArchive(t, root, "poll", false)
	viewBytes := seedNearCapArchive(t, root, "view", true)
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewGray(image.Rect(0, 0, 4000, 4000))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(PodcastDir(root, "view"), coverFilename), picture.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/feed" {
			t.Error("unexpected synthetic fetch")
			http.NotFound(w, r)
			return
		}
		close(entered)
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, `<rss xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel><title>Archive</title><itunes:author>Author</itunes:author></channel></rss>`)
	}))
	defer srv.Close()
	defer unblock()
	app.Client = fixtureCheckedClient(ctx, srv)
	app.scheduler = newScheduler(ctx, app)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	if w := request(h, protectedRequest("GET", "/healthz", nil)); w.Code != 200 {
		t.Fatal("auth warmup failed")
	}
	pollDone := make(chan struct{})
	go func() { defer close(pollDone); app.scheduler.poll() }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("poll not active")
	}
	// Distinct rejected credentials cannot hit the positive digest cache.
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Go(func() {
			r := protectedRequest("GET", "/healthz", nil)
			r.SetBasicAuth("test", fmt.Sprintf("synthetic-wrong-password-%d", i))
			r.Header.Set("X-Forwarded-For", fmt.Sprintf("192.0.2.%d", 10+i))
			if w := request(h, r); w.Code != 401 {
				t.Errorf("rejected auth status %d", w.Code)
			}
		})
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(g.hashSlots) != 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(g.hashSlots) != 2 {
		t.Fatal("both hash slots were not occupied")
	}
	wg.Go(func() {
		w := request(h, protectedRequest("GET", "/podcasts/"+publicID("view"), nil))
		if w.Code != 200 || !strings.Contains(w.Body.String(), "Recording") {
			t.Errorf("real index view failed: %d", w.Code)
		}
	})
	wg.Go(func() {
		w := request(h, protectedRequest("GET", "/podcasts/"+publicID("view")+"/cover.jpg", nil))
		if w.Code != 200 || w.Header().Get("Content-Type") != "image/jpeg" {
			t.Errorf("large cover decode failed: %d", w.Code)
		}
	})
	unblock()
	wg.Wait()
	select {
	case <-pollDone:
	case <-time.After(10 * time.Second):
		t.Fatal("poll failed to finish")
	}
	if app.Heartbeat.Failed("poll") {
		t.Fatal("poll failed under pressure")
	}
	for slug, expected := range map[string][]byte{"poll": pollBytes, "view": viewBytes} {
		actual, err := os.ReadFile(filepath.Join(PodcastDir(root, slug), indexFilename))
		if err != nil || !bytes.Equal(expected, actual) {
			t.Fatal("quiet pressure altered archive", slug, err)
		}
	}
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
	app, root := testApp(t)
	seedPodcast(t, root, "test")
	dir := PodcastDir(root, "test")
	m, err := LoadMeta(dir)
	if err != nil {
		t.Fatal(err)
	}
	m.FeedURL = "https://example.com/feed"
	if err := SaveMeta(dir, m); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(dir, indexFilename))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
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
		case <-time.After(5 * time.Second):
			t.Error("scheduler did not join")
		}
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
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
	if w := request(h, postRequest("/podcasts/"+publicID("test")+"/pause", session, nil)); w.Code != 303 || time.Since(start) > 2*time.Second {
		t.Fatalf("pause not prompt: %d", w.Code)
	}
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("active poll not cancelled")
	}
	deadline := time.Now().Add(5 * time.Second)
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
	list, err := ListPodcasts(root)
	if err != nil || len(list) != 3 {
		t.Fatal("duplicate or missing archives", err, len(list))
	}
	locators := map[string]int{}
	for _, p := range list {
		locators[p.FeedURL]++
		if p.Invalid {
			t.Fatal("new archive incomplete")
		}
	}
	if locators["https://example.com/alpha"] != 1 || locators["https://example.com/beta"] != 1 {
		t.Fatal("duplicate subscription")
	}
	m, err = LoadMeta(dir)
	if err != nil || !m.Paused || m.Generation != 1 {
		t.Fatal("pause not persisted", err)
	}
	actual, err := os.ReadFile(filepath.Join(dir, indexFilename))
	if err != nil || !bytes.Equal(before, actual) {
		t.Fatal("cancelled poll changed index", err)
	}
}

// Run the actual scheduler in a separate test process with a checked TLS
// fixture and a real SIGTERM. The production server uses the same signal
// context and joins this scheduler; the fixture does not run its listener.
func TestSchedulerSIGTERMDuringMedia(t *testing.T) {
	if root := os.Getenv("PODCAIRN_TEST_SIGNAL_ROOT"); root != "" {
		binding := os.Getenv("PODCAIRN_TEST_SIGNAL_BINDING")
		r, err := acquireLegacyRoot(root, false, binding)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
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
		app := &App{DataDir: r.anchor(), Client: fixtureCheckedClient(ctx, srv), Heartbeat: NewPollHeartbeat(), DownloadWorkers: 2}
		app.scheduler = newScheduler(ctx, app)
		app.scheduler.run(time.Hour)
		if ctx.Err() == nil {
			t.Fatal("scheduler exited without signal")
		}
		return
	}
	_, root := testApp(t)
	dir := PodcastDir(root, "test")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := SaveMeta(dir, &PodcastMeta{FeedURL: "https://example.com/feed", Title: "Archive"}); err != nil {
		t.Fatal(err)
	}
	if err := SaveIndex(dir, &EpisodeIndex{}); err != nil {
		t.Fatal(err)
	}
	binding, err := provisionLegacyRoot(root, false)
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestSchedulerSIGTERMDuringMedia$", "-test.v")
	cmd.Env = append(os.Environ(), "PODCAIRN_TEST_SIGNAL_ROOT="+root, "PODCAIRN_TEST_SIGNAL_BINDING="+binding)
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
	deadline := time.Now().Add(8 * time.Second)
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
	r, err := acquireLegacyRoot(root, false, binding)
	if err != nil {
		t.Fatal("writer not released", err)
	}
	defer r.Close()
	idx, err := LoadIndex(PodcastDir(r.anchor(), "test"))
	if err != nil || len(idx.Episodes) != 1 || idx.Episodes[0].Filename != "" || idx.Episodes[0].ReservedFilename != "" {
		t.Fatal("interrupted media was claimed", err)
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.mp3"))
	if err != nil || len(files) != 0 {
		t.Fatal("interrupted final exists", err)
	}
}
