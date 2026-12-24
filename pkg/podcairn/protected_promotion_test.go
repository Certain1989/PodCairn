package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func promotionFixture(t *testing.T) (*archiveRoots, string, string, verificationTarget, []byte) {
	t.Helper()
	return promotionFixtureWithProfile(t, "shared")
}
func promotionFixtureWithProfile(t *testing.T, profile string) (*archiveRoots, string, string, verificationTarget, []byte) {
	t.Helper()
	ctx := t.Context()
	r, config, media := syntheticArchiveWithProfile(t, profile)
	seedCatalogue(t, r.catalogue)
	catMust(t, r.createMediaDirectory("Example"))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`DELETE FROM episodes; UPDATE podcasts SET strict_metadata=1`)
		return e
	}))
	raw, e := os.ReadFile("testdata/media/audio.flac")
	catMust(t, e)
	item := sampleItem("promotion", "Episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio.flac")
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, "audio/flac"), nil }), j))
	v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
	catMust(t, e)
	if !v.protected {
		t.Fatal("strict original was not protected")
	}
	return r, config, media, v, raw
}
func TestProtectedPromotionKillHelper(t *testing.T) {
	if os.Getenv("PODCAIRN_TEST_PROMOTION") != "1" {
		return
	}
	ctx := t.Context()
	r, e := acquireArchiveRoots(ctx, os.Getenv("PODCAIRN_TEST_CONFIG"), os.Getenv("PODCAIRN_TEST_MEDIA"), false)
	catMust(t, e)
	defer r.Close()
	e = examineOriginal(ctx, r, testPodcastID, os.Getenv("PODCAIRN_TEST_ID"), func(step string) error {
		if step == os.Getenv("PODCAIRN_TEST_STEP") {
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		}
		return nil
	})
	t.Fatal("kill boundary not reached", e)
}
func TestProtectedPromotionRecovery(t *testing.T) {
	testProtectedPromotionRecovery(t, "shared")
}
func TestPrivateProtectedPromotionRecovery(t *testing.T) {
	testProtectedPromotionRecovery(t, "private")
}
func testProtectedPromotionRecovery(t *testing.T, profile string) {
	t.Helper()
	wantMode := os.FileMode(currentArchivePermissions(profile).fileMode(false))
	steps := []string{"promotion-prepared", "promotion-before-rename", "promotion-renamed", "promotion-file-synced", "promotion-public-synced", "promotion-private-synced", "promotion-before-commit"}
	if profile == "shared" {
		steps = append(steps, "promotion-before-chmod", "promotion-chmod")
	}
	for _, step := range steps {
		t.Run(step, func(t *testing.T) {
			ctx := t.Context()
			r, config, media, v, raw := promotionFixtureWithProfile(t, profile)
			private := filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), v.name)
			public := filepath.Join(media, v.folder, v.name)
			before, e := os.Stat(private)
			catMust(t, e)
			if before.Mode().Perm() != privateFileMode {
				t.Fatal("protected original readable by group")
			}
			catMust(t, examineOriginal(ctx, r, testPodcastID, v.episode, nil))
			catalogueCount(t, r.catalogue, "protected_promotions", 0)
			if _, e = os.Stat(public); !os.IsNotExist(e) {
				t.Fatal("strict original published", e)
			}
			catMust(t, editCatalogueMeta(ctx, r, testPodcastID, func(m *PodcastMeta) bool { m.descriptiveMetadata = true; m.Paused = true; return true }))
			catMust(t, r.Close())
			cmd := exec.Command(os.Args[0], "-test.run=^TestProtectedPromotionKillHelper$")
			cmd.Env = append(os.Environ(), "PODCAIRN_TEST_PROMOTION=1", "PODCAIRN_TEST_CONFIG="+config, "PODCAIRN_TEST_MEDIA="+media, "PODCAIRN_TEST_ID="+v.episode, "PODCAIRN_TEST_STEP="+step)
			out, e := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(e, &exit) || !exit.Sys().(syscall.WaitStatus).Signaled() || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("child not killed: %v %s", e, out)
			}
			for range 2 {
				r, e = acquireArchiveRoots(ctx, config, media, false)
				catMust(t, e)
				catMust(t, recoverAcquisitions(ctx, r))
				catalogueCount(t, r.catalogue, "protected_promotions", 0)
				catalogueCount(t, r.catalogue, "protected_originals", 0)
				if _, e = os.Stat(private); !os.IsNotExist(e) {
					t.Fatal("private alias remains", e)
				}
				repairBytes(t, public, raw)
				after, e := os.Stat(public)
				catMust(t, e)
				if !os.SameFile(before, after) || after.Mode().Perm() != wantMode {
					t.Fatal("original inode replaced")
				}
				current, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, v.episode)
				catMust(t, e)
				if current.protected || current.hash != v.hash || current.name != v.name || current.origin != v.origin {
					t.Fatal("ownership changed")
				}
				status, _, e := verifyCatalogueEpisode(ctx, r, testPodcastID, v.episode, maxEpisodeBytes)
				catMust(t, e)
				if status != "verified" {
					t.Fatal(status)
				}
				catMust(t, r.Close())
			}
		})
	}
}
func TestProtectedPromotionPausedCollisionAndRestrictedContext(t *testing.T) {
	ctx := t.Context()
	r, _, media, v, raw := promotionFixture(t)
	private := filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), v.name)
	public := filepath.Join(media, v.folder, v.name)
	catMust(t, editCatalogueMeta(ctx, r, testPodcastID, func(m *PodcastMeta) bool { m.descriptiveMetadata = true; m.Paused = true; return true }))
	stop := errors.New("synthetic interruption")
	e := examineOriginal(ctx, r, testPodcastID, v.episode, func(step string) error {
		if step == "promotion-prepared" {
			return stop
		}
		return nil
	})
	if !errors.Is(e, stop) {
		t.Fatal(e)
	}
	catMust(t, os.WriteFile(public, []byte("unrelated"), 0640))
	catMust(t, finishProtectedPromotion(ctx, r, v.episode, nil))
	catalogueCount(t, r.catalogue, "protected_promotions", 0)
	repairBytes(t, public, []byte("unrelated"))
	repairBytes(t, private, raw)
	catMust(t, os.Remove(public))
	var calls int
	s := newScheduler(ctx, &App{Roots: r, Client: fixtureHTTP(func(req *http.Request) (*http.Response, error) { calls++; return nil, errors.New("unexpected fetch") }), Heartbeat: NewPollHeartbeat()})
	s.pollArchive()
	target, ok := s.promotions.next(ctx, r.catalogue, time.Now())
	if !ok || tryProtectedPromotion(ctx, r, target) != promotionExamined {
		t.Fatal("original not examined by the next sweep", target)
	}
	if calls != 0 {
		t.Fatal("paused upstream request")
	}
	repairBytes(t, public, raw)
	catalogueCount(t, r.catalogue, "protected_originals", 0)
	// A genuine unknown historical context cannot be cleared by a successful
	// local verification or a later ordinary scheduler pass.
	r, _, media, v, raw = promotionFixture(t)
	catMust(t, editCatalogueMeta(ctx, r, testPodcastID, func(m *PodcastMeta) bool { m.descriptiveMetadata = true; m.Paused = true; return true }))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { return restrictMediaContext(ctx, tx, testPodcastID, "interrupted-context") }))
	catMust(t, examineOriginal(ctx, r, testPodcastID, v.episode, nil))
	catalogueCount(t, r.catalogue, "protected_originals", 1)
	catalogueCount(t, r.catalogue, "protected_promotions", 0)
	repairBytes(t, filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), v.name), raw)
}

