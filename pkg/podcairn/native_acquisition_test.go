package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type acquisitionTransport func(*http.Request) (*http.Response, error)

func (f acquisitionTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func nativeTestFeed(count int) []byte {
	var b strings.Builder
	b.WriteString(`<rss version="2.0"><channel><title>Synthetic archive</title><image><url>https://media.invalid/art.png</url></image>`)
	for i := 1; i <= count; i++ {
		fmt.Fprintf(&b, `<item><guid>synthetic-%d</guid><title>Episode %d</title><pubDate>%s</pubDate><enclosure url="https://media.invalid/audio/%d" length="1" type="audio/mpeg"/></item>`, i, i, time.Date(2026, 1, i, 0, 0, 0, 0, time.UTC).Format(time.RFC1123Z), i)
	}
	b.WriteString(`</channel></rss>`)
	return []byte(b.String())
}
func nativeTestClient(t *testing.T, ctx context.Context, count *atomic.Int32, reject *atomic.Bool) *checkedClient {
	t.Helper()
	raw, e := os.ReadFile("testdata/episode.mp3")
	catMust(t, e)
	img := image.NewRGBA(image.Rect(0, 0, 24, 24))
	img.Set(10, 10, color.RGBA{R: 200, A: 255})
	var art bytes.Buffer
	catMust(t, png.Encode(&art, img))
	return &checkedClient{ctx: ctx, http: &http.Client{Transport: acquisitionTransport(func(req *http.Request) (*http.Response, error) {
		var body []byte
		ctype := "audio/mpeg"
		status := 200
		switch req.URL.Path {
		case "/feed":
			body = nativeTestFeed(int(count.Load()))
			ctype = "application/rss+xml"
		case "/art.png":
			body = art.Bytes()
			ctype = "image/png"
		default:
			body = raw
			if reject.Load() && req.URL.Path == "/audio/1" {
				status = 503
				body = nil
			}
		}
		return &http.Response{StatusCode: status, Request: req, Header: http.Header{"Content-Type": {ctype}}, ContentLength: int64(len(body)), Body: io.NopCloser(bytes.NewReader(body))}, nil
	})}}
}
func nativeTestArchived(ctx context.Context, r *archiveRoots) (int, error) {
	var n int
	e := r.catalogue.read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT count(*) FROM episodes WHERE phase='archived'`).Scan(&n)
	})
	return n, e
}
func TestNativeAddRefreshAcquiresBacklogAndCover(t *testing.T) {
	r, _, media := syntheticArchive(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var count atomic.Int32
	count.Store(3)
	var reject atomic.Bool
	app := &App{Roots: r, DataDir: anchorDir(r.media), Client: nativeTestClient(t, ctx, &count, &reject), Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat()}
	s := newScheduler(ctx, app)
	app.scheduler = s
	done := make(chan struct{})
	go func() { defer close(done); s.run(time.Hour) }()
	stop := func() {
		t.Helper()
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("scheduler did not stop")
		}
	}
	defer stop()
	ids, e := s.enqueue([]schedulerJob{{kind: "add", locator: "https://media.invalid/feed"}})
	catMust(t, e)
	wait := func(want int) {
		t.Helper()
		// Check both predicates in one checked read. Aggressive polling of
		// separate connections competes with the native publication worker,
		// particularly with SQLite under race instrumentation.
		started := time.Now()
		waitCtx, cancelWait := context.WithTimeout(ctx, 30*time.Second)
		defer cancelWait()
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		var archived, intents int
		var readOK bool
		for waitCtx.Err() == nil {
			readOK = r.catalogue.read(waitCtx, func(c *sql.Conn) error {
				return c.QueryRowContext(waitCtx, `SELECT (SELECT count(*) FROM episodes WHERE phase='archived'),(SELECT count(*) FROM intents)`).Scan(&archived, &intents)
			}) == nil
			if readOK && archived == want && intents == 0 {
				t.Logf("backlog %d published and cleaned in %s", want, time.Since(started))
				return
			}
			select {
			case <-waitCtx.Done():
			case <-ticker.C:
			}
		}
		t.Fatalf("backlog did not reach %d: archived=%d intents=%d last read successful=%t", want, archived, intents, readOK)
	}
	wait(3)
	if s.jobStatus(ids[0]) != "complete" {
		t.Fatal("subscription job status")
	}
	// The scheduler may still hold the catalogue briefly after the job
	// completes; queue for it instead of failing on an immediate try.
	queued := context.WithValue(ctx, catalogueQueuedContext{}, true)
	podcasts, e := catalogueIDs(queued, r.catalogue)
	catMust(t, e)
	if len(podcasts) != 1 {
		t.Fatal("subscription count")
	}
	id := podcasts[0]
	folder, e := catalogueFolder(queued, r.catalogue, id)
	catMust(t, e)
	cover, e := os.ReadFile(filepath.Join(media, folder, coverFilename))
	catMust(t, e)
	im, e := jpeg.Decode(bytes.NewReader(cover))
	catMust(t, e)
	if im.Bounds().Dx() != 24 {
		t.Fatal("cover not reencoded")
	}
	// A manual refresh brings in a new episode without waiting for the hour.
	count.Store(4)
	m, e := loadCatalogueMeta(queued, r.catalogue, id)
	catMust(t, e)
	_, e = s.enqueue([]schedulerJob{{kind: "refresh", podcastID: id, generation: m.Generation, sourceGeneration: m.SourceGeneration}})
	catMust(t, e)
	wait(4)
	stop()
	storage, e := readStorageOverview(t.Context(), r, "total", "", 0)
	catMust(t, e)
	if storage.Total.Artwork != int64(len(cover)) || storage.Total.Archived != 4 {
		t.Fatalf("storage sidecar accounting: %+v", storage.Total)
	}
	catalogueCount(t, r.catalogue, "intents", 0)
	catalogueCount(t, r.catalogue, "path_claims", 5)
	if entries, e := os.ReadDir(filepath.Join(media, archivePrivate, archiveStaging)); e != nil || len(entries) != 0 {
		t.Fatalf("staging not empty: %d", len(entries))
	}
	// Verify the recorded file size and digest against actual archived bytes.
	catMust(t, r.catalogue.read(t.Context(), func(c *sql.Conn) error {
		rows, e := c.QueryContext(t.Context(), `SELECT exact_name,final_size,final_sha256 FROM path_claims p JOIN episodes e ON p.episode_id=e.episode_id`)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var name, hash string
			var size int64
			if e = rows.Scan(&name, &size, &hash); e != nil {
				return e
			}
			data, e := os.ReadFile(filepath.Join(media, folder, name))
			if e != nil {
				return e
			}
			if int64(len(data)) != size || catalogueDigest(data) != hash {
				return fmt.Errorf("archive evidence mismatch")
			}
		}
		return rows.Err()
	}))
}
func TestNativeBacklogContinuesPastTransientFailure(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	ctx := t.Context()
	var count atomic.Int32
	count.Store(3)
	var reject atomic.Bool
	reject.Store(true)
	app := &App{Roots: r, DataDir: anchorDir(r.media), Client: nativeTestClient(t, ctx, &count, &reject), Heartbeat: NewPollHeartbeat()}
	s := newScheduler(ctx, app)
	now := time.Now()
	s.retryClock = func() time.Time { return now }
	app.scheduler = s
	ids, e := s.enqueue([]schedulerJob{{kind: "add", locator: "https://media.invalid/feed"}})
	catMust(t, e)
	job, ok := s.pop()
	if !ok {
		t.Fatal("job absent")
	}
	s.runJob(job)
	if s.jobStatus(ids[0]) != "complete" {
		t.Fatal("catalogue add failed")
	}
	s.acquireReady(newPassBudget(app.DataDir))
	podcasts, e := catalogueIDs(ctx, r.catalogue)
	catMust(t, e)
	id := podcasts[0]
	n, e := nativeTestArchived(ctx, r)
	catMust(t, e)
	mediaRetry, sharedRetry, e := nativeRetryPair(ctx, r.catalogue, id, "media", now)
	catMust(t, e)
	if n != 0 || s.mediaState[id] != "http-status" || mediaRetry.failures != 1 {
		t.Fatal("transient failure not recorded")
	}
	// A 503 blocks other upstream operations until the shared deadline.
	s.acquireReady(newPassBudget(app.DataDir))
	n, e = nativeTestArchived(ctx, r)
	catMust(t, e)
	if n != 0 {
		t.Fatal("503 did not defer later episodes")
	}
	// Advance only the test clock; retain both durable retry records.
	now = sharedRetry.next.Add(time.Second)
	s.acquireReady(newPassBudget(app.DataDir))
	n, e = nativeTestArchived(ctx, r)
	catMust(t, e)
	if n != 2 {
		t.Fatalf("failed first episode blocked later episodes: %d", n)
	}
	reject.Store(false)
	now = now.Add(time.Hour + time.Second)
	s.acquireReady(newPassBudget(app.DataDir))
	n, e = nativeTestArchived(ctx, r)
	catMust(t, e)
	if n != 3 {
		t.Fatal("deferred episode not retried")
	}
}
func TestNativeAcquisitionRejectsIncompleteHTTP(t *testing.T) {
	for _, size := range []int64{2, -1, maxEpisodeBytes + 1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			ctx := t.Context()
			r, _, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
			raw, e := os.ReadFile("testdata/episode.mp3")
			catMust(t, e)
			item := sampleItem("length-negative", "Synthetic episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio")
			item.Enclosure.Length = "1"
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
			job, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			c := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Request: req, ContentLength: size, Header: http.Header{"Content-Type": {"audio/mpeg"}}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
			})
			if e = ingestCatalogueEpisode(ctx, r, c, job); e == nil {
				t.Fatal("unproven length accepted")
			}
			n, e := nativeTestArchived(ctx, r)
			catMust(t, e)
			if n != 0 {
				t.Fatal("false archived state")
			}
			catalogueCount(t, r.catalogue, "intents", 0)
		})
	}
}

func TestDownloadEpisodeNetworkError(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	nativeIngestFixture(t, r, media, 1)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("closed fixture contacted") }))
	client := fixtureCheckedClient(ctx, srv)
	srv.Close()
	if e = ingestCatalogueEpisode(ctx, r, client, j); e == nil {
		t.Fatal("network failure accepted")
	}
	n, e := nativeTestArchived(ctx, r)
	catMust(t, e)
	if n != 0 {
		t.Fatal("false archived state")
	}
	catalogueCount(t, r.catalogue, "path_claims", 0)
	catalogueCount(t, r.catalogue, "intents", 0)
	entries, e := os.ReadDir(filepath.Join(media, archivePrivate, archiveStaging))
	catMust(t, e)
	if len(entries) != 0 {
		t.Fatal("network failure retained scratch")
	}
}

func TestDownloadEpisodeSkipsExisting(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	raw := nativeIngestFixture(t, r, media, 1)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
	v, e := loadVerificationTarget(ctx, r.catalogue, j.podcast, j.id)
	catMust(t, e)
	path := filepath.Join(media, v.folder, v.name)
	repairBytes(t, path, raw)
	catMust(t, os.Remove(path))
	status, _, e := verifyCatalogueEpisode(ctx, r, j.podcast, j.id, verificationPassBytes)
	catMust(t, e)
	if status != "missing" {
		t.Fatal("claimed missing file not detected", status)
	}
	if _, e = nextCatalogueJob(ctx, r.catalogue, j.podcast); !errors.Is(e, sql.ErrNoRows) {
		t.Fatal("archived missing file silently queued for replacement", e)
	}
	repairAbsent(t, path)
	catalogueCount(t, r.catalogue, "path_claims", 1)
	catalogueCount(t, r.catalogue, "intents", 0)
}

func TestDownloadEpisodeEmptyURL(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	item := sampleItem("missing", "Missing enclosure", "Mon, 05 Jan 2026 00:00:00 GMT", "")
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
	catalogueCount(t, r.catalogue, "accepted_items", 1)
	if _, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID); !errors.Is(e, sql.ErrNoRows) {
		t.Fatal("missing enclosure queued for acquisition", e)
	}
	catalogueCount(t, r.catalogue, "path_claims", 0)
	catalogueCount(t, r.catalogue, "intents", 0)
}
