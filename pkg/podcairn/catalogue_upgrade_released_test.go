package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// asReleased39 turns an archive into the one that 2.0.0-beta.7 would have
// written. The exact released schema is checked, not assumed.
func asReleased39(t *testing.T, r *archiveRoots) {
	t.Helper()
	ctx := t.Context()
	want, e := expectedSchemaDigest(ctx, 39)
	catMust(t, e)
	catMust(t, r.catalogue.writeValidated(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`DROP TABLE delivery_checks; PRAGMA user_version=39`)
		return e
	}, func(ctx context.Context, q catalogueQuery) error {
		return validateCatalogueStructure(ctx, q, r.id, false, true, 39, want)
	}))
	r.catalogue.version = 39
	catMust(t, r.catalogue.validate(ctx, false))
}

func rows39(t *testing.T, r *archiveRoots) []byte {
	t.Helper()
	var b bytes.Buffer
	catMust(t, r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		_, e := exportLogicalRows(t.Context(), q, &b, catalogueLogicalTables(39))
		return e
	}))
	return b.Bytes()
}

// An archive of beta 7 opens after the update with every row and file, and
// stays usable: also after a restart, and from its own backups.
func TestUpgradeReleased39(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	cfg := remapConfig(config, media, "shared")
	fixture := remapFixture(t, r, cfg)
	asReleased39(t, r)
	before := rows39(t, r)
	catMust(t, r.Close())
	old, e := os.ReadFile(filepath.Join(config, catalogueName))
	catMust(t, e)
	bundle := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, bundle, false))
	audio, e := os.ReadFile(filepath.Join(media, fixture.Audio))
	catMust(t, e)

	for range 2 {
		r, _, e = openStartupArchive(ctx, cfg, false, false)
		catMust(t, e)
		if r.catalogue.version != catalogueVersion || !bytes.Equal(rows39(t, r), before) {
			t.Fatal("rows changed by the upgrade")
		}
		catMust(t, r.Close())
	}
	assertUpgradeBytes(t, filepath.Join(config, "backups", "catalogue-v39-to-v40", catalogueName), old)
	assertUpgradeBytes(t, filepath.Join(media, fixture.Audio), audio)
	r, _, e = openStartupArchive(ctx, cfg, false, false)
	catMust(t, e)
	writeNew := func(r *archiveRoots) {
		t.Helper()
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.Exec(`INSERT OR REPLACE INTO publisher_item_facts SELECT episode_id,'audio/mpeg','true' FROM episodes`)
			return e
		}))
	}
	writeNew(r)
	if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE publisher_item_facts SET guid_permalink='invented'`)
		return e
	}); e == nil {
		t.Fatal("unknown value accepted")
	}
	catMust(t, r.Close())

	for _, logical := range []bool{false, true} {
		target := emptyRestoreTargets(t, cfg)
		catMust(t, restoreArchiveMode(ctx, target, bundle, false, logical))
		r, _, e = openStartupArchive(ctx, target, false, false)
		catMust(t, e)
		if r.catalogue.version != catalogueVersion {
			t.Fatal("restored archive not upgraded")
		}
		writeNew(r)
		catMust(t, r.Close())
		assertUpgradeBytes(t, filepath.Join(target.MediaDir, fixture.Audio), audio)
	}
}

// The first write of an upgraded archive happens in the process that upgraded
// it, not only after another restart.
func TestUpgradeReleased39WritableAtOnce(t *testing.T) {
	ctx := t.Context()
	cfg, _, _, media := currentStartupFixture(t)
	r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	asReleased39(t, r)
	catMust(t, r.Close())
	r, _, e = openStartupArchive(ctx, cfg, false, false)
	catMust(t, e)
	defer r.Close()
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE episodes SET title='Changed'`)
		return e
	}))
	assertUpgradeBytes(t, media, []byte("synthetic archived bytes"))
}

// Without a verified copy of the old catalogue nothing is changed, so that the
// previous release can still open it.
func TestUpgradeReleased39Refused(t *testing.T) {
	ctx := t.Context()
	cfg, _, _, media := currentStartupFixture(t)
	r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	asReleased39(t, r)
	catMust(t, r.Close())
	path := filepath.Join(cfg.ConfigDir, catalogueName)
	old, e := os.ReadFile(path)
	catMust(t, e)
	backup := filepath.Join(cfg.ConfigDir, "backups", "catalogue-v39-to-v40", catalogueName)
	catMust(t, os.MkdirAll(filepath.Dir(backup), 0700))
	catMust(t, os.WriteFile(backup, []byte("something else"), 0600))
	if r, _, e = openStartupArchive(ctx, cfg, false, false); !errors.Is(e, errUpgradeBackup) {
		t.Fatal(r, e)
	}
	assertUpgradeBytes(t, path, old)
	assertUpgradeBytes(t, backup, []byte("something else"))
	assertUpgradeBytes(t, media, []byte("synthetic archived bytes"))
}

