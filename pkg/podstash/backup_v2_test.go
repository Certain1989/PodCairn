package podstash

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func privateTestDir(t *testing.T, p string) string {
	t.Helper()
	catMust(t, os.Mkdir(p, 0700))
	return p
}
func TestLogicalCatalogueRoundtrip(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	var buf, again bytes.Buffer
	catMust(t, exportLogical(ctx, r.catalogue, &buf))
	d, e := openAbsoluteDir(privateTestDir(t, filepath.Join(t.TempDir(), "restore")))
	catMust(t, e)
	defer d.Close()
	c, e := initCatalogue(ctx, d, r.id)
	catMust(t, e)
	defer c.Close()
	catMust(t, importLogical(ctx, c, bytes.NewReader(buf.Bytes())))
	catMust(t, exportLogical(ctx, c, &again))
	if !bytes.Equal(buf.Bytes(), again.Bytes()) {
		t.Fatal("logical roundtrip differs")
	}
}
func TestBackupRestoreArchive(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", DownloadWorkers: 1, PollInterval: time.Hour}
	catMust(t, writeArchiveConfig(r, cfg, true))
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0700))
	catMust(t, os.WriteFile(filepath.Join(media, "Example", "unknown"), []byte("fixture"), 0600))
	catMust(t, os.Link(filepath.Join(media, "Example", "unknown"), filepath.Join(media, "Example", "alias")))
	catMust(t, r.Close())
	base := t.TempDir()
	backup := privateTestDir(t, filepath.Join(base, "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	cfg.ConfigDir = privateTestDir(t, filepath.Join(base, "config"))
	cfg.MediaDir = privateTestDir(t, filepath.Join(base, "media"))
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
func TestCloneMigrationPreservesLegacy(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	old := privateTestDir(t, filepath.Join(root, "old"))
	media := privateTestDir(t, filepath.Join(old, podcastsDir))
	folder := privateTestDir(t, filepath.Join(media, "Example"))
	meta := []byte(`{"feed_url":"https://example.invalid/feed","title":"Example","metadata_history_unknown":true}`)
	index := []byte(`{"episodes":[{"guid":"old","enclosure_url":"https://example.invalid/old","filename":"old.mp3","title":"Old"},{"guid":"missing","enclosure_url":"https://example.invalid/missing","filename":"missing.mp3","title":"Missing"},{"guid":"pending","enclosure_url":"https://example.invalid/pending","locator_history_unknown":true},{"guid":"dup","filename":"DUP.mp3"},{"guid":"dup","filename":"dup.mp3"}],"metadata_history_unknown":true}`)
	catMust(t, os.WriteFile(filepath.Join(folder, metaFilename), meta, 0600))
	catMust(t, os.WriteFile(filepath.Join(folder, indexFilename), index, 0600))
	catMust(t, os.WriteFile(filepath.Join(folder, "old.mp3"), []byte("historic media bytes"), 0600))
	catMust(t, os.WriteFile(filepath.Join(folder, "DUP.mp3"), []byte("ambiguous"), 0600))
	id, e := provisionLegacyRoot(old, false)
	catMust(t, e)
	cfg := Config{DataDir: old, LegacyRootID: id, ManagementMode: "headless", LogFormat: "text", DownloadWorkers: 1, PollInterval: time.Hour}
	backup := privateTestDir(t, filepath.Join(root, "backup"))
	catMust(t, backupLegacy(ctx, cfg, backup, false))
	clone := privateTestDir(t, filepath.Join(root, "clone"))
	proof := privateTestDir(t, filepath.Join(root, "proof"))
	catMust(t, restoreLegacy(ctx, backup, clone))
	catMust(t, restoreLegacy(ctx, backup, proof))
	cfg.DataDir = clone
	cfg.MediaDir = filepath.Join(clone, podcastsDir)
	cfg.ConfigDir = privateTestDir(t, filepath.Join(root, "config"))
	hash, e := planClone(ctx, cfg, backup, proof, false)
	catMust(t, e)
	catMust(t, applyClone(ctx, cfg, backup, proof, hash, false))
	r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	defer r.Close()
	catalogueCount(t, r.catalogue, "legacy_rows", 5)
	catalogueCount(t, r.catalogue, "legacy_files", 2)
	catMust(t, r.catalogue.read(ctx, func(conn *sql.Conn) error {
		var n int
		if e := conn.QueryRowContext(ctx, `SELECT count(*) FROM episodes WHERE phase='archived'`).Scan(&n); e != nil {
			return e
		}
		if n != 2 {
			t.Fatalf("archived %d", n)
		}
		return nil
	}))
	got, e := os.ReadFile(filepath.Join(cfg.MediaDir, "Example", "old.mp3"))
	catMust(t, e)
	if string(got) != "historic media bytes" {
		t.Fatal("media modified")
	}
	if _, e = os.Stat(filepath.Join(cfg.MediaDir, "Example", metaFilename)); !os.IsNotExist(e) {
		t.Fatal("private metadata not moved")
	}
	got, e = os.ReadFile(filepath.Join(old, podcastsDir, "Example", metaFilename))
	catMust(t, e)
	if !bytes.Equal(got, meta) {
		t.Fatal("original modified")
	}
}
