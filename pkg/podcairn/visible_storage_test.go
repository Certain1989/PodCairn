package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Only use on synthetic trees containing exclusively application-owned paths.
// WalkDir includes hidden entries and traverses all ordinary directories.
func assertVisibleOwnedTree(t *testing.T, root string) {
	t.Helper()
	catMust(t, filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path != root && strings.HasPrefix(d.Name(), ".") {
			t.Errorf("hidden owned path: %s", path)
		}
		return nil
	}))
}

func TestVisibleStorageNamespace(t *testing.T) {
	for _, profile := range []string{"private", "shared"} {
		t.Run(profile, func(t *testing.T) {
			ctx := context.Background()
			r, config, media := syntheticArchiveWithProfile(t, profile)
			cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour, MediaPermissionProfile: profile}
			catMust(t, writeArchiveConfig(r, cfg, true))
			raw, e := os.ReadFile("testdata/episode.mp3")
			catMust(t, e)
			for i, title := range []string{"...Podcast", "PodCairn-Private", "...PodCairn-Private", "..."} {
				feed := bytes.ReplaceAll(nativeTestFeed(1), []byte("Synthetic archive"), []byte(title))
				feed = bytes.ReplaceAll(feed, []byte("Episode 1"), []byte("...Episode 1"))
				client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/audio/1" {
						return syntheticResponse(req, raw, "audio/mpeg"), nil
					}
					return syntheticResponse(req, feed, "application/rss+xml"), nil
				})
				id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed/"+string(rune('a'+i)))
				catMust(t, e)
				folder, e := catalogueFolder(ctx, r.catalogue, id)
				catMust(t, e)
				if !validPodcastFolder(folder) {
					t.Fatalf("invalid allocated folder %q", folder)
				}
				m, e := loadCatalogueMeta(ctx, r.catalogue, id)
				catMust(t, e)
				if m.Title != title {
					t.Fatal("publisher title changed")
				}
				j, e := nextCatalogueJob(ctx, r.catalogue, id)
				catMust(t, e)
				catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
				v, e := loadVerificationTarget(ctx, r.catalogue, id, j.id)
				catMust(t, e)
				if v.protected || !visibleComponent(v.name) {
					t.Fatal("ordinary original not published under a visible name")
				}
				assertUpgradeBytes(t, filepath.Join(media, folder, v.name), raw)
			}
			assertVisibleOwnedTree(t, config)
			assertVisibleOwnedTree(t, media)
			catMust(t, r.Close())
			backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
			catMust(t, backupArchive(ctx, cfg, backup, false))
			assertVisibleOwnedTree(t, backup)
			for _, logical := range []bool{false, true} {
				target := emptyRestoreTargets(t, cfg)
				catMust(t, restoreArchiveMode(ctx, target, backup, false, logical))
				assertVisibleOwnedTree(t, target.ConfigDir)
				assertVisibleOwnedTree(t, target.MediaDir)
			}
		})
	}
}

func TestVisibleStorageRefusesMixedNamespace(t *testing.T) {
	for _, name := range []string{".podcairn-private", "PODCAIRN-PRIVATE"} {
		t.Run(name, func(t *testing.T) {
			r, config, media := syntheticArchive(t)
			catMust(t, r.Close())
			dir := filepath.Join(media, name)
			catMust(t, os.Mkdir(dir, 0700))
			path := filepath.Join(dir, "foreign")
			catMust(t, os.WriteFile(path, []byte("preserve"), 0600))
			if opened, e := acquireArchiveRoots(context.Background(), config, media, false); e == nil {
				opened.Close()
				t.Fatal("mixed namespace admitted")
			}
			assertUpgradeBytes(t, path, []byte("preserve"))
		})
	}
}

// A complete backup preserves foreign hidden data as foreign data. A visible
// naming policy is not permission to delete or adopt pre-existing objects.
func TestVisibleNamespacePreservesForeignHiddenFiles(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	cfg := remapConfig(config, media, "shared")
	catMust(t, writeArchiveConfig(r, cfg, true))
	foreign := filepath.Join(media, ".foreign")
	catMust(t, os.Mkdir(foreign, 0700))
	catMust(t, os.WriteFile(filepath.Join(foreign, ".original"), []byte("foreign"), 0600))
	catMust(t, inventoryRootClaims(ctx, r))
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var reason string
		if e := q.QueryRowContext(ctx, "SELECT reason FROM folder_claims WHERE exact_name=?", ".foreign").Scan(&reason); e != nil {
			return e
		}
		if reason != "unknown" {
			t.Fatalf("foreign claim %q", reason)
		}
		return nil
	}))
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	for _, logical := range []bool{false, true} {
		target := emptyRestoreTargets(t, cfg)
		catMust(t, restoreArchiveMode(ctx, target, backup, false, logical))
		assertUpgradeBytes(t, filepath.Join(target.MediaDir, ".foreign", ".original"), []byte("foreign"))
	}
	assertUpgradeBytes(t, filepath.Join(foreign, ".original"), []byte("foreign"))
	// Change only the independently versioned bundle header of a real backup.
	manifest := filepath.Join(backup, backupManifestName)
	current := mustReadForward(t, manifest)
	prior := bytes.Replace(current, []byte(`"version":3`), []byte(`"version":2`), 1)
	prior = bytes.Replace(prior, []byte(`"kind":"v3"`), []byte(`"kind":"v2"`), 1)
	if bytes.Equal(current, prior) {
		t.Fatal("bundle format negative control not exercised")
	}
	catMust(t, os.WriteFile(manifest, prior, 0600))
	for _, logical := range []bool{false, true} {
		target := emptyRestoreTargets(t, cfg)
		if e := restoreArchiveMode(ctx, target, backup, false, logical); e == nil {
			t.Fatal("prior bundle accepted")
		}
		assertEmptyRestoreTargets(t, target)
	}
}