// The process can end anywhere during the upgrade. The same version then
// finishes it, also when changed pages have already reached the file. Undoing
// them leaves other bytes in unused pages than the copy of the catalogue has.
func TestUpgradeReleased39Interrupted(t *testing.T) {
	ctx := t.Context()
	cfg, _, _, media := currentStartupFixture(t)
	r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	asReleased39(t, r)
	before := rows39(t, r)
	catMust(t, verifyUpgradeBackup(ctx, r, 40))
	path := filepath.Join(cfg.ConfigDir, catalogueName)
	old, e := os.ReadFile(path)
	catMust(t, e)
	conn, e := r.catalogue.db.Conn(ctx)
	catMust(t, e)
	for _, q := range []string{"PRAGMA cache_size=1", "PRAGMA cache_spill=1", "BEGIN IMMEDIATE", catalogueAdditions40, "CREATE TABLE spill(b BLOB)", "INSERT INTO spill VALUES(randomblob(4194304))"} {
		_, e = conn.ExecContext(ctx, q)
		catMust(t, e)
	}
	torn, e := os.ReadFile(path)
	catMust(t, e)
	journal, e := os.ReadFile(path + "-journal")
	catMust(t, e)
	_, e = conn.ExecContext(ctx, "ROLLBACK")
	catMust(t, e)
	catMust(t, conn.Close())
	catMust(t, r.Close())
	if bytes.Equal(torn[:min(len(torn), len(old))], old) || len(journal) < 512 {
		t.Fatal("the interrupted change did not reach the file")
	}
	catMust(t, os.WriteFile(path, torn, 0600))
	catMust(t, os.WriteFile(path+"-journal", journal, 0600))

	r, _, e = openStartupArchive(ctx, cfg, false, false)
	catMust(t, e)
	if r.catalogue.version != catalogueVersion || !bytes.Equal(rows39(t, r), before) {
		t.Fatal("rows changed by the interrupted upgrade")
	}
	catMust(t, r.Close())
	assertUpgradeBytes(t, filepath.Join(cfg.ConfigDir, "backups", "catalogue-v39-to-v40", catalogueName), old)
	assertUpgradeBytes(t, media, []byte("synthetic archived bytes"))
}

// The upgrade can be stored although the start ends with an error and without
// its log line. Only the directory of the old catalogue's copy shows that the
// upgrade may have begun, and the next start of the same version succeeds.
func TestUpgradeReleased39StoredButUnconfirmed(t *testing.T) {
	ctx := t.Context()
	cfg, _, _, media := currentStartupFixture(t)
	r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	asReleased39(t, r)
	before := rows39(t, r)
	checks := 0
	e = commitCatalogueTransition(ctx, r, 40, nil, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, catalogueAdditions40)
		return e
	}, func(context.Context, catalogueQuery) error {
		if checks++; checks > 1 {
			return errors.New("unreadable after the commit")
		}
		return nil
	})
	if !errors.Is(e, errCatalogueUncertain) || checks != 2 {
		t.Fatal(checks, e)
	}
	_ = r.Close()
	if _, e = os.Stat(filepath.Join(cfg.ConfigDir, "backups", "catalogue-v39-to-v40")); e != nil {
		t.Fatal(e)
	}
	r, _, e = openStartupArchive(ctx, cfg, false, false)
	catMust(t, e)
	defer r.Close()
	if r.catalogue.version != catalogueVersion || !bytes.Equal(rows39(t, r), before) {
		t.Fatal("rows changed by the unconfirmed upgrade")
	}
	assertUpgradeBytes(t, media, []byte("synthetic archived bytes"))
}

