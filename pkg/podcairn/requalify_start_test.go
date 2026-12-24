package podcairn

import (
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The first check after a start retries all held episodes, so that a file
// that is accepted by now does not wait for its turn.
func TestHeldEpisodesRetriedAfterStart(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	nativeIngestFixture(t, r, media, 3)
	catMust(t, os.Remove(filepath.Join(media, "Example", "retained.mp3")))
	hold := func() {
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.Exec(`UPDATE episodes SET phase='held',error_code='unqualified-media'`)
			return e
		}))
	}
	pending := func() (n int) {
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT count(*) FROM episodes WHERE phase='pending' AND error_code IS NULL`).Scan(&n)
		}))
		return n
	}
	feed := string(nativeIngestFeed(3))
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Request: req, ContentLength: int64(len(feed)), Header: http.Header{"Content-Type": {"application/rss+xml"}}, Body: io.NopCloser(strings.NewReader(feed))}, nil
	})
	hold()
	catMust(t, refreshCatalogue(ctx, r, client, testPodcastID, nil))
	if n := pending(); n != 3 {
		t.Fatal("held episodes left behind", n)
	}
	// Refused again: the ordinary schedule applies until the next start.
	hold()
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE requalification_retry SET retry_at=?`, time.Now().Add(requalificationInterval).UnixMilli())
		return e
	}))
	catMust(t, refreshCatalogue(ctx, r, client, testPodcastID, nil))
	if n := pending(); n != 0 {
		t.Fatal("refused episodes retried at every check", n)
	}
}

// nativeIngestFeed is the publisher's feed of nativeIngestFixture.
func nativeIngestFeed(items int) []byte {
	var feed strings.Builder
	feed.WriteString(`<rss><channel><title>Example</title>`)
	for i := range items {
		fmt.Fprintf(&feed, `<item><guid>sample-%d</guid><title>Episode %d</title><pubDate>Mon, 05 Jan 2026 00:00:00 GMT</pubDate><enclosure url="https://example.invalid/media/%d" length="1" type="audio/mpeg"/></item>`, i, i, i)
	}
	feed.WriteString(`</channel></rss>`)
	return []byte(feed.String())
}

// More held episodes than one check takes are not left to the next interval.
func TestRemainingHeldEpisodesContinueAtOnce(t *testing.T) {
	ctx := t.Context()
	batch := startupRequalificationBatch
	startupRequalificationBatch = 2
	t.Cleanup(func() { startupRequalificationBatch = batch })
	r, _, media := syntheticArchive(t)
	nativeIngestFixture(t, r, media, 5)
	catMust(t, os.Remove(filepath.Join(media, "Example", "retained.mp3")))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE episodes SET phase='held',error_code='unqualified-media'`)
		return e
	}))
	feed := nativeIngestFeed(5)
	s := newScheduler(ctx, &App{Roots: r, DataDir: media, Heartbeat: NewPollHeartbeat(), Client: fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, feed, "application/rss+xml"), nil
	})})
	s.app.scheduler = s
	s.pollInterval, s.pollEvery = time.Hour, time.Hour
	p := s.startPoll()
	if p == nil {
		t.Fatal("no pass")
	}
	for !s.stepPoll(p) {
	}
	checks := 1
	for job, ok := s.pop(); ok; job, ok = s.pop() {
		if checks++; checks > 5 {
			t.Fatal("checks do not end")
		}
		s.runJob(job)
	}
	var held int
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT count(*) FROM episodes WHERE phase='held'`).Scan(&held)
	}))
	if held != 0 || checks != 3 {
		t.Fatal("held episodes left behind", held, checks)
	}
}
