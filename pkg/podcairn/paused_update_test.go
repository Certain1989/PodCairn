package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// An archive of beta 5 is updated while its podcast is paused. Privately kept
// originals move to the podcast folder without a download and without a check
// of the feed. Resume then fetches the held episode at once, although the next
// regular check is an hour away.
func TestUpdateWhilePausedNative(t *testing.T) {
	t.Run("moved first", func(t *testing.T) { updateWhilePaused(t, 2) })
	t.Run("resumed during the move", func(t *testing.T) { updateWhilePaused(t, 0) })
}

func updateWhilePaused(t *testing.T, moved int) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, config, media := syntheticArchive(t)
	cfg := remapConfig(config, media, "shared")
	raw := nativeIngestFixture(t, r, media, 3)
	catMust(t, os.Remove(filepath.Join(media, "Example", "retained.mp3")))
	decoder := decoderExecutable
	t.Cleanup(func() { decoderExecutable = decoder })
	decoderExecutable = filepath.Join(t.TempDir(), "missing")
	for range 2 {
		j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
		catMust(t, e)
		catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
	}
	decoderExecutable = decoder
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE episodes SET phase='held',error_code='unqualified-media' WHERE phase='pending'; UPDATE podcasts SET paused=1`)
		return e
	}))
	catalogueCount(t, r.catalogue, "protected_originals", 2)
	asReleased39(t, r)
	catMust(t, r.Close())

	r, _, e := openStartupArchive(ctx, cfg, false, false)
	catMust(t, e)
	t.Cleanup(func() { _ = r.Close() })
	requests := make(chan string, 64)
	var s *archiveScheduler
	g := newRSSNativeTLSConfigured(t, r, func(_ *httptest.Server, app *App) {
		app.Client = &checkedClient{ctx: ctx, http: &http.Client{Transport: acquisitionTransport(func(req *http.Request) (*http.Response, error) {
			requests <- req.URL.Path
			if !strings.HasPrefix(req.URL.Path, "/media/") {
				return syntheticResponse(req, nativeIngestFeed(3), "application/rss+xml"), nil
			}
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		})}}
		s = newScheduler(ctx, app)
		app.scheduler = s
	})
	done := make(chan struct{})
	go func() { defer close(done); s.runNative(time.Hour, time.Hour) }()
	defer func() { cancel(); <-done }()
	files := func(want int) {
		t.Helper()
		var found []string
		for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			if found, _ = filepath.Glob(filepath.Join(media, "Example", "*.mp3")); len(found) == want {
				for _, f := range found {
					if b, e := os.ReadFile(f); e != nil || !bytes.Equal(b, raw) {
						t.Fatal("original changed", e)
					}
				}
				return
			}
		}
		t.Fatalf("%d files in the podcast folder, want %d", len(found), want)
	}
	if moved != 0 {
		files(moved)
	}
	if len(requests) != 0 {
		t.Fatal("paused podcast contacted the publisher", <-requests)
	}
	m, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	if !m.Paused {
		t.Fatal("update resumed the podcast")
	}
	if code, _, b := g.exchange(t, "POST", "/podcasts/"+publicID(testPodcastID)+"/resume", rssTestCredential{}, nil, pauseForm(m, url.Values{})); code != 303 {
		t.Fatalf("resume: %d %s", code, b)
	}
	files(3)
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var n int
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT count(*) FROM protected_originals`).Scan(&n)
		}))
		if n == 0 {
			return
		}
		if time.Now().After(end) {
			t.Fatal("originals left in the private folder", n)
		}
	}
}
