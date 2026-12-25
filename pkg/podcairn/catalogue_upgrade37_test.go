package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// asReleased36 turns an archive into the one that 2.0.0-beta.3 would have
// written. The exact released schema is checked, not assumed.
func asReleased36(t *testing.T, r *archiveRoots) {
	t.Helper()
	ctx := t.Context()
	want, e := expectedSchemaDigest(ctx, 36)
	catMust(t, e)
	catMust(t, r.catalogue.writeValidated(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`DROP TABLE publisher_item_facts; DROP TABLE server_answers; DROP TABLE acknowledged_problems; DROP TABLE companion_version_policy; DROP TABLE unused_locators; DROP TABLE picture_checks; DROP TABLE delivery_copies; DROP TABLE feed_absences; DROP TABLE media_receipts; DROP TABLE media_findings; DROP TABLE media_assessments; DROP TRIGGER immutable_deletion_file; DROP TRIGGER immutable_deletion_intent; DROP TABLE repair_alternate_sources; DROP TABLE intents; PRAGMA user_version=36`); e != nil {
			return e
		}
		for _, name := range []string{"immutable_deletion_file", "immutable_deletion_intent"} {
			start := strings.Index(catalogueBaseline, "CREATE TRIGGER "+name+" ")
			sql := catalogueBaseline[start:]
			if _, e := tx.Exec(sql[:strings.Index(sql, "END;")+4]); e != nil {
				return e
			}
		}
		for _, name := range []string{`CREATE TABLE "intents" (`, "CREATE TABLE repair_alternate_sources (", "CREATE INDEX repair_preview_expiry ", "CREATE INDEX intents_restore_review "} {
			start := strings.Index(catalogueBaseline, name)
			sql := catalogueBaseline[start:]
			end := ";\n"
			if strings.HasPrefix(name, "CREATE TABLE") {
				end = "\n) STRICT;"
			}
			if _, e := tx.Exec(sql[:strings.Index(sql, end)+len(end)]); e != nil {
				return e
			}
		}
		return nil
	}, func(ctx context.Context, q catalogueQuery) error {
		return validateCatalogueStructure(ctx, q, r.id, false, true, 36, want)
	}))
	r.catalogue.version = 36
	catMust(t, r.catalogue.validate(ctx, false))
}

func rows36(t *testing.T, r *archiveRoots) []byte {
	t.Helper()
	var b bytes.Buffer
	catMust(t, r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		_, e := exportLogicalRows(t.Context(), q, &b, catalogueLogicalTables(36))
		return e
	}))
	return b.Bytes()
}

// An archive of beta 3 opens after the update with every row and file, and
// stays usable: also after a restart, and from its own backups.
func TestUpgradeReleased36(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	cfg := remapConfig(config, media, "shared")
	fixture := remapFixture(t, r, cfg)
	asReleased36(t, r)
	before := rows36(t, r)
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
		if r.catalogue.version != catalogueVersion || !bytes.Equal(rows36(t, r), before) {
			t.Fatal("rows changed by the upgrade")
		}
		catMust(t, r.Close())
	}
	assertUpgradeBytes(t, filepath.Join(config, "backups", "catalogue-v36-to-v37", catalogueName), old)
	assertUpgradeBytes(t, filepath.Join(media, fixture.Audio), audio)
	r, _, e = openStartupArchive(ctx, cfg, false, false)
	catMust(t, e)
	writeAssessment := func(r *archiveRoots) {
		t.Helper()
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.Exec(`INSERT INTO media_assessments(episode_id,rules,first_at,assessed_at) SELECT episode_id,1,1,1 FROM episodes; INSERT INTO media_findings SELECT episode_id,'cut-last-frame' FROM media_assessments`)
			return e
		}))
	}
	writeAssessment(r)
	if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE media_findings SET finding='invented'`)
		return e
	}); !errors.Is(e, errCatalogue) {
		t.Fatal("unknown finding accepted", e)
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
		writeAssessment(r)
		catMust(t, r.Close())
		assertUpgradeBytes(t, filepath.Join(target.MediaDir, fixture.Audio), audio)
	}
}

// The table of unfinished work is made anew. Neither its rows nor the only ones
// that refer to them may go with the old table.
func TestUpgradeReleased36KeepsUnfinishedWork(t *testing.T) {
	ctx := t.Context()
	r, _, _, _, _ := missingRepairFixture(t)
	defer r.Close()
	asReleased36(t, r)
	hash := func(s string) string { return strings.Repeat(s, 64) }
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`INSERT INTO intents(txn_id,episode_id,kind,phase,source_generation,generation,staged_basename,final_name,expected_old_sha256,expected_old_size,expected_old_origin,reserved_bytes,repair_mode,repair_source_kind,repair_source_ref,repair_authority,target_dir_mount,target_dir_device,target_dir_inode,old_mount,old_device,old_inode,damaged_sha256,damaged_size,held_reason)
			SELECT ?,episode_id,'repair','repair_preview',0,0,'synthetic.mp3',exact_name,?,5,'acquired_final',10,'damaged-exact','upstream',?,'local:1','1','2','3','1','2','4',?,4,'synthetic-hold' FROM path_claims WHERE reason='owned' AND episode_id IS NOT NULL`, strings.Repeat("a", 32), hash("b"), hash("c"), hash("d")); e != nil {
			return e
		}
		_, e := tx.Exec(`INSERT INTO repair_alternate_sources VALUES(?,'https://media.invalid/other',7)`, strings.Repeat("a", 32))
		return e
	}))
	// Another table that refers to it would need the same care.
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var children string
		if e := q.QueryRowContext(ctx, `SELECT group_concat(m.name) FROM sqlite_schema m JOIN pragma_foreign_key_list(m.name) f WHERE m.type='table' AND f."table"='intents'`).Scan(&children); e != nil || children != "repair_alternate_sources" {
			t.Fatal(children, e)
		}
		return nil
	}))
	before := rows36(t, r)
	catMust(t, upgradeCatalogue37(ctx, r))
	if !bytes.Equal(rows36(t, r), before) {
		t.Fatal("rows changed by the upgrade")
	}
	catalogueCount(t, r.catalogue, "intents", 1)
	catalogueCount(t, r.catalogue, "repair_alternate_sources", 1)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM intents`); return e }))
	catalogueCount(t, r.catalogue, "repair_alternate_sources", 0)
}

