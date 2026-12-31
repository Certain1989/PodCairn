package podcairn

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestSchedulerKeysetWalkMutationAndWrap(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	id := func(i int) string { return fmt.Sprintf("%032x", i) }
	add := func(tx *sql.Tx, i int) error {
		name := fmt.Sprintf("archive-%03d", i)
		if _, e := tx.Exec(`INSERT INTO podcasts(podcast_id,folder_name,folder_claim_key,source_url) VALUES(?,?,?,?)`, id(i), name, name, "https://example.invalid/"+name); e != nil {
			return e
		}
		_, e := tx.Exec(`INSERT INTO folder_claims VALUES(?,?,?,'owned')`, name, name, id(i))
		return e
	}
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		for i := 2; i <= 300; i += 2 {
			if e := add(tx, i); e != nil {
				return e
			}
		}
		return nil
	}))
	w, e := newSchedulerWalk(ctx, r.catalogue, id(130))
	catMust(t, e)
	got, e := w.next(ctx, r.catalogue)
	catMust(t, e)
	if got != id(132) {
		t.Fatal("wrong start")
	}
	// New entries behind the cursor and beyond the captured upper boundary
	// cannot repeat or extend this pass. A new entry in an unread page can be
	// visited once. Remove an entry in an unread page using authoritative SQL.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		for _, i := range []int{133, 273, 301} {
			if e := add(tx, i); e != nil {
				return e
			}
		}
		if _, e := tx.Exec(`DELETE FROM folder_claims WHERE podcast_id=?`, id(290)); e != nil {
			return e
		}
		_, e := tx.Exec(`DELETE FROM podcasts WHERE podcast_id=?`, id(290))
		return e
	}))
	seen := map[string]bool{got: true}
	for {
		got, e = w.next(ctx, r.catalogue)
		if errors.Is(e, sql.ErrNoRows) {
			break
		}
		catMust(t, e)
		if seen[got] || len(w.page) > subscriptionPageSize {
			t.Fatal("repeated entry or unbounded page")
		}
		seen[got] = true
	}
	if len(seen) != 150 || !seen[id(273)] || seen[id(133)] || seen[id(301)] || seen[id(290)] || !seen[id(130)] {
		t.Fatalf("unexpected cyclic traversal: %d", len(seen))
	}
	w, e = newSchedulerWalk(ctx, r.catalogue, id(130))
	catMust(t, e)
	seen = map[string]bool{}
	for {
		got, e = w.next(ctx, r.catalogue)
		if errors.Is(e, sql.ErrNoRows) {
			break
		}
		catMust(t, e)
		if seen[got] {
			t.Fatal("repeat")
		}
		seen[got] = true
	}
	if len(seen) != 152 || !seen[id(133)] || !seen[id(301)] {
		t.Fatal("late additions never visited")
	}
}

func TestNativeRetryLazyFailedPersistence(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	s := newScheduler(ctx, &App{Roots: r, Heartbeat: NewPollHeartbeat()})
	now := time.Now().Truncate(time.Second)
	s.retryClock = func() time.Time { return now }
	failure := &mediaHTTPFailure{status: http.StatusServiceUnavailable, retryAt: now.Add(10 * time.Minute)}
	// A concurrent local read can prevent the bounded retry-state write.
	// It must not cause another attempt before the observed server deadline.
	r.catalogue.recordWait = time.Second // the length of the wait is not the subject
	r.catalogue.mu.Lock()
	s.recordRetry(testPodcastID, "feed", failure)
	r.catalogue.mu.Unlock()
	catalogueCount(t, r.catalogue, "upstream_retry", 0)
	if !s.retryBlocked(testPodcastID, "feed", now) || !s.retryBlocked(testPodcastID, "media", now) {
		t.Fatal("lost unpersisted hold")
	}
	now = now.Add(11 * time.Minute)
	s.recordRetry(testPodcastID, "feed", failure)
	state, shared, e := nativeRetryPair(ctx, r.catalogue, testPodcastID, "feed", now)
	catMust(t, e)
	if state.failures != 2 || shared.failures != 2 || len(s.retries) != 0 || len(s.serverRetries) != 0 {
		t.Fatal("durable state lost failure history or cached successful write")
	}
	s.clearRetry(testPodcastID, "server")
	if !s.retryBlocked(testPodcastID, "cover", now) {
		t.Fatal("cleared active shared deadline")
	}
	now = now.Add(61 * time.Minute)
	s.clearRetry(testPodcastID, "feed")
	s.clearRetry(testPodcastID, "server")
	catalogueCount(t, r.catalogue, "upstream_retry", 0)
}

func TestDueCompanionDiscoveryAcrossPages(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	body := []byte(`<rss xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>Publisher</title><item><title>Episode</title><guid>synthetic</guid><enclosure url="https://example.invalid/audio.mp3" type="audio/mpeg"/><podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/></item></channel></rss>`)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, body, "application/rss+xml"), nil
	})
	var expected []string
	for i := 0; i < subscriptionPageSize+3; i++ {
		id, e := createCatalogueSubscription(ctx, r, client, fmt.Sprintf("https://example.invalid/feed-%d", i))
		catMust(t, e)
		expected = append(expected, id)
	}
	// A shared rate limit excludes a record from both the page and the full set.
	now := time.Now()
	blocked := expected[0]
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return writeRetry(ctx, tx, blocked, "server", retryState{1, now.Add(time.Hour)})
	}))
	seen := map[string]bool{}
	after := ""
	pages := 0
	for {
		ids, next, e := dueCompanionPodcastPage(ctx, r.catalogue, now, after)
		catMust(t, e)
		pages++
		if len(ids) > subscriptionPageSize {
			t.Fatal("unbounded page")
		}
		for _, id := range ids {
			if seen[id] || id == blocked {
				t.Fatal("duplicate or deferred companion")
			}
			seen[id] = true
		}
		if next == "" {
			break
		}
		if next <= after {
			t.Fatal("cursor stalled")
		}
		after = next
	}
	if pages != 2 || len(seen) != len(expected)-1 {
		t.Fatalf("page coverage: %d %d", pages, len(seen))
	}
	for _, id := range expected[1:] {
		if !seen[id] {
			t.Fatal("late due subscription missing")
		}
	}
}
