package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// longerThanBefore is more than the time that these steps once waited at most.
const longerThanBefore = 5500 * time.Millisecond

func holdCatalogue(c *catalogue, d time.Duration) {
	c.mu.Lock()
	time.AfterFunc(d, c.mu.Unlock)
}

// What has already happened is recorded although the catalogue was busy for a
// while, wherever that begins.
func TestRecordingOutlastsBusyCatalogue(t *testing.T) {
	for _, step := range []string{"after-media-protection-begin", "after-media-redirect-observed", "after-media-effective-observed", "after-raw-create", "after-stage-create"} {
		for _, repair := range []bool{false, true} {
			t.Run(step+map[bool]string{true: "-repair"}[repair], func(t *testing.T) {
				t.Parallel()
				r, _, target, _, _, _ := protectionRecoveryFixture(t, repair)
				var once sync.Once
				hit := false
				e := protectionRequest(t, r, target, repair, func(at string) error {
					if at == step {
						once.Do(func() { hit = true; holdCatalogue(r.catalogue, longerThanBefore) })
					}
					return nil
				})
				if repair && errors.Is(e, errReplacementSame) {
					e = nil
				}
				if !hit && !repair {
					t.Fatal("step not reached")
				}
				if hit && (e != nil || r.catalogue.recoveryRequired()) {
					t.Fatal(e, r.catalogue.recoveryRequired())
				}
			})
		}
	}
	t.Run("unfinished", func(t *testing.T) {
		t.Parallel()
		r, _, target, _, _, _ := protectionRecoveryFixture(t, false)
		ctx, cancel := context.WithCancel(t.Context())
		j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
		catMust(t, e)
		id, e := beginAcquisition(ctx, r.catalogue, target, j.source, j.generation)
		catMust(t, e)
		cancel()
		holdCatalogue(r.catalogue, longerThanBefore)
		if !markOperationalJournal(ctx, r, id) {
			t.Fatal("unfinished work not recorded")
		}
	})
	t.Run("backup", func(t *testing.T) {
		t.Parallel()
		r, _, _ := syntheticArchive(t)
		s := newSnapshotScheduler(t.Context(), r, privateTestDir(t, filepath.Join(t.TempDir(), "backup")), false)
		_, accepted, e := s.claim(t.Context(), time.Now(), true)
		if e != nil || !accepted {
			t.Fatal(accepted, e)
		}
		holdCatalogue(r.catalogue, longerThanBefore)
		catMust(t, s.finish("success", true, time.Now()))
		v, e := loadSnapshotSchedule(t.Context(), r.catalogue)
		if e != nil || v.Result != "success" || !v.Success.Valid {
			t.Fatal(v.Result, v.Success, e)
		}
	})
}

// A podcast is paused at any moment of a download that begins.
func TestPauseWhileDownloadBegins(t *testing.T) {
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	for range 4 {
		t.Run("", func(t *testing.T) {
			t.Parallel()
			for range 12 {
				r, _, _, _, _, _ := protectionRecoveryFixture(t, false)
				ctx, cancel := context.WithCancel(context.WithValue(t.Context(), catalogueQueuedContext{}, true))
				j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
				catMust(t, e)
				unlock := lockPodcast(j.podcast)
				time.AfterFunc(rand.N(30*time.Millisecond), cancel)
				_ = ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j)
				unlock()
				cancel()
				if r.catalogue.recoveryRequired() {
					t.Fatal("a pause must not need a restart")
				}
			}
		})
	}
}

// A cancelled write is undone, wherever the cancel arrives, and the next one
// works.
func TestCancelledWriteIsUndone(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	title := func() (s string) {
		catMust(t, c.read(t.Context(), func(q *sql.Conn) error {
			return q.QueryRowContext(t.Context(), `SELECT title FROM podcasts WHERE podcast_id=?`, testPodcastID).Scan(&s)
		}))
		return
	}
	before := title()
	change := func(ctx context.Context, tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `UPDATE podcasts SET title='changed' WHERE podcast_id=?`, testPodcastID)
		return e
	}
	check := func(name string, e error) {
		t.Helper()
		if e == nil || c.recoveryRequired() || title() != before {
			t.Fatal(name, e, c.recoveryRequired(), title())
		}
		catMust(t, c.write(t.Context(), func(tx *sql.Tx) error {
			_, e := tx.Exec(`UPDATE podcasts SET title=title WHERE podcast_id=?`, testPodcastID)
			return e
		}))
	}
	ctx, cancel := context.WithCancel(t.Context())
	check("at the commit", c.writeValidated(ctx, func(tx *sql.Tx) error { return change(ctx, tx) }, func(context.Context, catalogueQuery) error {
		cancel()
		return nil
	}))
	for range 5 {
		ctx, cancel = context.WithCancel(t.Context())
		check("in a statement", c.write(ctx, func(tx *sql.Tx) error {
			if e := change(ctx, tx); e != nil {
				return e
			}
			time.AfterFunc(20*time.Millisecond, cancel)
			_, e := tx.ExecContext(ctx, `UPDATE podcasts SET title=(WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<30000000) SELECT count(*) FROM n) WHERE podcast_id=?`, testPodcastID)
			return e
		}))
	}
}

