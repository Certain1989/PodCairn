package podcairn

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

func TestOPMLPagedSnapshotRejectsChangedEvidence(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	const n = 12001
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`UPDATE podcasts SET title='synthetic-late-credential' WHERE podcast_id=?`, testPodcastID); e != nil {
			return e
		}
		_, e := tx.Exec(`WITH RECURSIVE seq(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM seq WHERE x<?) INSERT INTO private_locators SELECT ?,?||printf('%08x',x) FROM seq`, n, testPodcastID, "https://example.invalid/synthetic/"+strings.Repeat("q", 300))
		return e
	}))
	baseline, e := buildCatalogueOPML(ctx, r.catalogue)
	catMust(t, e)
	if !strings.Contains(string(baseline), "synthetic-late-credential") {
		t.Fatal("fixture did not initially qualify the title")
	}
	release := r.catalogue.beginOPMLCapture()
	defer release()
	var partial opmlCapture
	first, done, e := partial.page(ctx, r.catalogue, "")
	catMust(t, e)
	if done || len(first) == 0 {
		t.Fatal("fixture did not span capture sections")
	}
	// A rolled-back write cannot introduce a mixed generation.
	rolledBack := errors.New("synthetic rollback")
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`UPDATE podcasts SET title='rolled-back' WHERE podcast_id=?`, testPodcastID); e != nil {
			return e
		}
		return rolledBack
	})
	if !errors.Is(e, rolledBack) {
		t.Fatal(e)
	}
	_, done, e = partial.page(ctx, r.catalogue, "")
	catMust(t, e)
	if done {
		t.Fatal("fixture unexpectedly exhausted")
	}
	// Irrelevant maintenance is allowed while this snapshot is in flight.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE podcasts SET last_changed_at='2026-01-02T00:00:00Z' WHERE podcast_id=?`, testPodcastID)
		return e
	}))
	_, done, e = partial.page(ctx, r.catalogue, "")
	catMust(t, e)
	if done {
		t.Fatal("fixture unexpectedly exhausted")
	}
	// A change in the last private evidence page must invalidate even an
	// already captured title and source. No partially mixed export is usable.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`INSERT INTO private_locators VALUES(?,?)`, testPodcastID, "https://example.invalid/zzz?token=synthetic-late-credential")
		return e
	}))
	_, _, e = partial.page(ctx, r.catalogue, "")
	if !errors.Is(e, errOPMLChanged) {
		t.Fatal("mixed evidence was not rejected", e)
	}
	b, e := buildCatalogueOPML(ctx, r.catalogue)
	catMust(t, e)
	var doc OPML
	catMust(t, xml.Unmarshal(b, &doc))
	if len(doc.Body.Outlines) != 1 || strings.Contains(string(b), "synthetic-late-credential") {
		t.Fatal("late evidence lost", doc.Body.Outlines)
	}
}

func TestOPMLPagedSnapshotSchedulerAdmission(t *testing.T) {
	// The fixture writes and parses over 21 MiB under race instrumentation.
	// This is a test-only guard, not an export admission deadline.
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	r, _, _ := syntheticArchive(t)
	const count = 1000
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		for i := 1; i <= count; i++ {
			id, folder := fmt.Sprintf("%032x", i), fmt.Sprintf("archive-%04d", i)
			if _, e := tx.Exec(`INSERT INTO podcasts(podcast_id,folder_name,folder_claim_key,source_url,title) VALUES(?,?,?,?,?)`, id, folder, folder, fmt.Sprintf("https://example.invalid/%d?q=", i)+strings.Repeat("a&", 3500), "Publisher"); e != nil {
				return e
			}
			if _, e := tx.Exec(`INSERT INTO folder_claims VALUES(?,?,?,'owned')`, folder, folder, id); e != nil {
				return e
			}
		}
		return nil
	}))
	type result struct {
		size  int64
		count int
		e     error
	}
	finished := make(chan result, 1)
	start := time.Now()
	go func() {
		spool, e := stageCatalogueOPML(ctx, r.catalogue, "")
		if e != nil {
			finished <- result{e: e}
			return
		}
		defer spool.close()
		rd, e := spool.reader()
		if e != nil {
			finished <- result{e: e}
			return
		}
		var doc OPML
		e = xml.NewDecoder(rd).Decode(&doc)
		finished <- result{spool.size, len(doc.Body.Outlines), e}
	}()
	defer func() {
		cancel()
		if finished != nil {
			<-finished
		}
	}()
	scheduler := context.WithValue(ctx, schedulerCatalogueContext{}, true)
	var reads, busy int
	var longest time.Duration
	for {
		select {
		case res := <-finished:
			finished = nil
			catMust(t, res.e)
			if res.count != count || res.size <= maxOPMLSize || reads == 0 {
				t.Fatal("incomplete export or no concurrent reads", res, reads)
			}
			t.Logf("complete export %d records %d bytes in %s, scheduler reads %d, busy %d, maximum wait %s", res.count, res.size, time.Since(start), reads, busy, longest)
			if busy != 0 {
				t.Fatal("scheduler admission blocked by capture", busy)
			}
			return
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		default:
		}
		began := time.Now()
		e := r.catalogue.read(scheduler, func(q *sql.Conn) error {
			var n int
			return q.QueryRowContext(ctx, "SELECT count(*) FROM podcasts").Scan(&n)
		})
		longest = max(longest, time.Since(began))
		if errors.Is(e, errWriterBusy) {
			busy++
		} else {
			catMust(t, e)
			reads++
		}
		time.Sleep(8 * time.Millisecond)
	}
}

