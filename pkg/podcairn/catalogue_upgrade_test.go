package podcairn

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func currentStartupFixture(t *testing.T) (Config, string, []byte, string) {
	t.Helper()
	ctx := t.Context()
	cfg := emptyStartupConfig(t)
	r, _, e := openStartupArchive(ctx, cfg, false, true)
	catMust(t, e)
	id := r.id
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(cfg.MediaDir, "Example"), 0750))
	media := filepath.Join(cfg.MediaDir, "Example", "retained.mp3")
	catMust(t, os.WriteFile(media, []byte("synthetic archived bytes"), 0640))
	catMust(t, r.Close())
	before, e := os.ReadFile(filepath.Join(cfg.ConfigDir, catalogueName))
	catMust(t, e)
	return cfg, id, before, media
}

func assertUpgradeBytes(t *testing.T, path string, expected []byte) {
	t.Helper()
	got, e := os.ReadFile(path)
	catMust(t, e)
	if !bytes.Equal(got, expected) {
		t.Fatal("bytes changed")
	}
}

func TestRestartStaleStagingHold(t *testing.T) {
	ctx := t.Context()
	cfg, _, _, media := currentStartupFixture(t)
	r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`INSERT INTO staging_holds VALUES('absent','unknown-scratch')`)
		return e
	}))
	catMust(t, r.Close())
	r, _, e = openStartupArchive(ctx, cfg, false, false)
	catMust(t, e)
	defer r.Close()
	catalogueCount(t, r.catalogue, "staging_holds", 1)
	catMust(t, inventoryStagingHolds(ctx, r))
	catalogueCount(t, r.catalogue, "staging_holds", 0)
	assertUpgradeBytes(t, media, []byte("synthetic archived bytes"))
}

func TestRestartUnknownScratchScoped(t *testing.T) {
	ctx := t.Context()
	for _, recorded := range []bool{false, true} {
		t.Run(fmt.Sprintf("recorded=%t", recorded), func(t *testing.T) {
			cfg, _, _, media := currentStartupFixture(t)
			r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
			catMust(t, e)
			stage := filepath.Join(cfg.MediaDir, archivePrivate, archiveStaging, "unknown-synthetic")
			reserve := filepath.Join(cfg.MediaDir, archivePrivate, archiveRecovery, "retained-synthetic")
			catMust(t, os.WriteFile(stage, []byte("unowned scratch bytes"), 0600))
			catMust(t, os.WriteFile(reserve, []byte("unowned recovery bytes"), 0600))
			beforeStage, e := os.Stat(stage)
			catMust(t, e)
			beforeReserve, e := os.Stat(reserve)
			catMust(t, e)
			if recorded {
				catMust(t, recoverAcquisitions(ctx, r))
				catalogueCount(t, r.catalogue, "staging_holds", 1)
			}
			catMust(t, r.Close())
			r, _, e = openStartupArchive(ctx, cfg, false, false)
			catMust(t, e)
			defer r.Close()
			if r.catalogue.version != catalogueVersion {
				t.Fatal("not upgraded")
			}
			for range 2 {
				catMust(t, recoverAcquisitions(ctx, r))
				catalogueCount(t, r.catalogue, "staging_holds", 1)
				catalogueCount(t, r.catalogue, "intents", 0)
			}
			assertUpgradeBytes(t, stage, []byte("unowned scratch bytes"))
			assertUpgradeBytes(t, reserve, []byte("unowned recovery bytes"))
			assertUpgradeBytes(t, media, []byte("synthetic archived bytes"))
			afterStage, e := os.Stat(stage)
			catMust(t, e)
			afterReserve, e := os.Stat(reserve)
			catMust(t, e)
			if !os.SameFile(beforeStage, afterStage) || !os.SameFile(beforeReserve, afterReserve) {
				t.Fatal("unknown object replaced")
			}
			catMust(t, os.Remove(stage))
			catMust(t, recoverAcquisitions(ctx, r))
			catalogueCount(t, r.catalogue, "staging_holds", 0)
			assertUpgradeBytes(t, reserve, []byte("unowned recovery bytes"))
		})
	}
}

