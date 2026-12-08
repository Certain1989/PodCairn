package podcairn

import (
	"bytes"
	"context"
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