// A held episode is not downloaded again at every restart: the recorded
// revision of the checks shows that nothing new can be expected.
func TestHeldAssessmentSurvivesRestart(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	nativeIngestFixture(t, r, media, 1)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	junk := bytes.Repeat([]byte("not audio"), 1000)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, junk, "audio/mpeg"), nil
	})
	if e = ingestCatalogueEpisode(ctx, r, client, j); !errors.Is(e, errMediaHeld) {
		t.Fatal(e)
	}
	catalogueCount(t, r.catalogue, "media_assessments", 1)
	due := func() int {
		r.heldRetried.Clear() // a restart
		ids, _, e := startupRequalifications(ctx, r, testPodcastID)
		catMust(t, e)
		return len(ids)
	}
	if n := due(); n != 0 {
		t.Fatal("refused episode retried after a restart", n)
	}
	// Written by an earlier revision, or before assessments were recorded.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM media_assessments`); return e }))
	if n := due(); n != 1 {
		t.Fatal("episode of an earlier revision not retried", n)
	}
}

// What was noticed is stored with the episode and shown on its page, also for
// a delivered file.
func TestMediaFindingsRecordedNative(t *testing.T) {
	ctx := t.Context()
	raw, e := os.ReadFile("testdata/media/truncated.mp3")
	catMust(t, e)
	r, _, media := syntheticArchive(t)
	nativeIngestFixture(t, r, media, 1)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
	v, e := readEpisodeInspection(ctx, r.catalogue, testPodcastID, j.id, "")
	catMust(t, e)
	if v.Protection != "" || len(v.Findings) != 1 || v.Findings[0] != mediaFindingText[findingCutFrame] {
		t.Fatal(v.Protection, v.Findings)
	}
	// A private original with a result under the current checks is left alone.
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var n int
		if e := q.QueryRowContext(ctx, `SELECT count(*) FROM media_assessments WHERE episode_id=? AND rules=?`, j.id, mediaRules).Scan(&n); e != nil || n != 1 {
			t.Fatal("no assessment", n, e)
		}
		return nil
	}))
}

// A private original that the current checks refuse is examined once, not at
// every start.
func TestPromotionSweepRemembersRefusalNative(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	nativeIngestFixture(t, r, media, 1)
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	at := mp3FrameLength(raw[:4])
	damaged := bytes.Join([][]byte{bytes.Repeat(raw, 3), []byte("foreign"), raw[at:]}, nil)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(damaged), j))
	requirePrivateOriginal(t, r, j.id)
	next := func() bool {
		p := promotionSweep{before: time.Now().Add(time.Minute).UnixMilli()}
		v, ok := p.next(ctx, r.catalogue, time.Now())
		return ok && tryProtectedPromotion(ctx, r, v) == promotionExamined
	}
	for range 2 {
		if !next() || next() {
			t.Fatal("original without a repaired copy not examined exactly once")
		}
		requirePrivateOriginal(t, r, j.id)
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return exactlyOne(tx.Exec(`DELETE FROM delivery_copies WHERE outcome='ready'`))
		}))
	}
}

// A backup from before an update can be restored into the same installation as
// often as needed. The backup is the copy from before the upgrade then, so what
// is in the folder for such copies plays no part and stays as it is.
func TestRestoreBackupFromBeforeUpgrade(t *testing.T) {
	ctx := t.Context()
	a := newGrowingArchive(t, 2)
	a.fetch(t)
	asReleased39(t, a.r)
	backup := snapshotRecoveryCopy(t, a.r)
	catMust(t, a.r.Close())
	media := mediaFiles(t, a.cfg.MediaDir)
	folder := filepath.Join(a.cfg.ConfigDir, "backups", "catalogue-v39-to-v40")
	first := filepath.Join(folder, catalogueName)
	open := func() {
		t.Helper()
		r, _, e := openStartupArchive(ctx, a.cfg, false, false)
		catMust(t, e)
		if r.catalogue.version != catalogueVersion {
			t.Fatal("not upgraded", r.catalogue.version)
		}
		catalogueCount(t, r.catalogue, "episodes", 2)
		catMust(t, r.Close())
	}
	open() // the update
	for name, prepare := range map[string]func(){
		"the copy of the update": func() {},
		"another file":           func() { catMust(t, os.WriteFile(filepath.Join(folder, "note"), []byte("synthetic"), 0600)) },
		"something else":         func() { catMust(t, os.WriteFile(first, []byte("something else"), 0600)) },
		"only a journal": func() {
			catMust(t, os.Rename(first, filepath.Join(t.TempDir(), catalogueName)))
			catMust(t, os.WriteFile(first+"-journal", []byte("synthetic"), 0600))
		},
		"no folder": func() { catMust(t, os.RemoveAll(filepath.Dir(folder))) },
	} {
		t.Run(name, func(t *testing.T) {
			if _, e := os.Lstat(folder); errors.Is(e, os.ErrNotExist) {
				catMust(t, os.MkdirAll(folder, 0700))
			}
			prepare()
			before := mediaFiles(t, filepath.Join(a.cfg.ConfigDir))
			delete(before, filepath.Join(a.cfg.ConfigDir, catalogueName))
			catMust(t, os.Rename(filepath.Join(a.cfg.ConfigDir, catalogueName), filepath.Join(t.TempDir(), catalogueName)))
			catMust(t, restoreCatalogueSnapshot(ctx, a.cfg, backup, false, nil))
			open()
			after := mediaFiles(t, filepath.Join(a.cfg.ConfigDir))
			delete(after, filepath.Join(a.cfg.ConfigDir, catalogueName))
			if !maps.Equal(before, after) {
				t.Fatal("something else in the config directory changed")
			}
			if _, e := os.Lstat(folder); name == "no folder" && !errors.Is(e, os.ErrNotExist) {
				t.Fatal("a needless copy was made", e)
			}
		})
	}
	if !maps.Equal(media, mediaFiles(t, a.cfg.MediaDir)) {
		t.Fatal("a media file changed")
	}
}