// Every physical connection is freshly checked. A transaction that performs
// only an explicitly irrelevant mutation keeps the token; all other writes,
// including trigger side effects and mixed transactions, invalidate it.
func TestOPMLCaptureObserverScope(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	check := func(want int64) {
		t.Helper()
		if got := c.opmlCaptures.Load(); got != want {
			t.Fatalf("active captures = %d, want %d", got, want)
		}
	}
	check(0)
	release := c.beginOPMLCapture()
	check(1)
	snapshot, e := captureCatalogueOPML(ctx, c, "")
	catMust(t, e)
	snapshot.close()
	check(1)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	snapshot, e = captureCatalogueOPML(cancelled, c, "")
	if snapshot != nil {
		snapshot.close()
		t.Fatal("cancelled capture returned a snapshot")
	}
	if e == nil {
		t.Fatal("cancelled capture succeeded")
	}
	check(1)
	release()
	check(0)
}

func TestOPMLWriteObservation(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	c := r.catalogue
	release := c.beginOPMLCapture()
	defer release()
	token := func(t *testing.T) *byte {
		t.Helper()
		var epoch *byte
		catMust(t, c.read(ctx, func(_ *sql.Conn) error {
			epoch = c.opmlEpoch
			return nil
		}))
		return epoch
	}
	check := func(name string, relevant bool, fn func(*sql.Tx) error) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			before := token(t)
			catMust(t, c.write(ctx, fn))
			if (before != token(t)) != relevant {
				t.Fatalf("incorrect export change classification, relevant=%t", relevant)
			}
		})
	}
	statement := func(query string, args ...any) func(*sql.Tx) error {
		return func(tx *sql.Tx) error { _, e := tx.Exec(query, args...); return e }
	}
	check("validator-columns", false, statement(`UPDATE podcasts SET etag=NULL,last_modified=NULL WHERE podcast_id=?`, testPodcastID))
	check("timestamp", false, statement(`UPDATE podcasts SET last_changed_at='2026-01-02T00:00:00Z' WHERE podcast_id=?`, testPodcastID))
	check("verification", false, statement(`UPDATE episodes SET checked_at='2026-01-02T00:00:00Z',verification_status='missing' WHERE episode_id=?`, testEpisodeID))
	check("retry-insert", false, func(tx *sql.Tx) error {
		return writeRetry(ctx, tx, testPodcastID, "feed", retryState{failures: 1, next: time.Now().Add(time.Minute)})
	})
	check("retry-upsert", false, func(tx *sql.Tx) error {
		return writeRetry(ctx, tx, testPodcastID, "feed", retryState{failures: 2, next: time.Now().Add(time.Minute)})
	})
	check("retry-delete", false, func(tx *sql.Tx) error { return writeRetry(ctx, tx, testPodcastID, "feed", retryState{}) })
	check("requalification-retry", false, statement(`INSERT INTO requalification_retry VALUES(?,123,1)`, testPodcastID))
	check("requalification-delete", false, statement(`DELETE FROM requalification_retry WHERE podcast_id=?`, testPodcastID))
	check("source", true, statement(`UPDATE podcasts SET source_url='https://example.invalid/other',source_generation=source_generation+1,generation=generation+1 WHERE podcast_id=?`, testPodcastID))
	check("mixed-title", true, statement(`UPDATE podcasts SET last_changed_at='2026-01-03T00:00:00Z',title='Different publisher' WHERE podcast_id=?`, testPodcastID))
	check("late-private-locator", true, statement(`INSERT INTO private_locators VALUES(?,?)`, testPodcastID, "https://example.invalid/late?key=synthetic"))
	check("identity-role", true, statement(`INSERT INTO observations(observation_id,podcast_id,source_generation,kind,fingerprint,private_data,reason,identity_guid) VALUES(?,?,1,'unresolved',?,X'','synthetic',?)`, strings.Repeat("a", 32), testPodcastID, strings.Repeat("b", 64), "synthetic"))
	check("history-restriction", true, statement(`UPDATE episodes SET locator_history_unknown=1 WHERE episode_id=?`, testEpisodeID))
	check("restriction", true, func(tx *sql.Tx) error { return restrictMediaContext(ctx, tx, testPodcastID, "interrupted-context") })
	check("local-scope", true, statement(`INSERT INTO rss_global VALUES(1,?);`, strings.Repeat("c", 32)))
	check("local-feed", true, statement(`INSERT INTO rss_podcasts VALUES(?,?)`, testPodcastID, strings.Repeat("d", 32)))
	check("grant", true, statement(`INSERT INTO rss_grants(grant_id,podcast_id,salt,verifier,created_at) VALUES(?,?,?,?,'2026-01-01T00:00:00Z')`, strings.Repeat("e", 32), testPodcastID, strings.Repeat("1", 64), strings.Repeat("2", 64)))
	check("revocation", true, statement(`DELETE FROM rss_grants WHERE podcast_id=?`, testPodcastID))
	check("trigger-definition", true, statement(`CREATE TRIGGER synthetic_export_change AFTER UPDATE OF last_changed_at ON podcasts BEGIN UPDATE podcasts SET title='Trigger changed title' WHERE podcast_id=NEW.podcast_id; END;`))
	check("trigger-side-effect", true, statement(`UPDATE podcasts SET last_changed_at='2026-01-04T00:00:00Z' WHERE podcast_id=?`, testPodcastID))
	check("eligibility", true, statement(`UPDATE podcasts SET held_reason='synthetic-hold' WHERE podcast_id=?`, testPodcastID))
}

