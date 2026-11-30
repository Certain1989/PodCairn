package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"modernc.org/sqlite"
)

const testPodcastID = "00000000000000000000000000000001"
const testEpisodeID = "00000000000000000000000000000002"
const testIntentID = "00000000000000000000000000000003"

func catMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func syntheticArchive(t *testing.T) (*archiveRoots, string, string) {
	t.Helper()
	return syntheticArchiveVersion(t, catalogueVersion)
}
func syntheticArchiveVersion(t *testing.T, version int) (*archiveRoots, string, string) {
	t.Helper()
	root := t.TempDir()
	config, media := filepath.Join(root, "config"), filepath.Join(root, "media")
	catMust(t, os.Mkdir(config, 0700))
	catMust(t, os.Mkdir(media, 0750))
	r, err := initializeEmptyArchive(context.Background(), config, media, false)
	catMust(t, err)
	if version != catalogueVersion {
		catMust(t, r.catalogue.Close())
		r.catalogue = nil
		catMust(t, os.Remove(filepath.Join(config, catalogueName)))
		r.catalogue, err = initCatalogueVersion(context.Background(), r.config, r.id, version)
		catMust(t, err)
		catMust(t, r.catalogue.write(context.Background(), func(tx *sql.Tx) error { _, e := tx.Exec(`UPDATE archive SET state='active'`); return e }))
	}
	t.Cleanup(func() { _ = r.Close() })
	return r, config, media
}
func seedCatalogue(t *testing.T, c *catalogue) {
	t.Helper()
	ctx := context.Background()
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO podcasts(podcast_id,folder_name,folder_claim_key,source_url,next_ordinal) VALUES(?,'Example','example','https://example.invalid/feed',2)`, testPodcastID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO folder_claims VALUES('example','Example',?,'owned')`, testPodcastID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,phase,ordinal) VALUES(?,?,'2026-01-01T00:00:00Z','guid','synthetic-guid','Example','pending',1)`, testEpisodeID, testPodcastID)
		return err
	}))
}
func catalogueCount(t *testing.T, c *catalogue, table string, want int) {
	t.Helper()
	var got int
	catMust(t, c.read(context.Background(), func(conn *sql.Conn) error {
		return conn.QueryRowContext(context.Background(), "SELECT count(*) FROM "+table).Scan(&got)
	}))
	if got != want {
		t.Fatalf("%s count=%d want %d", table, got, want)
	}
}

func TestCatalogueRootBindingAndNoImplicitCreate(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	id := r.id
	if _, err := acquireArchiveRoots(ctx, config, media, false); !errors.Is(err, errWriterBusy) {
		t.Fatalf("second writer: %v", err)
	}
	catMust(t, r.Close())
	r2, err := acquireArchiveRoots(ctx, config, media, false)
	catMust(t, err)
	if r2.id != id {
		t.Fatal("binding changed")
	}
	catMust(t, r2.Close())
	if _, err := acquireArchiveRoots(ctx, config, media, true); err == nil {
		t.Fatal("plain directory accepted as mount")
	}
	if _, err := initializeEmptyArchive(ctx, config, media, false); err == nil {
		t.Fatal("reinitialized occupied roots")
	}
	if _, err := openDistinctRoots(config, config, false); err == nil {
		t.Fatal("aliased roots")
	}
	catMust(t, os.WriteFile(filepath.Join(media, archivePrivate, archiveSentinel), []byte(strings.Repeat("a", 32)+"\n"), 0600))
	if _, err := acquireArchiveRoots(ctx, config, media, false); err == nil {
		t.Fatal("wrong archive id")
	}
	catMust(t, os.WriteFile(filepath.Join(media, archivePrivate, archiveSentinel), []byte(id+"\n"), 0600))
	path := filepath.Join(config, catalogueName)
	catMust(t, os.Rename(path, path+".saved"))
	if _, err := acquireArchiveRoots(ctx, config, media, false); err == nil {
		t.Fatal("missing catalogue accepted")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("missing catalogue recreated")
	}
	catMust(t, os.WriteFile(path, []byte("corrupt"), 0600))
	if _, err := acquireArchiveRoots(ctx, config, media, false); err == nil {
		t.Fatal("corrupt catalogue accepted")
	}
	b, err := os.ReadFile(path)
	catMust(t, err)
	if string(b) != "corrupt" {
		t.Fatal("corrupt bytes changed")
	}
}

func TestFreshInitializationRefusesExistingRoots(t *testing.T) {
	ctx := context.Background()
	for _, occupied := range []string{"config", "media"} {
		t.Run(occupied, func(t *testing.T) {
			root := t.TempDir()
			config, media := filepath.Join(root, "config"), filepath.Join(root, "media")
			catMust(t, os.Mkdir(config, 0700))
			catMust(t, os.Mkdir(media, 0750))
			path := filepath.Join(root, occupied, "unknown.json")
			data := []byte(`{"episodes":[{"filename":"historic.mp3"}]}`)
			catMust(t, os.WriteFile(path, data, 0600))
			before, e := os.Stat(path)
			catMust(t, e)
			if _, e = initializeEmptyArchive(ctx, config, media, false); !errors.Is(e, errOccupied) {
				t.Fatalf("init of occupied root: %v", e)
			}
			if _, e = acquireArchiveRoots(ctx, config, media, false); e == nil {
				t.Fatal("opened uninitialized archive")
			}
			got, e := os.ReadFile(path)
			catMust(t, e)
			after, e := os.Stat(path)
			catMust(t, e)
			if !bytes.Equal(got, data) || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
				t.Fatal("existing file changed")
			}
			for _, dir := range []string{config, media} {
				entries, e := os.ReadDir(dir)
				catMust(t, e)
				want := 0
				if filepath.Base(dir) == occupied {
					want = 1
				}
				if len(entries) != want {
					t.Fatal("unexpected state created")
				}
			}
		})
	}
}

func TestCatalogueSchemaConstraintsAndReconnect(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	for range 2 {
		catMust(t, c.read(ctx, func(conn *sql.Conn) error {
			var version, source string
			if err := conn.QueryRowContext(ctx, "SELECT sqlite_version(),sqlite_source_id()").Scan(&version, &source); err != nil {
				return err
			}
			t.Logf("SQLite %s %s", version, source)
			if version != "3.54.1" {
				t.Fatalf("unexpected SQLite %s", version)
			}
			return nil
		}))
	}
	if c.db.Stats().MaxIdleClosed < 2 {
		t.Fatal("no physical reconnect")
	}
	queries := []string{
		`UPDATE episodes SET ordinal=2`,
		`UPDATE episodes SET final_sha256='invalid'`,
		`UPDATE episodes SET phase='archived'`,
		`UPDATE episodes SET identity_kind='legacy',guid=NULL`,
		`UPDATE episodes SET phase='prepared'`,
		`UPDATE episodes SET podcast_id='unknown'`,
		`UPDATE podcasts SET generation=-1`,
		`UPDATE podcasts SET etag='unscoped'`,
		`UPDATE podcasts SET next_ordinal=1`,
		`DELETE FROM folder_claims`,
		`INSERT INTO path_claims(podcast_id,exact_name,claim_key,stem_key,reason,episode_id) VALUES('00000000000000000000000000000001','x.mp3','x.mp3','x','owned','bad')`,
		`INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,phase) VALUES('00000000000000000000000000000004','00000000000000000000000000000001','now','guid','synthetic-guid','dup','pending')`,
	}
	for _, query := range queries {
		err := c.write(ctx, func(tx *sql.Tx) error { _, err := tx.ExecContext(ctx, query); return err })
		if err == nil {
			t.Errorf("invalid mutation accepted: %s", query)
		}
	}
	catalogueCount(t, c, "podcasts", 1)
	catalogueCount(t, c, "episodes", 1)
	catalogueCount(t, c, "path_claims", 0)
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE episodes SET locator_history_unknown=1")
		return err
	}))
	if c.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE episodes SET locator_history_unknown=0")
		return err
	}) == nil {
		t.Fatal("sticky locator history cleared")
	}
	if _, err := acquisitionRecoveryPhase("repair", "published_cleanup"); !errors.Is(err, errRepairUnsupported) {
		t.Fatal("repair fell into acquisition")
	}
}

func TestCatalogueRefusesSchemaTampering(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	catMust(t, r.Close())
	db, err := cataloguePool(filepath.Join(config, catalogueName))
	catMust(t, err)
	_, err = db.ExecContext(ctx, "DROP TRIGGER immutable_repair_update")
	catMust(t, err)
	catMust(t, db.Close())
	if _, err := acquireArchiveRoots(ctx, config, media, false); err == nil {
		t.Fatal("tampered schema accepted")
	}
}

func TestCatalogueBusyCommitRequiresReopen(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	reader, err := cataloguePool(filepath.Join(config, catalogueName))
	catMust(t, err)
	defer reader.Close()
	conn, err := checkedCatalogueConn(ctx, reader)
	catMust(t, err)
	defer conn.Close()
	rtx, err := conn.BeginTx(ctx, nil)
	catMust(t, err)
	defer rtx.Rollback()
	var n int
	catMust(t, rtx.QueryRowContext(ctx, "SELECT count(*) FROM podcasts").Scan(&n))
	start := time.Now()
	err = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE podcasts SET title='uncertain'")
		return err
	})
	if !errors.Is(err, errCatalogueUncertain) {
		t.Fatalf("busy commit: %v", err)
	}
	t.Log("busy returned in", time.Since(start))
	select {
	case <-r.catalogue.poisoned:
	default:
		t.Fatal("failed commit did not signal supervisor")
	}
	if err := r.catalogue.write(ctx, func(tx *sql.Tx) error { t.Fatal("poisoned handle executed"); return nil }); !errors.Is(err, errCatalogueUncertain) {
		t.Fatal(err)
	}
	catMust(t, rtx.Rollback())
	catMust(t, r.Close())
	r2, err := acquireArchiveRoots(ctx, config, media, false)
	catMust(t, err)
	defer r2.Close()
	var title string
	catMust(t, r2.catalogue.read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, "SELECT title FROM podcasts").Scan(&title)
	}))
	if title != "" {
		t.Fatalf("failed busy mutation survived: %q", title)
	}
}

func TestCatalogueFullAndCancelRollback(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	c := r.catalogue
	err := c.write(ctx, func(tx *sql.Tx) error {
		var pages int
		if err := tx.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA max_page_count=%d", pages)); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "UPDATE podcasts SET description=hex(zeroblob(1048576))")
		return err
	})
	var se *sqlite.Error
	if !errors.As(err, &se) || se.Code()&255 != 13 {
		t.Fatalf("expected FULL, got %v", err)
	}
	if !errors.Is(err, errCatalogueUncertain) {
		t.Fatal("FULL did not hold writer")
	}
	catMust(t, r.Close())
	reopened, e := acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer reopened.Close()
	c = reopened.catalogue
	catalogueCount(t, c, "podcasts", 1)
	deadline, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer cancel()
	err = c.write(deadline, func(tx *sql.Tx) error {
		var sum int64
		return tx.QueryRowContext(deadline, "WITH RECURSIVE n(x) AS (VALUES(0) UNION ALL SELECT x+1 FROM n WHERE x<1000000000) SELECT sum(x) FROM n").Scan(&sum)
	})
	if err == nil || deadline.Err() == nil {
		t.Fatalf("cancel not observed %v", err)
	}
	catalogueCount(t, c, "podcasts", 1)
}

func TestCatalogueJournalIOErrorHoldsOriginal(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	p := filepath.Join(config, catalogueName)
	journal := p + "-journal"
	err := r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE podcasts SET title='uncertain'"); err != nil {
			return err
		}
		if err := os.Rename(journal, journal+".saved"); err != nil {
			return err
		}
		return os.Mkdir(journal, 0700)
	})
	if !errors.Is(err, errCatalogueUncertain) {
		t.Fatalf("expected uncertain commit, got %v", err)
	}
	catMust(t, r.Close())
	before, err := os.ReadFile(p)
	catMust(t, err)
	saved, err := os.ReadFile(journal + ".saved")
	catMust(t, err)
	if _, err := acquireArchiveRoots(ctx, config, media, false); err == nil {
		t.Fatal("unsafe journal opened")
	}
	after, err := os.ReadFile(p)
	catMust(t, err)
	if !bytes.Equal(before, after) {
		t.Fatal("held DB changed")
	}
	// Restore only a disposable private clone including the saved journal.
	clone := filepath.Join(t.TempDir(), "config")
	catMust(t, os.Mkdir(clone, 0700))
	catMust(t, os.WriteFile(filepath.Join(clone, catalogueName), before, 0600))
	catMust(t, os.WriteFile(filepath.Join(clone, catalogueName+"-journal"), saved, 0600))
	dir, err := openAbsoluteDir(clone)
	catMust(t, err)
	defer dir.Close()
	c, err := openCatalogue(ctx, dir, r.id, false)
	catMust(t, err)
	defer c.Close()
	var title string
	catMust(t, c.read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, "SELECT title FROM podcasts").Scan(&title)
	}))
	if title != "" {
		t.Fatalf("journal rollback not recovered: %q", title)
	}
}