func TestVisibleNamespaceTransientFiles(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	cfg := remapConfig(config, media, "shared")
	catMust(t, writeArchiveConfig(r, cfg, true))
	path := filepath.Join(config, archiveConfigName)
	old := mustReadForward(t, path)
	for _, point := range []string{"write", "marker-sync", "parent-sync"} {
		t.Run(point, func(t *testing.T) {
			d := t.TempDir()
			p := filepath.Join(d, "config.json")
			catMust(t, os.WriteFile(p, old, 0600))
			hit := false
			fail := errors.New("synthetic interruption")
			e := writeLegacyJSONWithFault(p, append(append([]byte(nil), old...), '\n'), func(step string) error {
				assertVisibleOwnedTree(t, d)
				if step == point {
					hit = true
					return fail
				}
				return nil
			})
			if !hit || e == nil {
				t.Fatal("interrupted write succeeded")
			}
			assertVisibleOwnedTree(t, d)
		})
	}
	f, e := openUnlinkedSpool(r.private)
	catMust(t, e)
	catMust(t, f.Close())
	assertVisibleOwnedTree(t, media)
	// SQLite uses an automatically unlinked temporary database. Directory
	// walks cannot see its inode. Compare actual open descriptors before
	// and after forcing a disk-backed index, without assuming its location.
	before := openDescriptorTargets(t)
	db, e := newScratchIndex(ctx, "CREATE TABLE sample(value BLOB);")
	catMust(t, e)
	defer db.Close()
	seen := false
	for target := range openDescriptorTargets(t) {
		if before[target] || !filepath.IsAbs(target) || !strings.HasSuffix(target, " (deleted)") {
			continue
		}
		seen = true
		if !visibleComponent(filepath.Base(strings.TrimSuffix(target, " (deleted)"))) {
			t.Fatalf("unexpected scratch name: %q", target)
		}
	}
	if !seen {
		t.Fatal("SQLite disk scratch descriptor not observed")
	}
}

func openDescriptorTargets(t *testing.T) map[string]bool {
	t.Helper()
	entries, e := os.ReadDir("/proc/self/fd")
	catMust(t, e)
	targets := make(map[string]bool)
	for _, d := range entries {
		if target, e := os.Readlink(filepath.Join("/proc/self/fd", d.Name())); e == nil {
			targets[target] = true
		}
	}
	return targets
}

func TestVisibleNamespaceRejectsOwnedHiddenPaths(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	for _, name := range []string{".hidden", "..hidden", "podcairn-private", "PODCAIRN-PRIVATE"} {
		if r.createMediaDirectory(name) == nil {
			t.Fatalf("reserved name admitted: %q", name)
		}
		if e := r.catalogue.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, "UPDATE podcasts SET folder_name=?,folder_claim_key=?", name, foldName(name))
			return e
		}); e == nil {
			t.Fatalf("catalogue accepted %q", name)
		}
	}
	if e := privateOutput(r.private, ".hidden", func(w io.Writer) error { return nil }); e == nil {
		t.Fatal("hidden private output admitted")
	}
}

func TestVisibleNamespaceProvisionalMarkers(t *testing.T) {
	for _, name := range []string{".restore-pending", restoreMarker, ".podcairn-metadata-uncertain", metadataHoldName} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			r, config, media := syntheticArchive(t)
			cfg := remapConfig(config, media, "shared")
			catMust(t, writeArchiveConfig(r, cfg, true))
			catMust(t, r.Close())
			marker := filepath.Join(config, name)
			catMust(t, os.WriteFile(marker, []byte("preserve"), 0600))
			if roots, _, e := openStartupArchive(ctx, cfg, false, false); e == nil {
				roots.Close()
				t.Fatal("uncertain archive admitted")
			}
			backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
			if e := backupArchive(ctx, cfg, backup, false); e == nil {
				t.Fatal("uncertain archive backed up as complete")
			}
			assertEmptyDirectorySnapshot(t, backup)
			assertUpgradeBytes(t, marker, []byte("preserve"))
		})
	}
}
