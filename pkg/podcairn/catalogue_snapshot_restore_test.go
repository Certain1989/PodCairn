package podcairn

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func snapshotRecoveryFixture(t *testing.T, profile string) (*archiveRoots, Config, readerFixture, string) {
	t.Helper()
	r, config, media := syntheticArchiveWithProfile(t, profile)
	cfg := remapConfig(config, media, profile)
	f := remapFixture(t, r, cfg)
	// The remap fixture includes unknown hardlinks; preserve them outside the
	// retained copy to establish a matching clean inventory for this test.
	for _, name := range []string{"unknown.mp3", "unknown-alias.mp3"} {
		catMust(t, os.Remove(filepath.Join(media, filepath.Dir(f.Audio), name)))
	}
	return r, cfg, f, r.id
}
func snapshotRecoveryCopy(t *testing.T, r *archiveRoots) string {
	t.Helper()
	root := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	s, e := openSnapshotStore(r, root, false)
	catMust(t, e)
	m, e := s.publish(t.Context(), time.Now(), nil)
	s.close()
	catMust(t, e)
	assertVisibleOwnedTree(t, root)
	return filepath.Join(root, catalogueSnapshotDir, m.name())
}
func snapshotRemoveSyntheticDB(t *testing.T, r *archiveRoots, cfg Config) {
	t.Helper()
	catMust(t, r.Close())
	// Only a disposable fixture simulates catalogue loss. Retain the original
	// database separately rather than overwrite any existing file.
	catMust(t, os.Rename(filepath.Join(cfg.ConfigDir, catalogueName), filepath.Join(t.TempDir(), "original.sqlite")))
}
func TestCatalogueSnapshotOfflineRecovery(t *testing.T) {
	ctx := t.Context()
	for _, profile := range []string{"private", "shared"} {
		t.Run(profile, func(t *testing.T) {
			r, cfg, f, id := snapshotRecoveryFixture(t, profile)
			var published string
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, `SELECT podcast_id FROM podcasts WHERE folder_name=?`, filepath.Dir(f.Audio)).Scan(&published)
			}))
			g := newRSSNativeTLS(t, r)
			g.action(t, "/settings/distribution", "enable", "", 303)
			g.action(t, "/podcasts/"+publicID(published)+"/distribution", "enable", "", 303)
			issueURLGrant(t, g, published, "")
			g.server.Close()
			g.delivery.stopAndWait()
			policy := defaultSnapshotPolicy()
			policy.Enabled = true
			s := newSnapshotScheduler(ctx, r, "unused", false)
			catMust(t, s.configure(ctx, policy, time.Now(), currentSnapshotPolicyToken(t, r.catalogue)))
			path := snapshotRecoveryCopy(t, r)
			manifest, e := os.ReadFile(filepath.Join(path, catalogueSnapshotManifest))
			catMust(t, e)
			original, e := os.ReadFile(filepath.Join(path, catalogueName))
			catMust(t, e)
			if e = restoreCatalogueSnapshot(ctx, cfg, path, false, nil); e == nil {
				t.Fatal("live restore admitted")
			}
			snapshotRemoveSyntheticDB(t, r, cfg)
			// A stale snapshot with newer media must not create even a pending marker.
			newer := filepath.Join(cfg.MediaDir, filepath.Dir(f.Audio), "newer.mp3")
			catMust(t, os.WriteFile(newer, []byte("newer synthetic file"), 0600))
			if e = restoreCatalogueSnapshot(ctx, cfg, path, false, nil); !errors.Is(e, errSnapshotMediaMismatch) {
				t.Fatal("newer media admitted", e)
			}
			if _, e = os.Stat(filepath.Join(cfg.ConfigDir, restoreMarker)); !errors.Is(e, os.ErrNotExist) {
				t.Fatal("preflight wrote marker")
			}
			repairBytes(t, newer, []byte("newer synthetic file"))
			catMust(t, os.Remove(newer))
			// Missing and damaged baseline media are likewise refused, without mutation.
			audio := filepath.Join(cfg.MediaDir, f.Audio)
			saved := filepath.Join(t.TempDir(), "audio")
			catMust(t, os.Rename(audio, saved))
			if e = restoreCatalogueSnapshot(ctx, cfg, path, false, nil); !errors.Is(e, errSnapshotMediaMismatch) {
				t.Fatal("missing media admitted", e)
			}
			catMust(t, os.Rename(saved, audio))
			data, e := os.ReadFile(audio)
			catMust(t, e)
			catMust(t, os.WriteFile(audio, []byte("damaged"), os.FileMode(currentArchivePermissions(profile).fileMode(false))))
			if e = restoreCatalogueSnapshot(ctx, cfg, path, false, nil); !errors.Is(e, errSnapshotMediaMismatch) {
				t.Fatal("changed media admitted", e)
			}
			catMust(t, os.WriteFile(audio, data, os.FileMode(currentArchivePermissions(profile).fileMode(false))))
			catMust(t, restoreCatalogueSnapshot(ctx, cfg, path, false, nil))
			dst, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
			catMust(t, e)
			defer dst.Close()
			if dst.id != id {
				t.Fatal("changed binding")
			}
			catMust(t, dst.catalogue.fullIntegrity(ctx))
			catMust(t, dst.catalogue.read(ctx, func(q *sql.Conn) error {
				var n, active, grants, pending int
				if e := q.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM episodes WHERE phase='archived'),(SELECT count(*) FROM podcasts WHERE paused=0),(SELECT count(*) FROM rss_grants),(SELECT count(*) FROM rss_grants WHERE restore_pending=1)`).Scan(&n, &active, &grants, &pending); e != nil {
					return e
				}
				if n != 2 || active != 0 || grants != 1 || pending != 1 {
					t.Fatal("restore lost archive or enabled old authority", n, active, grants, pending)
				}
				return nil
			}))
			// Exercise the real snapshot-restored, reopened state, rather than a
			// synthetic restore marker. The checklist is a read-only projection.
			pendingReview, uncertainReview, e := restoredReviewState(ctx, dst)
			catMust(t, e)
			if !pendingReview || uncertainReview {
				t.Fatal("snapshot restore did not expose canonical review state")
			}
			app := &App{Roots: dst, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat()}
			overview, e := readProblemOverview(ctx, app, "", "")
			catMust(t, e)
			if !overview.RestoreReview.Pending || overview.RestoreReview.Uncertain || !hasReviewTask(overview.RestoreReview, "grants", "pending", 1) || !hasReviewTask(overview.RestoreReview, "schedule", "operator-choice", 1) || !hasReviewTask(overview.RestoreReview, "subscriptions", "operator-choice", -1) {
				t.Fatal("snapshot restored review projection not visible")
			}
			v, e := loadSnapshotSchedule(ctx, dst.catalogue)
			catMust(t, e)
			if v.Enabled || v.Next.Valid || v.Success.Valid || v.Keep != 7 {
				t.Fatal("restored schedule remained active", v)
			}
			repairBytes(t, audio, data)
			repairBytes(t, filepath.Join(path, catalogueSnapshotManifest), manifest)
			repairBytes(t, filepath.Join(path, catalogueName), original)
			assertVisibleOwnedTree(t, cfg.ConfigDir)
			assertVisibleOwnedTree(t, cfg.MediaDir)
		})
	}
}

func TestCatalogueSnapshotOfflineRecoveryFaults(t *testing.T) {
	ctx := t.Context()
	for _, step := range []string{"snapshot-restore-marked", "snapshot-restore-copied", "snapshot-restore-sealed", "snapshot-restore-validated"} {
		t.Run(step, func(t *testing.T) {
			r, config, media := syntheticArchive(t)
			cfg := remapConfig(config, media, "shared")
			seedCatalogue(t, r.catalogue)
			path := snapshotRecoveryCopy(t, r)
			id := r.id
			snapshotRemoveSyntheticDB(t, r, cfg)
			stop := errors.New("synthetic interruption")
			e := restoreCatalogueSnapshot(ctx, cfg, path, false, func(p string) error {
				if p == step {
					return stop
				}
				return nil
			})
			if !errors.Is(e, stop) {
				t.Fatal(e)
			}
			assertUpgradeBytes(t, filepath.Join(config, restoreMarker), []byte(id))
			assertVisibleOwnedTree(t, config)
			assertVisibleOwnedTree(t, media)
			if acquired, e := acquireArchiveRoots(ctx, config, media, false); e == nil {
				acquired.Close()
				t.Fatal("interrupted restore admitted")
			}
			if e = restoreCatalogueSnapshot(ctx, cfg, path, false, nil); !errors.Is(e, errOccupied) {
				t.Fatal("interrupted target overwritten", e)
			}
		})
	}
}

func TestCatalogueSnapshotOfflineRecoveryCompanionAndIntent(t *testing.T) {
	ctx := t.Context()
	r, media := companionPendingFixture(t, `<podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/>`)
	config, e := os.Readlink(anchorDir(r.config))
	catMust(t, e)
	cfg := remapConfig(config, media, "shared")
	body := []byte("Synthetic transcript for catalogue-only restore.")
	catMust(t, runCompanionBoundaryBody(t, r, body, nil))
	var asset string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT asset_id FROM companion_files`).Scan(&asset)
	}))
	path := snapshotRecoveryCopy(t, r)
	// A second snapshot with an interrupted acquisition must fail closed even
	// if a newer physical name has not yet been published.
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	_, e = beginAcquisition(ctx, r.catalogue, j.id, j.source, j.generation)
	catMust(t, e)
	pending := snapshotRecoveryCopy(t, r)
	snapshotRemoveSyntheticDB(t, r, cfg)
	if e = restoreCatalogueSnapshot(ctx, cfg, pending, false, nil); !errors.Is(e, errSnapshotMediaMismatch) {
		t.Fatal("in-flight state admitted", e)
	}
	catMust(t, restoreCatalogueSnapshot(ctx, cfg, path, false, nil))
	repairBytes(t, companionRepairPath(cfg, asset), body)
	dst, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	defer dst.Close()
	catalogueCount(t, dst.catalogue, "companion_files", 1)
	assertVisibleOwnedTree(t, cfg.ConfigDir)
	assertVisibleOwnedTree(t, cfg.MediaDir)
}
