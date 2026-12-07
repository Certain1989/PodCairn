package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A clean inventory must not prepare unused writes: the catalogue observes
// statement preparation for capture invalidation and scoped validation.
func TestRootInventoryCaptureObservation(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	check := func(want bool) {
		t.Helper()
		management, done := beginManagementCapture(c)
		defer done()
		opmlDone := c.beginOPMLCapture()
		defer opmlDone()
		catMust(t, management.check(ctx))
		var old *byte
		catMust(t, c.read(ctx, func(q *sql.Conn) error { old = c.opmlEpoch; return nil }))
		catMust(t, inventoryRootClaims(ctx, r))
		changed := errors.Is(management.check(ctx), errManagementChanged)
		var next *byte
		catMust(t, c.read(ctx, func(q *sql.Conn) error { next = c.opmlEpoch; return nil }))
		if changed != want || (next != old) != want {
			t.Fatalf("root inventory changed management=%t opml=%t want=%t", changed, next != old, want)
		}
	}
	check(false)
	unknown := filepath.Join(media, "synthetic-foreign")
	catMust(t, os.WriteFile(unknown, []byte("synthetic foreign evidence"), 0600))
	check(true)
	catalogueCount(t, c, "folder_claims", 2)
	check(false)
	catMust(t, os.Remove(unknown))
	check(true)
	catalogueCount(t, c, "folder_claims", 1)
	check(false)
}

// Multiple executions of the same prepared statement must preserve checked
// transaction rollback, scope observation and trigger effects.
func TestTransactionStatementCaptureAndRollback(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	catMust(t, mergeCatalogueFeed(ctx, c, testPodcastID, testCatalogueFeedScope(0), feedWith(sampleItem("synthetic-guid", "Example", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio.mp3"))))
	// A normally exempt validator update becomes relevant through a trigger.
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `CREATE TRIGGER synthetic_cached_update AFTER UPDATE OF etag ON podcasts BEGIN UPDATE podcasts SET title=NEW.etag WHERE podcast_id=NEW.podcast_id; END;`)
		return e
	}))
	observe := func(fn func(*sql.Tx) error, wantChange bool, wantErr error) {
		t.Helper()
		capture, done := beginManagementCapture(c)
		catMust(t, capture.check(ctx))
		defer done()
		exportDone := c.beginOPMLCapture()
		defer exportDone()
		var before, after *byte
		catMust(t, c.read(ctx, func(_ *sql.Conn) error { before = c.opmlEpoch; return nil }))
		e := c.write(ctx, fn)
		if !errors.Is(e, wantErr) {
			t.Fatalf("transaction result: %v, want %v", e, wantErr)
		}
		e = capture.check(ctx)
		if wantChange && !errors.Is(e, errManagementChanged) || !wantChange && e != nil {
			t.Fatalf("management capture result: %v", e)
		}
		catMust(t, c.read(ctx, func(_ *sql.Conn) error { after = c.opmlEpoch; return nil }))
		if (before != after) != wantChange {
			t.Fatal("incorrect OPML capture invalidation")
		}
	}
	write := func(tx *sql.Tx) error {
		batch := &transactionStatements{Tx: tx, statements: make(map[string]*sql.Stmt)}
		defer batch.close()
		for _, value := range []string{"Synthetic first", "Synthetic second"} {
			if _, e := batch.ExecContext(ctx, `UPDATE podcasts SET etag=? WHERE podcast_id=?`, value, testPodcastID); e != nil {
				return e
			}
			var title string
			if e := scanCatalogueRow(ctx, batch, `SELECT title FROM podcasts WHERE podcast_id=?`, []any{testPodcastID}, &title); e != nil {
				return e
			}
			if title != value {
				t.Fatal("cached statement read stale row")
			}
		}
		return nil
	}
	abort := errors.New("synthetic transaction abort")
	observe(func(tx *sql.Tx) error {
		if e := write(tx); e != nil {
			return e
		}
		return abort
	}, false, abort)
	var title string
	catMust(t, c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT title FROM podcasts WHERE podcast_id=?`, testPodcastID).Scan(&title)
	}))
	if title == "Synthetic second" {
		t.Fatal("rolled-back update persisted")
	}
	observe(write, true, nil)
	catMust(t, c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT title FROM podcasts WHERE podcast_id=?`, testPodcastID).Scan(&title)
	}))
	if title != "Synthetic second" {
		t.Fatal("committed trigger update missing")
	}
	// A cancellation after a prepared write must not admit that write.
	cancelled, cancel := context.WithCancel(ctx)
	defer cancel()
	observe(func(tx *sql.Tx) error {
		batch := &transactionStatements{Tx: tx, statements: make(map[string]*sql.Stmt)}
		defer batch.close()
		if _, e := batch.ExecContext(cancelled, `UPDATE podcasts SET etag=? WHERE podcast_id=?`, "Synthetic cancelled", testPodcastID); e != nil {
			return e
		}
		cancel()
		return cancelled.Err()
	}, false, context.Canceled)
	catMust(t, c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT title FROM podcasts WHERE podcast_id=?`, testPodcastID).Scan(&title)
	}))
	if title != "Synthetic second" {
		t.Fatal("cancelled update persisted")
	}
}