// A version field is not a schema proof. These deliberately mismatched
// synthetic files test refusal before SQLite opens or replays their journal.
func TestCatalogueUnsupportedVersionRefused(t *testing.T) {
	ctx := t.Context()
	for _, version := range []int{0, 2, 17, 18, 19, 20, 21, 27, catalogueVersion + 1} {
		for _, journal := range []bool{false, true} {
			t.Run(fmt.Sprintf("v%d/journal=%t", version, journal), func(t *testing.T) {
				cfg, _, _, media := currentStartupFixture(t)
				path := filepath.Join(cfg.ConfigDir, catalogueName)
				f, e := os.OpenFile(path, os.O_RDWR, 0)
				catMust(t, e)
				var raw [4]byte
				binary.BigEndian.PutUint32(raw[:], uint32(version))
				_, e = f.WriteAt(raw[:], 60)
				catMust(t, e)
				catMust(t, f.Sync())
				catMust(t, f.Close())
				before, e := os.ReadFile(path)
				catMust(t, e)
				jp := path + "-journal"
				j := []byte("synthetic ambiguous journal")
				if journal {
					catMust(t, os.WriteFile(jp, j, 0600))
				}
				for _, init := range []bool{false, true} {
					r, _, e := openStartupArchive(ctx, cfg, false, init)
					if r != nil {
						r.Close()
					}
					if !errors.Is(e, errCatalogue) {
						t.Fatalf("unsupported version accepted: %v", e)
					}
					assertUpgradeBytes(t, path, before)
					assertUpgradeBytes(t, media, []byte("synthetic archived bytes"))
					if journal {
						assertUpgradeBytes(t, jp, j)
					}
					if _, e = os.Stat(filepath.Join(cfg.ConfigDir, "backups")); !os.IsNotExist(e) {
						t.Fatal("unsupported catalogue created backups", e)
					}
				}
			})
		}
	}
}

// Test fixture only: check that neither reserved namespace was populated.
func upgradeScratchEmpty(r *archiveRoots) bool {
	for _, name := range []string{archiveStaging, archiveRecovery} {
		d, e := openChildDir(r.private, name)
		if e != nil {
			return false
		}
		var before, after unix.Stat_t
		ok := unix.Fstat(int(d.Fd()), &before) == nil && emptyDir(d) && unix.Fstat(int(d.Fd()), &after) == nil && statStable(before, after)
		if d.Close() != nil || !ok {
			return false
		}
	}
	return true
}

func TestCatalogueV29VerificationCursorUpgrade(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	catMust(t, r.catalogue.Close())
	catMust(t, os.Remove(filepath.Join(anchorDir(r.config), catalogueName)))
	c, err := initCatalogueVersion(ctx, r.config, r.id, r.permissions, 29)
	catMust(t, err)
	r.catalogue = c
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `UPDATE archive SET state='active' WHERE singleton=1`)
		return e
	}))
	seedCatalogue(t, c)
	const cursor = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, `UPDATE archive SET verification_started=1767225600000,verification_cursor=? WHERE singleton=1`, cursor); e != nil {
			return e
		}
		_, e := tx.ExecContext(ctx, `INSERT INTO companion_verification_schedule VALUES(1,1)`)
		return e
	}))
	catMust(t, upgradeLockedCatalogue(ctx, r))
	if c.version != 30 {
		t.Fatalf("upgrade version=%d", c.version)
	}
	var gotCursor, coverPodcast, coverClaim, companion string
	var class, wrapped, legacySchedule int
	var started int64
	catMust(t, c.read(ctx, func(q *sql.Conn) error {
		if e := q.QueryRowContext(ctx, `SELECT verification_started,verification_cursor,verification_class,verification_wrapped,verification_cover_podcast_cursor,verification_cover_claim_cursor,verification_companion_cursor FROM archive`).Scan(&started, &gotCursor, &class, &wrapped, &coverPodcast, &coverClaim, &companion); e != nil {
			return e
		}
		return q.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE type='table' AND name='companion_verification_schedule'`).Scan(&legacySchedule)
	}))
	catMust(t, c.read(ctx, func(q *sql.Conn) error {
		var podcasts, episodes int
		if e := q.QueryRowContext(ctx, `SELECT count(*) FROM podcasts`).Scan(&podcasts); e != nil {
			return e
		}
		if e := q.QueryRowContext(ctx, `SELECT count(*) FROM episodes`).Scan(&episodes); e != nil {
			return e
		}
		if podcasts != 1 || episodes != 1 {
			t.Fatalf("v29 rows not preserved: podcasts=%d episodes=%d", podcasts, episodes)
		}
		return nil
	}))
	if started != 1767225600000 || gotCursor != cursor || class != verificationClassCompanion || wrapped != 0 || coverPodcast != "" || coverClaim != "" || companion != "" || legacySchedule != 0 {
		t.Fatalf("upgrade state lost or obsolete scheduler remains: start=%d audio=%q class=%d wrapped=%d cover=%q/%q companion=%q legacy_schedule=%d", started, gotCursor, class, wrapped, coverPodcast, coverClaim, companion, legacySchedule)
	}
}
