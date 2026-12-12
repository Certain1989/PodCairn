package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func restoreArchive(ctx context.Context, cfg Config, dir string, requireMount bool) error {
	return restoreArchiveMode(ctx, cfg, dir, requireMount, false)
}
func restoreArchiveMode(ctx context.Context, cfg Config, dir string, requireMount, logical bool) error {
	return restoreArchiveWithFault(ctx, cfg, dir, requireMount, logical, nil)
}
func restoreArchiveWithFault(ctx context.Context, cfg Config, dir string, requireMount, logical bool, fault acquisitionFault) error {
	return restoreArchiveWithOptions(ctx, cfg, dir, archiveRestoreOptions{requireMount: requireMount, logical: logical}, fault)
}

func privateTestDir(t *testing.T, p string) string {
	t.Helper()
	catMust(t, os.Mkdir(p, 0700))
	return p
}
func testRestoreMediaDir(t *testing.T, path, profile string) string {
	t.Helper()
	mode := os.FileMode(sharedDirMode)
	if profile == "private" {
		mode = privateDirMode
	}
	catMust(t, os.Mkdir(path, mode))
	catMust(t, os.Chmod(path, mode))
	return path
}
func TestLogicalCatalogueRoundtrip(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, editCatalogueMeta(ctx, r, testPodcastID, func(m *PodcastMeta) bool { return m.addRule("synthetic-rule") }))
	before, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	var buf, again bytes.Buffer
	catMust(t, exportLogical(ctx, r.catalogue, &buf))
	d, e := openAbsoluteDir(privateTestDir(t, filepath.Join(t.TempDir(), "restore")))
	catMust(t, e)
	defer d.Close()
	c, e := initCatalogue(ctx, d, r.id, r.permissions)
	catMust(t, e)
	defer c.Close()
	catMust(t, importLogical(ctx, c, bytes.NewReader(buf.Bytes())))
	after, e := loadCatalogueMeta(ctx, c, testPodcastID)
	catMust(t, e)
	if len(after.RuleIDs) != 1 || after.RuleIDs[0] != before.RuleIDs[0] || after.SkipPatterns[0] != "synthetic-rule" {
		t.Fatal("logical restore lost rule identity")
	}
	catMust(t, exportLogical(ctx, c, &again))
	if !bytes.Equal(buf.Bytes(), again.Bytes()) {
		t.Fatal("logical roundtrip differs")
	}
}
func TestBackupRestoreArchive(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0700))
	catMust(t, os.WriteFile(filepath.Join(media, "Example", "unknown"), []byte("fixture"), 0600))
	catMust(t, os.Link(filepath.Join(media, "Example", "unknown"), filepath.Join(media, "Example", "alias")))
	catMust(t, r.Close())
	base := t.TempDir()
	backup := privateTestDir(t, filepath.Join(base, "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	cfg.ConfigDir = privateTestDir(t, filepath.Join(base, "config"))
	cfg.MediaDir = testRestoreMediaDir(t, filepath.Join(base, "media"), cfg.MediaPermissionProfile)
	catMust(t, restoreArchive(ctx, cfg, backup, false))
	rest, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	defer rest.Close()
	catalogueCount(t, rest.catalogue, "episodes", 1)
	a, e := os.Stat(filepath.Join(cfg.MediaDir, "Example", "unknown"))
	catMust(t, e)
	b, e := os.Stat(filepath.Join(cfg.MediaDir, "Example", "alias"))
	catMust(t, e)
	if !os.SameFile(a, b) {
		t.Fatal("alias lost")
	}
}

func TestBackupHealthReportBoundToVerifiedCopy(t *testing.T) {
	ctx := t.Context()
	makeArchive := func(t *testing.T) (*archiveRoots, Config, string, string) {
		t.Helper()
		r, config, media := syntheticArchive(t)
		cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
		id := seedAcquisition(t, r, media)
		_ = syntheticPrepared(t, r, id)
		catMust(t, finishAcquisition(ctx, r, id, nil))
		base := t.TempDir()
		return r, cfg, privateTestDir(t, filepath.Join(base, "bundle")), privateTestDir(t, filepath.Join(base, "reports"))
	}
	t.Run("report binds exact copy and states baseline match", func(t *testing.T) {
		r, cfg, bundle, reports := makeArchive(t)
		archiveID := r.id
		catMust(t, r.Close())
		reportPath := filepath.Join(reports, "health.json")
		catMust(t, backupArchiveCore(ctx, cfg, bundle, false, reportPath))
		var report backupHealthReport
		raw, err := os.ReadFile(reportPath)
		catMust(t, err)
		catMust(t, json.Unmarshal(raw, &report))
		if report.Format != "backup-health/v1" || report.CopyResult != "verified" || report.BundleVersion != backupBundleVersion || report.ArchiveID != archiveID || report.BundleManifestSHA256 == "" {
			t.Fatalf("report not bound to completed copy: %+v", report)
		}
		audio := report.BaselineCoverage["audio"]
		if audio.Expected != 1 || audio.Matched != 1 || audio.Missing != 0 || audio.Mismatch != 0 || audio.Unknown != 0 {
			t.Fatalf("unexpected audio coverage: %+v", audio)
		}
		info, err := os.Stat(reportPath)
		catMust(t, err)
		if info.Mode().Perm() != 0600 {
			t.Fatalf("health report mode=%#o", info.Mode().Perm())
		}
		backup, err := openAbsoluteDir(bundle)
		catMust(t, err)
		defer backup.Close()
		manifest, err := readBackup(ctx, backup)
		catMust(t, err)
		digest, err := backupManifestSHA256(ctx, backup)
		catMust(t, err)
		if digest != report.BundleManifestSHA256 || manifest.LogicalSHA256 != report.LogicalSHA256 {
			t.Fatal("health report binding differs from verified bundle")
		}
		manifest.close()
	})
	t.Run("report failure does not invalidate faithful copy", func(t *testing.T) {
		r, cfg, bundle, reports := makeArchive(t)
		catMust(t, r.Close())
		_ = reports
		reportPath := bundle + ".health.json"
		catMust(t, os.WriteFile(reportPath, []byte("preserve"), 0600))
		copyComplete, err := backupArchiveWithResult(ctx, cfg, bundle, false)
		if !copyComplete {
			t.Fatal("health report failure incorrectly invalidated completed copy")
		}
		if !errors.Is(err, errBackupHealthReport) {
			t.Fatalf("report refusal error=%v", err)
		}
		if got, e := os.ReadFile(reportPath); e != nil || string(got) != "preserve" {
			t.Fatal("existing report was overwritten", e)
		}
		backup, e := openAbsoluteDir(bundle)
		catMust(t, e)
		defer backup.Close()
		manifest, e := readBackup(ctx, backup)
		catMust(t, e)
		manifest.close()
	})
}

func TestBackupOptionalHealthProjectionFailurePreservesCopy(t *testing.T) {
	ctx := t.Context()
	makeBundle := func(t *testing.T) (Config, string) {
		t.Helper()
		r, config, media := syntheticArchive(t)
		cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
		id := seedAcquisition(t, r, media)
		_ = syntheticPrepared(t, r, id)
		catMust(t, finishAcquisition(ctx, r, id, nil))
		catMust(t, r.Close())
		return cfg, privateTestDir(t, filepath.Join(t.TempDir(), "bundle"))
	}
	t.Run("projection not requested", func(t *testing.T) {
		cfg, bundle := makeBundle(t)
		called := false
		err := backupArchiveCoreWithHealthCoverage(ctx, cfg, bundle, false, "", func(context.Context, *archiveRoots, treeInventory) (map[string]backupHealthCounts, error) {
			called = true
			return nil, errors.New("unexpected optional projection")
		})
		catMust(t, err)
		if called {
			t.Fatal("unrequested health projection ran")
		}
		verifyCompletedTestBackup(t, bundle)
	})
	t.Run("safe optional projection failure retains verified copy", func(t *testing.T) {
		cfg, bundle := makeBundle(t)
		projectionErr := errors.Join(errBackupHealthProjection, errors.New("injected projection failure"))
		copyComplete, err := backupArchiveWithHealthCoverageResult(ctx, cfg, bundle, false, func(context.Context, *archiveRoots, treeInventory) (map[string]backupHealthCounts, error) {
			return nil, projectionErr
		})
		if !copyComplete || !errors.Is(err, errBackupHealthReport) || !errors.Is(err, projectionErr) {
			t.Fatalf("copyComplete=%t error=%v", copyComplete, err)
		}
		verifyCompletedTestBackup(t, bundle)
	})
	t.Run("catalogue uncertainty still refuses copy", func(t *testing.T) {
		cfg, bundle := makeBundle(t)
		copyComplete, err := backupArchiveWithHealthCoverageResult(ctx, cfg, bundle, false, func(context.Context, *archiveRoots, treeInventory) (map[string]backupHealthCounts, error) {
			return nil, errCatalogueUncertain
		})
		if copyComplete || !errors.Is(err, errCatalogueUncertain) {
			t.Fatalf("copyComplete=%t error=%v", copyComplete, err)
		}
		entries, readErr := os.ReadDir(bundle)
		catMust(t, readErr)
		if len(entries) != 0 {
			t.Fatalf("uncertain catalogue left a partial bundle: %v", entries)
		}
	})
}

func verifyCompletedTestBackup(t *testing.T, path string) {
	t.Helper()
	dir, err := openAbsoluteDir(path)
	catMust(t, err)
	defer dir.Close()
	manifest, err := readBackup(t.Context(), dir)
	catMust(t, err)
	manifest.close()
}

func TestBackupHealthReportPreservesFaithfulDegradedCopy(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
	id := seedAcquisition(t, r, media)
	_ = syntheticPrepared(t, r, id)
	catMust(t, finishAcquisition(ctx, r, id, nil))
	target, err := loadVerificationTarget(ctx, r.catalogue, testPodcastID, testEpisodeID)
	catMust(t, err)
	mediaPath := filepath.Join(media, target.folder, target.name)
	catMust(t, r.Close())
	catMust(t, os.Remove(mediaPath))
	base := t.TempDir()
	bundle := privateTestDir(t, filepath.Join(base, "bundle"))
	reportPath := filepath.Join(privateTestDir(t, filepath.Join(base, "reports")), "health.json")
	catMust(t, backupArchiveCore(ctx, cfg, bundle, false, reportPath))
	var report backupHealthReport
	raw, err := os.ReadFile(reportPath)
	catMust(t, err)
	catMust(t, json.Unmarshal(raw, &report))
	audio := report.BaselineCoverage["audio"]
	if report.CopyResult != "verified" || audio.Expected != 1 || audio.Missing != 1 || audio.Matched != 0 {
		t.Fatalf("degraded inventory was not faithfully reported with the completed copy: result=%s coverage=%+v", report.CopyResult, audio)
	}
	restoreCfg := cfg
	restoreCfg.ConfigDir = privateTestDir(t, filepath.Join(base, "restored-config"))
	restoreCfg.MediaDir = testRestoreMediaDir(t, filepath.Join(base, "restored-media"), cfg.MediaPermissionProfile)
	catMust(t, restoreArchive(ctx, restoreCfg, bundle, false))
	restored, err := acquireArchiveRoots(ctx, restoreCfg.ConfigDir, restoreCfg.MediaDir, false)
	catMust(t, err)
	defer restored.Close()
	_, _, err = verifyCatalogueEpisodeCursor(ctx, restored, testPodcastID, testEpisodeID, maxEpisodeBytes, false)
	catMust(t, err)
	var status archiveStatus
	catMust(t, restored.catalogue.read(ctx, func(q *sql.Conn) error {
		var e error
		status, e = readArchiveStatus(ctx, q, testPodcastID, time.Now(), false)
		return e
	}))
	if status.Missing != 1 {
		t.Fatalf("faithful degraded restore status missing=%d, want 1", status.Missing)
	}
}

func TestBackupHealthReportPreservesObservedAudioMismatch(t *testing.T) {
	for _, known := range []bool{false, true} {
		t.Run(map[bool]string{false: "unobserved", true: "recorded"}[known], func(t *testing.T) {
			ctx := t.Context()
			r, config, media := syntheticArchive(t)
			cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
			id := seedAcquisition(t, r, media)
			_ = syntheticPrepared(t, r, id)
			catMust(t, finishAcquisition(ctx, r, id, nil))
			target, err := loadVerificationTarget(ctx, r.catalogue, testPodcastID, testEpisodeID)
			catMust(t, err)
			path := filepath.Join(media, target.folder, target.name)
			damaged, err := os.ReadFile(path)
			catMust(t, err)
			if len(damaged) < 2 {
				t.Fatal("fixture too small to damage")
			}
			damaged[0] ^= 0xff
			catMust(t, os.WriteFile(path, damaged, os.FileMode(r.permissions.fileMode(false))))
			if known {
				status, _, e := verifyCatalogueEpisode(ctx, r, testPodcastID, testEpisodeID, maxEpisodeBytes)
				catMust(t, e)
				if status != "mismatch" {
					t.Fatal("fixture did not record mismatch", status)
				}
			}
			beforeStatus, beforeChecked := hintTestObservation(t, r.catalogue, testEpisodeID)
			catMust(t, r.Close())
			base := t.TempDir()
			bundle := privateTestDir(t, filepath.Join(base, "bundle"))
			reports := privateTestDir(t, filepath.Join(base, "reports"))
			reportPath := filepath.Join(reports, "health.json")
			catMust(t, backupArchiveCore(ctx, cfg, bundle, false, reportPath))
			var report backupHealthReport
			raw, err := os.ReadFile(reportPath)
			catMust(t, err)
			catMust(t, json.Unmarshal(raw, &report))
			audio := report.BaselineCoverage["audio"]
			if report.CopyResult != "verified" || audio.Expected != 1 || audio.Mismatch != 1 || audio.Matched != 0 {
				t.Fatalf("observed mismatch was not faithfully reported: result=%s coverage=%+v", report.CopyResult, audio)
			}
			copyBytes, err := os.ReadFile(filepath.Join(bundle, "media", target.folder, target.name))
			catMust(t, err)
			if !bytes.Equal(copyBytes, damaged) {
				t.Fatal("completed copy did not preserve the observed source bytes")
			}
			// Health assessment must not mutate the stopped source's recorded
			// observation or replace the accepted baseline with damaged bytes.
			reopened, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
			catMust(t, e)
			defer reopened.Close()
			status, checked := hintTestObservation(t, reopened.catalogue, testEpisodeID)
			if status != beforeStatus || checked != beforeChecked {
				t.Fatal("backup changed source observation")
			}
			v, e := loadVerificationTarget(ctx, reopened.catalogue, testPodcastID, testEpisodeID)
			catMust(t, e)
			if v.hash != target.hash {
				t.Fatal("backup changed accepted baseline")
			}
		})
	}
}

func TestBackupRefusesStrictCompanionInventoryMismatch(t *testing.T) {
	ctx := t.Context()
	cfg, _, asset, _ := companionRepairFixture(t)
	path := companionRepairPath(cfg, asset)
	catMust(t, os.WriteFile(path, []byte("damaged synthetic companion"), privateFileMode))
	destination := privateTestDir(t, filepath.Join(t.TempDir(), "bundle"))
	if err := backupArchive(ctx, cfg, destination, false); err == nil {
		t.Fatal("backup accepted companion bytes that disagree with the strict catalogue claim")
	}
	entries, err := os.ReadDir(destination)
	catMust(t, err)
	if len(entries) != 0 {
		t.Fatal("refused companion backup left a partial destination", entries)
	}
}

func TestRestoreRejectsUnsupportedBackupBeforeWriting(t *testing.T) {
	ctx := t.Context()
	base := t.TempDir()
	backup := privateTestDir(t, filepath.Join(base, "backup"))
	cfg := Config{ConfigDir: privateTestDir(t, filepath.Join(base, "config")), MediaDir: privateTestDir(t, filepath.Join(base, "media"))}
	catMust(t, os.WriteFile(filepath.Join(backup, backupManifestName), []byte(`{"version":1,"kind":"legacy","archive_id":"00000000000000000000000000000001","trees":{}}`), 0600))
	if e := restoreArchive(ctx, cfg, backup, false); e == nil {
		t.Fatal("unsupported backup accepted")
	}
	for _, dir := range []string{cfg.ConfigDir, cfg.MediaDir} {
		entries, e := os.ReadDir(dir)
		catMust(t, e)
		if len(entries) != 0 {
			t.Fatal("unsupported restore created state")
		}
	}
}

func TestRestoreRechecksConfiguredDestination(t *testing.T) {
	cfg, backup := nativeBackupFixture(t, "")
	for _, logical := range []bool{false, true} {
		for _, root := range []string{"config", "media"} {
			target := emptyRestoreTargets(t, cfg)
			path := target.ConfigDir
			mode := os.FileMode(0700)
			if root == "media" {
				path = target.MediaDir
				mode = os.FileMode(sharedDirMode)
			}
			retained := path + "-retained"
			err := restoreArchiveWithFault(t.Context(), target, backup, false, logical, func(step string) error {
				if step != "restore-validated" {
					return nil
				}
				if err := os.Rename(path, retained); err != nil {
					return err
				}
				return os.Mkdir(path, mode)
			})
			if err == nil {
				t.Fatalf("restore reported success with changed %s destination (logical=%v)", root, logical)
			}
			markerRoot := target.ConfigDir
			if root == "config" {
				markerRoot = retained
			}
			if _, err := os.Stat(filepath.Join(markerRoot, restoreMarker)); err != nil {
				t.Fatal("pending evidence missing", err)
			}
			entries, err := os.ReadDir(path)
			catMust(t, err)
			if len(entries) != 0 {
				t.Fatal("replacement root modified")
			}
		}
	}
}