// Backup repair and cancellation evidence must follow the protected claim,
// not the representation format or the public directory's permission mode.
func TestProtectedAudioPermissionRepair(t *testing.T) {
	testProtectedAudioPermissionRepair(t, "shared")
}
func TestPrivateProtectedAudioPermissionRepair(t *testing.T) {
	testProtectedAudioPermissionRepair(t, "private")
}
func testProtectedAudioPermissionRepair(t *testing.T, profile string) {
	t.Helper()
	ctx := t.Context()
	r, config, media, v, raw := promotionFixtureWithProfile(t, profile)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
	cfg = currentArchivePermissions(profile).effectiveConfig(cfg)
	path := filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), v.name)
	assertPrivate := func(path string) {
		t.Helper()
		f, e := os.Open(path)
		catMust(t, e)
		defer f.Close()
		if !privateRegular(f) {
			t.Fatal("protected audio permissions")
		}
		repairBytes(t, path, raw)
	}
	assertPrivate(path)
	catMust(t, os.Chmod(path, sharedFileMode))
	status, _, e := verifyCatalogueEpisode(ctx, r, testPodcastID, v.episode, maxEpisodeBytes)
	catMust(t, e)
	if status != "unreadable" {
		t.Fatal("unsafe protected mode admitted", status)
	}
	catMust(t, os.Chmod(path, privateFileMode))
	status, _, e = verifyCatalogueEpisode(ctx, r, testPodcastID, v.episode, maxEpisodeBytes)
	catMust(t, e)
	if status != "verified" {
		t.Fatal(status)
	}
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	assertPrivate(filepath.Join(backup, "media", archivePrivate, protectedFolder(testPodcastID), v.name))
	for _, logical := range []bool{false, true} {
		dest := emptyRestoreTargets(t, cfg)
		catMust(t, restoreArchiveMode(ctx, dest, backup, false, logical))
		assertPrivate(filepath.Join(dest.MediaDir, archivePrivate, protectedFolder(testPodcastID), v.name))
	}
	catMust(t, os.Remove(path))
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	preview, e := previewExactRepair(ctx, r, testPodcastID, v.episode, backup, "missing-exact", qualifiedRepairExchange, nil)
	catMust(t, e)
	catMust(t, confirmExactRepair(ctx, r, testPodcastID, v.episode, preview.Transaction, preview.Token, preview.Mode, qualifiedRepairExchange, nil))
	assertPrivate(path)
	catMust(t, os.Remove(path))
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, "audio/flac"), nil })
	interrupted := errors.New("synthetic interruption")
	_, e = previewRepair(ctx, r, testPodcastID, v.episode, "", "missing-exact", "upstream", localRepairAuthority(), client, qualifiedRepairExchange, func(step string) error {
		if step == "after-repair-raw-removal-decision" {
			return interrupted
		}
		return nil
	})
	if !errors.Is(e, interrupted) {
		t.Fatal(e)
	}
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	var mode int
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, "SELECT cancel_stage_mode FROM intents WHERE episode_id=?", v.episode).Scan(&mode)
	}))
	if mode != privateFileMode {
		t.Fatal("protected scratch evidence mode", mode)
	}
	if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec("UPDATE intents SET cancel_stage_mode=? WHERE episode_id=?", sharedFileMode, v.episode)
		return e
	}); e == nil {
		t.Fatal("incorrect protected cancellation proof accepted")
	}
	catMust(t, recoverAcquisitions(ctx, r))
	catalogueCount(t, r.catalogue, "intents", 0)
	repairAbsent(t, path)
}

// examineOriginal is a promotion without the attempt to make a repaired copy.
func examineOriginal(ctx context.Context, r *archiveRoots, podcast, episode string, fault acquisitionFault) error {
	w, e := beginProtectedPromotion(ctx, r, podcast, episode, fault)
	w.close()
	return e
}
