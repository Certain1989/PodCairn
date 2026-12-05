package podcairn

import (
	"bytes"
	"context"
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
