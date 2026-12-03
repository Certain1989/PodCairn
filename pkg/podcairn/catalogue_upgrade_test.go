package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// Independent fixtures for the historical backup paths used in recovery
// tests. Do not derive expected paths using the implementation under test.
const (
	catalogueUpgradeBackup    = "catalogue-v2-to-v3"
	catalogueUpgradeBackupV4  = "catalogue-v3-to-v4"
	catalogueUpgradeBackupV5  = "catalogue-v4-to-v5"
	catalogueUpgradeBackupV6  = "catalogue-v5-to-v6"
	catalogueUpgradeBackupV10 = "catalogue-v9-to-v10"
)

func v2StartupFixture(t *testing.T) (Config, string, []byte, string) {
	t.Helper()
	ctx := context.Background()
	cfg := emptyStartupConfig(t)
	r, _, e := openStartupArchive(ctx, cfg, false, true)
	catMust(t, e)
	id := r.id
	catMust(t, r.catalogue.Close())
	r.catalogue = nil
	catMust(t, os.Remove(filepath.Join(cfg.ConfigDir, catalogueName)))
	r.catalogue, e = initCatalogueVersion(ctx, r.config, id, 2)
	catMust(t, e)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE archive SET state='active'`)
		return e
	}))
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(cfg.MediaDir, "Example"), 0750))
	media := filepath.Join(cfg.MediaDir, "Example", "retained.mp3")
	catMust(t, os.WriteFile(media, []byte("synthetic archived bytes"), 0640))
	catMust(t, r.Close())
	before, e := os.ReadFile(filepath.Join(cfg.ConfigDir, catalogueName))
	catMust(t, e)
	return cfg, id, before, media
}

func upgradeBackupPath(cfg Config) string {
	return filepath.Join(cfg.ConfigDir, "backups", catalogueUpgradeBackup, catalogueName)
}

func assertUpgradeBytes(t *testing.T, path string, expected []byte) {
	t.Helper()
	got, e := os.ReadFile(path)
	catMust(t, e)
	if !bytes.Equal(got, expected) {
		t.Fatal("bytes changed")
	}
}

func TestAutomaticCatalogueUpgradeStartup(t *testing.T) {
	ctx := context.Background()
	cfg, id, before, media := v2StartupFixture(t)
	original, e := os.Stat(media)
	catMust(t, e)
	// Observation/offline open must not run migrations implicitly.
	r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	if r.catalogue.version != 2 {
		t.Fatal("offline open upgraded")
	}
	if next, _, e := openStartupArchive(ctx, cfg, false, false); !errors.Is(e, errWriterBusy) {
		if next != nil {
			next.Close()
		}
		t.Fatal("second writer not refused", e)
	}
	catMust(t, r.Close())
	if _, e := os.Stat(upgradeBackupPath(cfg)); !os.IsNotExist(e) {
		t.Fatal("backup before startup")
	}
	// Invalid deployment config must not cause a schema migration.
	bad := cfg
	bad.PollInterval = 0
	bad.deploymentOverrides = map[string]bool{"POLL_INTERVAL": true}
	if r, _, e = openStartupArchive(ctx, bad, false, false); e == nil {
		r.Close()
		t.Fatal("invalid settings accepted")
	}
	assertUpgradeBytes(t, filepath.Join(cfg.ConfigDir, catalogueName), before)
	if _, e := os.Stat(upgradeBackupPath(cfg)); !os.IsNotExist(e) {
		t.Fatal("backup despite invalid settings")
	}
	for _, init := range []bool{false, true, false} {
		r, _, e = openStartupArchive(ctx, cfg, false, init)
		catMust(t, e)
		if r.id != id || r.catalogue.version != catalogueVersion {
			t.Fatal("wrong upgraded version/binding")
		}
		catalogueCount(t, r.catalogue, "episodes", 1)
		catalogueCount(t, r.catalogue, "deletion_intents", 0)
		catalogueCount(t, r.catalogue, "artwork_evidence", 0)
		catMust(t, r.catalogue.fullIntegrity(ctx))
		catMust(t, r.Close())
		assertUpgradeBytes(t, upgradeBackupPath(cfg), before)
		assertUpgradeBytes(t, media, []byte("synthetic archived bytes"))
		current, e := os.Stat(media)
		catMust(t, e)
		if !os.SameFile(original, current) {
			t.Fatal("media inode changed")
		}
	}
	for _, path := range []string{filepath.Dir(upgradeBackupPath(cfg)), filepath.Join(cfg.ConfigDir, "backups")} {
		st, e := os.Stat(path)
		catMust(t, e)
		if st.Mode().Perm() != 0700 {
			t.Fatal("backup directory not private")
		}
	}
	st, e := os.Stat(upgradeBackupPath(cfg))
	catMust(t, e)
	if st.Mode().Perm() != 0600 {
		t.Fatal("backup not private")
	}
	d, e := openAbsoluteDir(filepath.Dir(upgradeBackupPath(cfg)))
	catMust(t, e)
	defer d.Close()
	backup, e := openCatalogueMode(ctx, d, id, false, true)
	catMust(t, e)
	defer backup.Close()
	if backup.version != 2 {
		t.Fatal("backup version changed")
	}
	catMust(t, backup.fullIntegrity(ctx))
	catalogueCount(t, backup, "episodes", 1)
}

func TestAutomaticCatalogueUpgradeRollbackAndReuse(t *testing.T) {
	ctx := context.Background()
	cfg, id, before, media := v2StartupFixture(t)
	r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	// Real SQLite transactional DDL followed by an error; no schema change
	// must survive the failed transaction.
	if e = upgradeCatalogueStep(ctx, r, catalogueMigrationV3+`
SELECT * FROM nonexistent_migration_test_table;`); !errors.Is(e, errUpgradeSchema) {
		t.Fatal("expected rollback", e)
	}
	catMust(t, r.Close())
	assertUpgradeBytes(t, upgradeBackupPath(cfg), before)
	r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	if r.catalogue.version != 2 || r.id != id {
		t.Fatal("rollback lost catalogue version or binding")
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
	catMust(t, r.Close())
	old, e := os.Stat(upgradeBackupPath(cfg))
	catMust(t, e)
	r, _, e = openStartupArchive(ctx, cfg, false, false)
	catMust(t, e)
	if r.catalogue.version != catalogueVersion {
		t.Fatal("retry not upgraded")
	}
	catMust(t, r.Close())
	newInfo, e := os.Stat(upgradeBackupPath(cfg))
	catMust(t, e)
	if !os.SameFile(old, newInfo) {
		t.Fatal("retry replaced backup")
	}
	assertUpgradeBytes(t, upgradeBackupPath(cfg), before)
	assertUpgradeBytes(t, media, []byte("synthetic archived bytes"))
}

func TestAutomaticCatalogueUpgradeRefusesUnsafeBackupAndHold(t *testing.T) {
	ctx := context.Background()
	for _, scenario := range []string{"partial", "foreign", "symlink", "untrusted-staging"} {
		t.Run(scenario, func(t *testing.T) {
			cfg, _, before, media := v2StartupFixture(t)
			backup := upgradeBackupPath(cfg)
			var expectedErr = errUpgradeBackup
			var retained []byte
			switch scenario {
			case "partial":
				catMust(t, os.MkdirAll(filepath.Dir(backup), 0700))
				retained = []byte("interrupted backup")
				catMust(t, os.WriteFile(backup, retained, 0600))
			case "foreign":
				other, _, foreign, _ := v2StartupFixture(t)
				_ = other
				catMust(t, os.MkdirAll(filepath.Dir(backup), 0700))
				retained = foreign
				catMust(t, os.WriteFile(backup, retained, 0600))
			case "symlink":
				catMust(t, os.Symlink(t.TempDir(), filepath.Join(cfg.ConfigDir, "backups")))
			case "untrusted-staging":
				expectedErr = errUnsafePath
				catMust(t, os.Chmod(filepath.Join(cfg.MediaDir, archivePrivate, archiveStaging), 0755))
				catMust(t, os.WriteFile(filepath.Join(cfg.MediaDir, archivePrivate, archiveStaging, `unsafe\name`), []byte("held"), 0600))
			}
			if r, _, e := openStartupArchive(ctx, cfg, false, false); !errors.Is(e, expectedErr) {
				if r != nil {
					r.Close()
				}
				t.Fatal("unsafe upgrade not refused", e)
			}
			assertUpgradeBytes(t, filepath.Join(cfg.ConfigDir, catalogueName), before)
			assertUpgradeBytes(t, media, []byte("synthetic archived bytes"))
			if retained != nil {
				assertUpgradeBytes(t, backup, retained)
			}
			if scenario == "untrusted-staging" {
				assertUpgradeBytes(t, filepath.Join(cfg.MediaDir, archivePrivate, archiveStaging, `unsafe\name`), []byte("held"))
				catMust(t, os.Chmod(filepath.Join(cfg.MediaDir, archivePrivate, archiveStaging), 0700))
			}
			r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
			catMust(t, e)
			if r.catalogue.version != 2 {
				t.Fatal("refusal upgraded")
			}
			catMust(t, r.Close())
		})
	}
}

func TestAutomaticCatalogueUpgradeBackupRestore(t *testing.T) {
	ctx := context.Background()
	cfg, id, before, _ := v2StartupFixture(t)
	r, _, e := openStartupArchive(ctx, cfg, false, false)
	catMust(t, e)
	catMust(t, r.Close())
	base := t.TempDir()
	backup := privateTestDir(t, filepath.Join(base, "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	for _, logical := range []bool{false, true} {
		clone := emptyStartupConfig(t)
		catMust(t, restoreArchiveMode(ctx, clone, backup, false, logical))
		assertUpgradeBytes(t, upgradeBackupPath(clone), before)
		r, _, e := openStartupArchive(ctx, clone, false, false)
		catMust(t, e)
		if r.catalogue.version != catalogueVersion || r.id != id {
			t.Fatal("restored version/binding")
		}
		catalogueCount(t, r.catalogue, "episodes", 1)
		catalogueCount(t, r.catalogue, "deletion_intents", 0)
		catMust(t, r.Close())
		assertUpgradeBytes(t, upgradeBackupPath(clone), before)
		assertUpgradeBytes(t, filepath.Join(clone.MediaDir, "Example", "retained.mp3"), []byte("synthetic archived bytes"))
	}
}

func TestAutomaticCatalogueUpgradeRefusesInsufficientBackupBudget(t *testing.T) {
	ctx := context.Background()
	cfg, _, before, media := v2StartupFixture(t)
	// Hold the shared ledger mutex to simulate unavailable disk admission.
	// No disk filling or global capacity mutation is needed.
	sharedDisk.Lock()
	r, _, e := openStartupArchive(ctx, cfg, false, false)
	sharedDisk.Unlock()
	if r != nil {
		r.Close()
	}
	if !errors.Is(e, errUpgradeBackup) {
		t.Fatal("backup budget refusal", e)
	}
	assertUpgradeBytes(t, filepath.Join(cfg.ConfigDir, catalogueName), before)
	if _, e = os.Stat(upgradeBackupPath(cfg)); !os.IsNotExist(e) {
		t.Fatal("backup written without admission")
	}
	assertUpgradeBytes(t, media, []byte("synthetic archived bytes"))
	r, _, e = openStartupArchive(ctx, cfg, false, false)
	catMust(t, e)
	defer r.Close()
	if r.catalogue.version != catalogueVersion {
		t.Fatal("retry after budget admission")
	}
	assertUpgradeBytes(t, upgradeBackupPath(cfg), before)
}

func TestCatalogueV4RollbackAndRetry(t *testing.T) {
	ctx := context.Background()
	cfg, id, _, media := v2StartupFixture(t)
	r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	catMust(t, upgradeCatalogueStep(ctx, r, catalogueMigrationV3))
	catMust(t, r.Close())
	path := filepath.Join(cfg.ConfigDir, catalogueName)
	before, e := os.ReadFile(path)
	catMust(t, e)
	original, e := os.Stat(media)
	catMust(t, e)
	r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	if r.catalogue.version != 3 {
		t.Fatal("not v3")
	}
	if e = upgradeCatalogueStep(ctx, r, catalogueMigrationV4+"\nSELECT * FROM nonexistent_migration_test_table;"); !errors.Is(e, errUpgradeSchema) {
		t.Fatal("expected v4 rollback", e)
	}
	catMust(t, r.Close())
	backup := filepath.Join(cfg.ConfigDir, "backups", catalogueUpgradeBackupV4, catalogueName)
	assertUpgradeBytes(t, backup, before)
	info, e := os.Stat(backup)
	catMust(t, e)
	r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	if r.catalogue.version != 3 || r.id != id {
		t.Fatal("v3 rollback changed identity")
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
	catMust(t, r.Close())
	r, _, e = openStartupArchive(ctx, cfg, false, false)
	catMust(t, e)
	if r.catalogue.version != catalogueVersion || r.id != id {
		t.Fatal("v4 retry failed")
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
	catalogueCount(t, r.catalogue, "rss_grants", 0)
	catalogueCount(t, r.catalogue, "episodes", 1)
	catMust(t, r.Close())
	assertUpgradeBytes(t, backup, before)
	after, e := os.Stat(backup)
	catMust(t, e)
	if !os.SameFile(info, after) {
		t.Fatal("backup replaced")
	}
	after, e = os.Stat(media)
	catMust(t, e)
	if !os.SameFile(original, after) {
		t.Fatal("media replaced")
	}
	assertUpgradeBytes(t, media, []byte("synthetic archived bytes"))
}

func TestRecoveryUpgradeStaleStagingHold(t *testing.T) {
	ctx := context.Background()
	cfg, _, _, media := v2StartupFixture(t)
	r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`INSERT INTO staging_holds VALUES('absent','unknown-scratch')`)
		return e
	}))
	catMust(t, r.Close())
	before, e := os.ReadFile(filepath.Join(cfg.ConfigDir, catalogueName))
	catMust(t, e)
	r, _, e = openStartupArchive(ctx, cfg, false, false)
	catMust(t, e)
	defer r.Close()
	catalogueCount(t, r.catalogue, "staging_holds", 1)
	catMust(t, inventoryStagingHolds(ctx, r))
	catalogueCount(t, r.catalogue, "staging_holds", 0)
	assertUpgradeBytes(t, upgradeBackupPath(cfg), before)
	assertUpgradeBytes(t, media, []byte("synthetic archived bytes"))
}

// Unknown entries are evidence, not journal authority. Both previously
// recorded and newly observed names must survive catalogue-only migration.
func TestUpgradeUnknownScratchScoped(t *testing.T) {
	ctx := context.Background()
	for _, version := range []int{2, 3, 4} {
		for _, recorded := range []bool{false, true} {
			t.Run(fmt.Sprintf("v%d/recorded=%t", version, recorded), func(t *testing.T) {
				cfg, _, _, media := v2StartupFixture(t)
				r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
				catMust(t, e)
				if version >= 3 {
					catMust(t, upgradeCatalogueStep(ctx, r, catalogueMigrationV3))
				}
				if version >= 4 {
					catMust(t, upgradeCatalogueStep(ctx, r, catalogueMigrationV4))
				}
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
				before, e := os.ReadFile(filepath.Join(cfg.ConfigDir, catalogueName))
				catMust(t, e)
				r, _, e = openStartupArchive(ctx, cfg, false, false)
				catMust(t, e)
				defer r.Close()
				if r.catalogue.version != catalogueVersion {
					t.Fatal("not upgraded")
				}
				if version < 4 {
					backup := catalogueUpgradeBackupV4
					if version == 2 {
						backup = catalogueUpgradeBackup
					}
					assertUpgradeBytes(t, filepath.Join(cfg.ConfigDir, "backups", backup, catalogueName), before)
					catalogueCount(t, r.catalogue, "staging_holds", 1)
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
}