// The copy from before an upgrade goes only into an empty folder. Otherwise
// nothing is written or upgraded. The copy gets its name when it is complete,
// so an interrupted start leaves an empty folder at most.
func TestUpgradeCopyNeedsEmptyFolder(t *testing.T) {
	ctx := t.Context()
	for _, other := range []string{"note", catalogueName + "-journal", catalogueName, ""} {
		t.Run("with "+other, func(t *testing.T) {
			a := newGrowingArchive(t, 1)
			a.fetch(t)
			asReleased39(t, a.r)
			catMust(t, a.r.Close())
			folder := filepath.Join(a.cfg.ConfigDir, "backups", "catalogue-v39-to-v40")
			catMust(t, os.MkdirAll(folder, 0700))
			if other != "" {
				catMust(t, os.WriteFile(filepath.Join(folder, other), []byte("synthetic"), 0600))
			}
			before := mediaFiles(t, a.cfg.ConfigDir)
			r, _, e := openStartupArchive(ctx, a.cfg, false, false)
			if other == "" {
				catMust(t, e)
				catMust(t, r.Close())
				return
			}
			if !errors.Is(e, errUpgradeBackup) || !maps.Equal(before, mediaFiles(t, a.cfg.ConfigDir)) {
				t.Fatal("not refused, or something was written:", e)
			}
			catMust(t, os.Rename(filepath.Join(folder, other), filepath.Join(t.TempDir(), "moved")))
			r, _, e = openStartupArchive(ctx, a.cfg, false, false)
			catMust(t, e)
			catMust(t, r.Close())
		})
	}
}

func TestUpgradeCopyIsWholeOrMissing(t *testing.T) {
	broken := errors.New("synthetic")
	for name, output := range map[string]func(*os.File, string, func(io.Writer) error) error{"unnamed": wholePrivateOutput, "named": namedPrivateOutput} {
		t.Run(name, func(t *testing.T) {
			dir, e := os.Open(privateTestDir(t, filepath.Join(t.TempDir(), "copy")))
			catMust(t, e)
			defer dir.Close()
			e = output(dir, "copy", func(w io.Writer) error {
				_, e := w.Write([]byte("part"))
				if name == "unnamed" && !emptyDirectory(dir) {
					t.Error("a part of the copy has its name")
				}
				return errors.Join(e, broken)
			})
			if !errors.Is(e, broken) || !emptyDirectory(dir) {
				t.Fatal("a part of the copy is left", e)
			}
			whole := func(w io.Writer) error { _, e := w.Write([]byte("whole")); return e }
			catMust(t, output(dir, "copy", whole))
			f, e := openRegularAt(dir, "copy", unix.O_RDONLY, 0)
			catMust(t, e)
			defer f.Close()
			if b, e := io.ReadAll(f); e != nil || string(b) != "whole" || !privateRegular(f) {
				t.Fatal("wrong copy", b, e)
			}
			if e = output(dir, "copy", func(w io.Writer) error { _, e := w.Write([]byte("other")); return e }); e == nil {
				t.Fatal("an existing file was replaced")
			}
			if b, e := os.ReadFile(filepath.Join(dir.Name(), "copy")); e != nil || string(b) != "whole" {
				t.Fatal("an existing file was changed", b, e)
			}
		})
	}
}
