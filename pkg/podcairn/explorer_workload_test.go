package podcairn

import (
	"context"
	"database/sql"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Real concurrent authenticated requests against two archives, including
// actual retained audio and companions in the feed. Keep this moderate
// workload in the ordinary/race suites; deep qualification additionally
// runs a larger concurrent workload. Other history tests separately exercise
// 32,769 rows. Use the existing HTTP admission deadline, not a
// relaxed direct-helper timeout.
func TestExplorerConcurrentRSSMaintenance(t *testing.T) {
	retained, pending := 64, 256
	if os.Getenv("PODCAIRN_RSS_EPISODE_STRESS") == "1" {
		retained, pending = 512, 4096
	}
	r, _ := rssScaleArchive(t, retained, 1)
	c := r.catalogue
	ctx := context.Background()
	other := fmt.Sprintf("%032x", retained+1)
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`INSERT INTO podcasts(podcast_id,folder_name,folder_claim_key,source_url,title,next_ordinal) VALUES(?,'Second','second','https://example.invalid/second','Synthetic archive',?)`, other, pending+1); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO folder_claims VALUES('second','Second',?,'owned')`, other); e != nil {
			return e
		}
		_, e := tx.Exec(`WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<?) INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,title,published,phase,ordinal,availability) SELECT printf('%032x',i+?),?,'2026-01-01T00:00:00Z','guid',printf('other-guid-%d',i),'Synthetic episode','Synthetic episode','2026-01-01T00:00:00Z','pending',i,'present' FROM seq`, pending, retained, other)
		return e
	}))
	g := newRSSNativeTLS(t, r)
	g.action(t, "/distribution", "enable", "", 303)
	g.action(t, "/podcasts/"+publicID(testPodcastID)+"/distribution", "enable", "", 303)
	cred := g.action(t, "/podcasts/"+publicID(testPodcastID)+"/distribution", "create", "", 200)
	admin := rssTestCredential{"test", "synthetic-password-long"}
	first := "/explorer?q=synthetic+episode&sort=title"
	wantTotal := fmt.Sprintf("%d matching episodes", retained+pending)
	start := time.Now()
	status, _, body := g.exchange(t, "GET", first, admin, nil, nil)
	if status != 200 || !strings.Contains(string(body), wantTotal) {
		t.Fatalf("baseline explorer status=%d", status)
	}
	t.Logf("baseline explorer %d rows: %s", retained+pending, time.Since(start))
	nextLink := regexp.MustCompile(`<a href="([^"]+)">Next results`)
	link := nextLink.FindSubmatch(body)
	if len(link) != 2 {
		t.Fatal("missing continuation")
	}
	second := html.UnescapeString(string(link[1]))
	// Concurrent ordinary private feed; no testing methods that can exit the
	// goroutine before reporting completion.
	type feedResult struct {
		status, count, retries int
		duration               time.Duration
		err                    error
	}
	feedDone := make(chan feedResult, 1)
	workCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	go func() {
		started := time.Now()
		v := feedResult{}
		defer func() { v.duration = time.Since(started); feedDone <- v }()
		req, e := http.NewRequestWithContext(workCtx, "GET", g.server.URL+"/archive/"+testPodcastID+"/feed.xml", nil)
		if e != nil {
			v.err = e
			return
		}
		req.SetBasicAuth(cred.user, cred.secret)
		var b []byte
		for {
			res, e := g.server.Client().Do(req)
			if e != nil {
				v.err = e
				return
			}
			v.status = res.StatusCode
			b, e = io.ReadAll(io.LimitReader(res.Body, maxFeedSize+1))
			res.Body.Close()
			if e != nil {
				v.err = e
				return
			}
			if v.status == 200 {
				break
			}
			if v.status != 503 && v.status != 429 || strings.Contains(string(b), "<rss") {
				v.err = fmt.Errorf("unexpected or partial feed response: %d", v.status)
				return
			}
			v.retries++
			select {
			case <-workCtx.Done():
				v.err = workCtx.Err()
				return
			case <-time.After(250 * time.Millisecond):
			}
		}
		var doc rssDocument
		v.err = xml.Unmarshal(b, &doc)
		v.count = len(doc.Channel.Items)
	}()
	// Write the scheduler's real internal bookkeeping while a management
	// capture is registered. The deterministic unit tests separately prove
	// the exact between-page mutation and trigger semantics.
	writerDone := make(chan error, 1)
	go func() {
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for c.managementCaptures.Load() == 0 {
			select {
			case <-workCtx.Done():
				writerDone <- workCtx.Err()
				return
			case <-ticker.C:
			}
		}
		// A busy scheduler turn is retryable, not permission to enlarge
		// the ordinary scheduler admission budget.
		var e error
		for attempt := 0; attempt < 12; attempt++ {
			e = c.write(context.WithValue(workCtx, schedulerCatalogueContext{}, true), func(tx *sql.Tx) error {
				_, e := tx.Exec(`UPDATE archive SET verification_started=42,verification_cursor=? WHERE singleton=1`, testEpisodeID)
				return e
			})
			if !errors.Is(e, errWriterBusy) {
				break
			}
		}
		writerDone <- e
	}()
	start = time.Now()
	status, _, body = g.exchange(t, "GET", second, admin, nil, nil)
	elapsed := time.Since(start)
	if status != 200 || !strings.Contains(string(body), wantTotal) || !strings.Contains(string(body), "Showing 50 before this page; through result 100") {
		t.Errorf("concurrent continuation status=%d", status)
	}
	catMust(t, <-writerDone)
	feed := <-feedDone
	catMust(t, feed.err)
	if feed.status != 200 || feed.count != retained {
		t.Fatalf("concurrent feed status=%d count=%d", feed.status, feed.count)
	}
	t.Logf("concurrent continuation: %s; complete %d-entry RSS: %s (%d temporary admission refusals)", elapsed, feed.count, feed.duration, feed.retries)
}