// The first write of an upgraded archive happens in the process that upgraded
// it, not only after another restart.
func TestUpgradeReleased36WritableAtOnce(t *testing.T) {
	ctx := t.Context()
	cfg, _, _, media := currentStartupFixture(t)
	r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	asReleased36(t, r)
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
func TestUpgradeReleased36Refused(t *testing.T) {
	ctx := t.Context()
	cfg, _, _, media := currentStartupFixture(t)
	r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	asReleased36(t, r)
	catMust(t, r.Close())
	path := filepath.Join(cfg.ConfigDir, catalogueName)
	old, e := os.ReadFile(path)
	catMust(t, e)
	backup := filepath.Join(cfg.ConfigDir, "backups", "catalogue-v36-to-v37", catalogueName)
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
func TestUpgradeReleased36Interrupted(t *testing.T) {
	ctx := t.Context()
	cfg, _, _, media := currentStartupFixture(t)
	r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	asReleased36(t, r)
	before := rows36(t, r)
	catMust(t, verifyUpgradeBackup(ctx, r, 37))
	path := filepath.Join(cfg.ConfigDir, catalogueName)
	old, e := os.ReadFile(path)
	catMust(t, e)
	conn, e := r.catalogue.db.Conn(ctx)
	catMust(t, e)
	for _, q := range []string{"PRAGMA cache_size=1", "PRAGMA cache_spill=1", "BEGIN IMMEDIATE", catalogueAdditions37, "CREATE TABLE spill(b BLOB)", "INSERT INTO spill VALUES(randomblob(4194304))"} {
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
	if r.catalogue.version != catalogueVersion || !bytes.Equal(rows36(t, r), before) {
		t.Fatal("rows changed by the interrupted upgrade")
	}
	catMust(t, r.Close())
	assertUpgradeBytes(t, filepath.Join(cfg.ConfigDir, "backups", "catalogue-v36-to-v37", catalogueName), old)
	assertUpgradeBytes(t, media, []byte("synthetic archived bytes"))
}

// The upgrade can be stored although the start ends with an error and without
// its log line. Only the directory of the old catalogue's copy shows that the
// upgrade may have begun, and the next start of the same version succeeds.
func TestUpgradeReleased36StoredButUnconfirmed(t *testing.T) {
	ctx := t.Context()
	cfg, _, _, media := currentStartupFixture(t)
	r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	asReleased36(t, r)
	before := rows36(t, r)
	checks := 0
	e = commitCatalogueTransition(ctx, r, 37, nil, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, catalogueAdditions37)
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
	if _, e = os.Stat(filepath.Join(cfg.ConfigDir, "backups", "catalogue-v36-to-v37")); e != nil {
		t.Fatal(e)
	}
	r, _, e = openStartupArchive(ctx, cfg, false, false)
	catMust(t, e)
	defer r.Close()
	if r.catalogue.version != catalogueVersion || !bytes.Equal(rows36(t, r), before) {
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
