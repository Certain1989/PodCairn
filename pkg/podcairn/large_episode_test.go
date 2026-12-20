package podcairn

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEpisodeLimitBounds(t *testing.T) {
	if maxEpisodeBytes != 4<<30 || defaultEpisodeBytes != 2<<30 || defaultResourceBudgets().episodeBytes() != defaultEpisodeBytes {
		t.Fatal("unexpected episode ceiling or default")
	}
	for value, valid := range map[int]bool{1: true, 2048: true, 4096: true, 0: false, 4097: false} {
		b := defaultResourceBudgets()
		b.EpisodeMiB = value
		b.PassMiB = 8192
		if _, err := b.checked(); (err == nil) != valid {
			t.Errorf("ACQUISITION_MAX_EPISODE_MIB=%d: %v", value, err)
		}
	}
	// An episode above the default must fit one pass with the default feeds.
	b := defaultResourceBudgets()
	b.EpisodeMiB = 4096
	if _, err := b.checked(); err == nil {
		t.Fatal("default pass budget admitted a 4 GiB episode turn")
	}
	if maxRepairReservationBytes < 2*maxEpisodeBytes {
		t.Fatal("two repair previews cannot each hold a supported episode")
	}
}

// End-to-end proof for originals above the 2 GiB default. The fixtures are
// real multi-GiB media files supplied locally (too large for the repository
// or CI): PODCAIRN_LARGE_EPISODES=/path/a.flac,/path/b.wav. Each is fetched
// over checked TLS, fully decoded, archived, verified, still verified after
// the acquisition limit is lowered again, and preserved through a backup and
// physical restore.
func TestLargeEpisodeEndToEnd(t *testing.T) {
	fixtures := os.Getenv("PODCAIRN_LARGE_EPISODES")
	if fixtures == "" {
		t.Skip("set PODCAIRN_LARGE_EPISODES: requires locally supplied multi-GiB media files")
	}
	if os.Getenv("PODCAIRN_TEST_DECODER") == "" {
		t.Fatal("large-episode proof requires the decoder")
	}
	for _, path := range strings.Split(fixtures, ",") {
		t.Run(filepath.Base(path), func(t *testing.T) {
			ctx := t.Context()
			info, err := os.Stat(path)
			catMust(t, err)
			if info.Size() <= defaultEpisodeBytes || info.Size() > maxEpisodeBytes {
				t.Fatalf("fixture size %d is not above the default and within the ceiling", info.Size())
			}
			f, err := os.Open(path)
			catMust(t, err)
			h := sha256.New()
			_, err = io.Copy(h, f)
			catMust(t, f.Close())
			catMust(t, err)
			digest := hex.EncodeToString(h.Sum(nil))
			mime := map[string]string{".flac": "audio/flac", ".wav": "audio/wav", ".m4a": "audio/mp4"}[filepath.Ext(path)]
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == "/feed" {
					w.Header().Set("Content-Type", "application/rss+xml")
					fmt.Fprintf(w, `<rss><channel><title>Large fixture</title><item><guid>large</guid><title>Large episode</title><pubDate>Mon, 05 Jan 2026 00:00:00 GMT</pubDate><enclosure url="https://example.com/episode%s" type="%s" length="%d"/></item></channel></rss>`, filepath.Ext(path), mime, info.Size())
					return
				}
				w.Header().Set("Content-Type", mime)
				http.ServeFile(w, req, path)
			}))
			defer srv.Close()
			r, config, media := syntheticArchive(t)
			cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour, budgets: defaultResourceBudgets()}
			c := fixtureCheckedClient(ctx, srv)
			c.budgets = defaultResourceBudgets()
			id, err := createCatalogueSubscription(ctx, r, c, "https://example.com/feed")
			catMust(t, err)
			// The default acquisition limit defers the object without claims.
			j, err := nextCatalogueJob(ctx, r.catalogue, id)
			catMust(t, err)
			pass := newAcquisitionPassBudget("", c.budgets)
			if err := ingestCatalogueEpisode(ctx, r, scopedClient(ctx, c, pass), j); !errors.Is(err, errObjectCapacity) {
				t.Fatalf("default limit: %v", err)
			}
			catalogueCount(t, r.catalogue, "path_claims", 0)
			// A raised deployment limit acquires and qualifies it.
			c.budgets.EpisodeMiB, c.budgets.PassMiB = int(maxEpisodeBytes>>20), 8192
			_, err = c.budgets.checked()
			catMust(t, err)
			j, err = nextCatalogueJob(ctx, r.catalogue, id)
			catMust(t, err)
			pass = newAcquisitionPassBudget("", c.budgets)
			catMust(t, ingestCatalogueEpisode(ctx, r, scopedClient(ctx, c, pass), j))
			var phase, hash, name string
			var size int64
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, "SELECT e.phase,e.final_sha256,e.final_size,p.exact_name FROM episodes e JOIN path_claims p ON p.episode_id=e.episode_id WHERE e.episode_id=?", j.id).Scan(&phase, &hash, &size, &name)
			}))
			if phase != "archived" || hash != digest || size != info.Size() {
				t.Fatalf("archived %s %s %d", phase, hash, size)
			}
			// Lowering the limit again does not invalidate the original.
			c.budgets.EpisodeMiB = int(defaultEpisodeBytes >> 20)
			status, _, err := verifyCatalogueEpisode(ctx, r, id, j.id, maxEpisodeBytes)
			catMust(t, err)
			if status != "verified" {
				t.Fatalf("verification %s", status)
			}
			catMust(t, r.Close())
			backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
			catMust(t, backupArchive(ctx, cfg, backup, false))
			target := emptyRestoreTargets(t, cfg)
			catMust(t, restoreArchiveMode(ctx, target, backup, false, false))
			matches, err := filepath.Glob(filepath.Join(target.MediaDir, "*", name))
			catMust(t, err)
			if len(matches) != 1 {
				t.Fatalf("restored original not found: %v", matches)
			}
			restored, err := os.Open(matches[0])
			catMust(t, err)
			h = sha256.New()
			_, err = io.Copy(h, restored)
			catMust(t, restored.Close())
			catMust(t, err)
			if hex.EncodeToString(h.Sum(nil)) != digest {
				t.Fatal("restored original differs")
			}
		})
	}
}