// Both source and archive OPML must complete with identical qualified bytes
// despite maintenance writes. Keep the fixture large enough to yield across
// many capture sections, and stream the output proof instead of retaining a
// second full document in memory.
func TestOPMLPagedSnapshotMaintenanceWrites(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	r, _, _ := syntheticArchive(t)
	const count = 400
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`INSERT INTO rss_global VALUES(1,?)`, strings.Repeat("a", 32)); e != nil {
			return e
		}
		for i := 1; i <= count; i++ {
			id, folder := fmt.Sprintf("%032x", i), fmt.Sprintf("synthetic-%04d", i)
			locator := fmt.Sprintf("https://example.invalid/%d?q=", i) + strings.Repeat("x&", 128)
			if _, e := tx.Exec(`INSERT INTO podcasts(podcast_id,folder_name,folder_claim_key,source_url,title) VALUES(?,?,?,?,?)`, id, folder, folder, locator, "Publisher"); e != nil {
				return e
			}
			if _, e := tx.Exec(`INSERT INTO folder_claims VALUES(?,?,?,'owned')`, folder, folder, id); e != nil {
				return e
			}
			if _, e := tx.Exec(`INSERT INTO rss_podcasts VALUES(?,?)`, id, id); e != nil {
				return e
			}
		}
		return nil
	}))
	catMust(t, mutateAdminLabel(ctx, r.catalogue, "create", "", "Synthetic maintenance group"))
	label := testAdminLabels(t, r.catalogue, "")[0]
	type result struct {
		size   int64
		digest string
		count  int
		err    error
	}
	export := func(ctx context.Context, origin string) result {
		s, e := stageCatalogueOPML(ctx, r.catalogue, origin)
		if e != nil {
			return result{err: e}
		}
		defer s.close()
		reader, e := s.reader()
		if e != nil {
			return result{err: e}
		}
		h := sha256.New()
		var doc OPML
		tee := io.TeeReader(reader, h)
		e = xml.NewDecoder(tee).Decode(&doc)
		if e != nil {
			return result{err: e}
		}
		if _, e = io.Copy(io.Discard, tee); e != nil {
			return result{err: e}
		}
		for _, outline := range doc.Body.Outlines {
			if origin != "" && !strings.HasPrefix(outline.XMLURL, origin+"/archive/") {
				return result{err: errors.New("private source exposed in local OPML")}
			}
		}
		return result{size: s.size, digest: fmt.Sprintf("%x", h.Sum(nil)), count: len(doc.Body.Outlines)}
	}
	for _, mode := range []struct{ name, origin string }{{"source", ""}, {"archive", "https://archive.example.invalid"}} {
		t.Run(mode.name, func(t *testing.T) {
			// Bound each mode independently, including its quiet reference.
			// This is a fixture guard, not an export deadline.
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			quiet := export(ctx, mode.origin)
			catMust(t, quiet.err)
			if quiet.count != count {
				t.Fatal("quiet export incomplete", quiet.count, quiet.size)
			}
			work, stop := context.WithCancel(ctx)
			finished := make(chan result, 1)
			go func() { finished <- export(work, mode.origin) }()
			defer func() {
				stop()
				if finished != nil {
					<-finished
				}
			}()
			scheduler := context.WithValue(ctx, schedulerCatalogueContext{}, true)
			commits, captureCommits, reads := 0, 0, 0
			started := time.Now()
			lastWrite := started
			for {
				select {
				case got := <-finished:
					finished = nil
					catMust(t, got.err)
					if got != quiet || captureCommits < 3 || reads == 0 {
						t.Fatalf("incomplete or changed export during maintenance: %v vs %v, commits=%d capture commits=%d reads=%d", got, quiet, commits, captureCommits, reads)
					}
					t.Logf("complete %d-record %d-byte export in %s, %d maintenance commits (%d during capture), %d scheduler reads", got.count, got.size, time.Since(started), commits, captureCommits, reads)
					return
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				default:
				}
				catMust(t, r.catalogue.read(scheduler, func(q *sql.Conn) error {
					var n int
					return q.QueryRowContext(ctx, "SELECT count(*) FROM podcasts").Scan(&n)
				}))
				reads++
				if time.Since(lastWrite) >= 20*time.Millisecond {
					duringCapture := r.catalogue.opmlCaptures.Load() != 0
					catMust(t, r.catalogue.write(scheduler, func(tx *sql.Tx) error {
						if _, e := tx.Exec(`UPDATE podcasts SET last_changed_at=? WHERE podcast_id=?`, time.Now().UTC().Format(time.RFC3339Nano), fmt.Sprintf("%032x", count)); e != nil {
							return e
						}
						name := fmt.Sprintf("Synthetic group %d", commits%2)
						if _, e := tx.Exec(`UPDATE admin_labels SET name=?,name_key=? WHERE label_id=?`, name, strings.ToLower(name), label.ID); e != nil {
							return e
						}
						if commits%2 == 0 {
							if _, e := tx.Exec(`INSERT OR IGNORE INTO admin_label_assignments(podcast_id,label_id) VALUES(?,?)`, fmt.Sprintf("%032x", count), label.ID); e != nil {
								return e
							}
						} else {
							if _, e := tx.Exec(`DELETE FROM admin_label_assignments WHERE podcast_id=? AND label_id=?`, fmt.Sprintf("%032x", count), label.ID); e != nil {
								return e
							}
						}
						return writeRetry(ctx, tx, fmt.Sprintf("%032x", count), "feed", retryState{failures: 1, next: time.Now().Add(time.Minute)})
					}))
					commits++
					if duringCapture {
						captureCommits++
					}
					lastWrite = time.Now()
				}
				time.Sleep(8 * time.Millisecond)
			}
		})
	}
}