// Once PodCairn stops, everything that still waits to be recorded gives up
// together. What needs no wait is recorded even then.
func TestRecordingEndsWithTheStop(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	nothing := func(*sql.Tx) error { return nil }
	c.mu.Lock()
	early := make(chan error, 1)
	go func() { early <- c.write(recording(t.Context()), nothing) }()
	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	c.stop()
	if e := <-early; !errors.Is(e, errWriterBusy) {
		t.Fatal(e)
	}
	if e := c.write(recording(t.Context()), nothing); !errors.Is(e, errWriterBusy) {
		t.Fatal(e)
	}
	if d := time.Since(start); d < recordingStopWait || d > recordingStopWait+2*time.Second {
		t.Fatal("ended after", d)
	}
	c.mu.Unlock()
	catMust(t, c.write(recording(t.Context()), nothing))
}

// The limit after the stop is one on waiting. A step whose turn came before it
// is carried out, however long it takes, and one that finds nobody else at the
// catalogue is carried out even later. Those that would have to wait give up.
func TestRecordingInProgressOutlastsTheStop(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	c.recordWait = time.Minute
	title := func(s string) func(*sql.Tx) error {
		return func(tx *sql.Tx) error {
			_, e := tx.Exec(`UPDATE podcasts SET title=? WHERE podcast_id=?`, s, testPodcastID)
			return e
		}
	}
	saved := func() (s string) {
		catMust(t, c.read(t.Context(), func(q *sql.Conn) error {
			return q.QueryRowContext(t.Context(), `SELECT title FROM podcasts WHERE podcast_id=?`, testPodcastID).Scan(&s)
		}))
		return s
	}
	begun, end, long := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		long <- c.write(recording(t.Context()), func(tx *sql.Tx) error {
			close(begun)
			<-end
			return title("long")(tx)
		})
	}()
	<-begun
	c.stopOnce.Do(func() { // as if the time had just run out
		c.stopBy = time.Now()
		close(c.stopping)
	})
	start := time.Now()
	if e := c.write(recording(t.Context()), title("waiting")); !errors.Is(e, errWriterBusy) || time.Since(start) > time.Second {
		t.Fatal(e, time.Since(start))
	}
	close(end)
	catMust(t, <-long)
	if s := saved(); s != "long" {
		t.Fatal("a step in progress was cut off", s)
	}
	catMust(t, c.write(recording(t.Context()), title("late")))
	if s := saved(); s != "late" {
		t.Fatal("a late step without a wait was refused", s)
	}
}

// A cleanup's own limit holds for each step in it, while it waits and while it
// writes. A caller that is cancelled still doesn't end it.
func TestCleanupKeepsItsLimit(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	caller, cancel := context.WithCancel(t.Context())
	cancel()
	limited := func() context.Context {
		ctx, stop := context.WithTimeout(recording(caller), 200*time.Millisecond)
		t.Cleanup(stop)
		return ctx
	}
	ends := func(what string, do func() error) {
		t.Helper()
		start := time.Now()
		if e := do(); e == nil || time.Since(start) > 2*time.Second || c.recoveryRequired() {
			t.Fatal(what, e, time.Since(start), c.recoveryRequired())
		}
	}
	id := strings.Repeat("1", 32)
	c.mu.Lock()
	time.AfterFunc(5*time.Second, c.mu.Unlock)
	for what, do := range map[string]func() error{
		"loading": func() error { _, e := loadRepairForCleanup(limited(), c, id); return e },
		"holding": func() error { return holdRepairScratch(limited(), r, id, "scratch-uncertain") },
	} {
		ends(what, do)
	}
	c.mu.Lock() // it is free again
	c.mu.Unlock()
	ends("writing", func() error {
		return recordRepair(limited(), func(ctx context.Context) error {
			return c.write(ctx, func(tx *sql.Tx) error {
				_, e := tx.ExecContext(ctx, `UPDATE podcasts SET title=(WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<300000000) SELECT count(*) FROM n) WHERE podcast_id=?`, testPodcastID)
				return e
			})
		})
	})
	catMust(t, c.write(recording(caller), func(*sql.Tx) error { return nil }))
}
