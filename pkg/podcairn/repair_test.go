package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Test fixtures can use the existing positional shorthand; production
// entry points pass named repair request fields.
func previewMissingRepair(ctx context.Context, r *archiveRoots, podcast, episode, root string, fault acquisitionFault) (repairReport, error) {
	return previewExactRepair(ctx, r, podcast, episode, root, "missing-exact", qualifiedRepairExchange, fault)
}
func previewExactRepair(ctx context.Context, r *archiveRoots, podcast, episode, root, mode string, qualify exchangeQualification, fault acquisitionFault) (repairReport, error) {
	return previewRepair(ctx, r, podcast, episode, root, mode, "backup", localRepairAuthority(), nil, qualify, fault)
}
func previewRepair(ctx context.Context, r *archiveRoots, podcast, episode, root, mode, sourceKind, authority string, client HTTPClient, qualify exchangeQualification, fault acquisitionFault) (repairReport, error) {
	return prepareRepairPreview(ctx, r, repairPreviewRequest{
		podcast: podcast, episode: episode, backupRoot: root,
		mode: mode, sourceKind: sourceKind, authority: authority,
	}, client, qualify, fault)
}

// Real native backup of a synthetic acquisition-protocol fixture. No upstream
// media or actual deployment data are involved.
func missingRepairFixture(t *testing.T) (*archiveRoots, Config, string, string, []byte) {
	t.Helper()
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
	catMust(t, writeArchiveConfig(r, cfg, true))
	id := seedAcquisition(t, r, media)
	data := syntheticPrepared(t, r, id)
	catMust(t, finishAcquisition(ctx, r, id, nil))
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	path := filepath.Join(media, "Example", testFinalName)
	catMust(t, os.Remove(path))
	r, e := acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	t.Cleanup(func() { _ = r.Close() })
	return r, cfg, backup, path, data
}
func repairBytes(t *testing.T, path string, want []byte) {
	t.Helper()
	got, e := os.ReadFile(path)
	catMust(t, e)
	if !bytes.Equal(got, want) {
		t.Fatal("media bytes changed")
	}
}
func repairAbsent(t *testing.T, path string) {
	t.Helper()
	if _, e := os.Lstat(path); !os.IsNotExist(e) {
		t.Fatalf("expected absence: %v", e)
	}
}
func assertExactHistory(t *testing.T, r *archiveRoots, id string, data []byte, extraUnknownClaims ...int) {
	t.Helper()
	catalogueCount(t, r.catalogue, "repair_history", 1)
	catalogueCount(t, r.catalogue, "intents", 0)
	claims := 1
	if len(extraUnknownClaims) > 0 {
		claims += extraUnknownClaims[0]
	}
	catalogueCount(t, r.catalogue, "path_claims", claims)
	catMust(t, r.catalogue.read(t.Context(), func(c *sql.Conn) error {
		var owned int
		if e := c.QueryRowContext(t.Context(), `SELECT count(*) FROM path_claims WHERE reason='owned' AND episode_id=?`, testEpisodeID).Scan(&owned); e != nil {
			return e
		}
		if owned != 1 {
			t.Fatal("owned claim changed")
		}

		var prev, origin, next, mode, source, status, currentOrigin, currentHash string
		var checked sql.NullInt64
		var before, after int64
		e := c.QueryRowContext(t.Context(), `SELECT h.previous_sha256,h.previous_origin,h.candidate_sha256,h.mode,h.source_kind,h.previous_size,h.candidate_size,e.verification_status,e.hash_origin,e.final_sha256,e.checked_at FROM repair_history h JOIN episodes e ON e.episode_id=h.episode_id WHERE h.txn_id=?`, id).Scan(&prev, &origin, &next, &mode, &source, &before, &after, &status, &currentOrigin, &currentHash, &checked)
		if e != nil {
			return e
		}
		if prev != catalogueDigest(data) || next != prev || currentHash != prev || origin != "acquired_final" || currentOrigin != origin || mode != "exact" || source != "backup" || before != int64(len(data)) || after != before || status != "verified" || !checked.Valid {
			t.Fatal("incorrect durable repair provenance")
		}
		return nil
	}))
}
func TestMissingRepairPlanPreviewAndConfirmation(t *testing.T) {
	ctx := t.Context()
	r, _, backup, path, data := missingRepairFixture(t)
	var before, after bytes.Buffer
	catMust(t, exportLogical(ctx, r.catalogue, &before))
	plan, _, e := planMissingRepair(ctx, r, testPodcastID, testEpisodeID, backup)
	catMust(t, e)
	if plan.Status != "exact-backup-available" || plan.Candidate != catalogueDigest(data) {
		t.Fatal(plan.Status)
	}
	catMust(t, exportLogical(ctx, r.catalogue, &after))
	if !bytes.Equal(before.Bytes(), after.Bytes()) {
		t.Fatal("plan changed catalogue")
	}
	repairAbsent(t, path)
	p, e := previewMissingRepair(ctx, r, testPodcastID, testEpisodeID, backup, nil)
	catMust(t, e)
	if p.Token == "" || p.Transaction == "" || p.Candidate != plan.Candidate {
		t.Fatal("preview missing confirmation evidence")
	}
	repairAbsent(t, path)
	catalogueCount(t, r.catalogue, "intents", 1)
	catalogueCount(t, r.catalogue, "repair_history", 0)
	if e = confirmMissingRepair(ctx, r, testPodcastID, testEpisodeID, p.Transaction, "00000000000000000000000000000000", nil); e == nil {
		t.Fatal("tampered token accepted")
	}
	repairAbsent(t, path)
	if _, e = previewMissingRepair(ctx, r, testPodcastID, testEpisodeID, backup, nil); e == nil {
		t.Fatal("duplicate preview accepted")
	}
	catMust(t, confirmMissingRepair(ctx, r, testPodcastID, testEpisodeID, p.Transaction, p.Token, nil))
	repairBytes(t, path, data)
	assertExactHistory(t, r, p.Transaction, data)
	if e = confirmMissingRepair(ctx, r, testPodcastID, testEpisodeID, p.Transaction, p.Token, nil); e == nil {
		t.Fatal("approval replay accepted")
	}
	repairBytes(t, filepath.Join(backup, "media", "Example", testFinalName), data)
	repairBytes(t, filepath.Join(filepath.Dir(path), "historical.mp3"), []byte("historical bytes"))
}
func TestMissingRepairRestarts(t *testing.T) {
	for _, step := range []string{"after-repair-approval", "before-repair-link", "after-repair-link", "before-repair-directory-sync", "after-repair-directory-sync", "before-repair-history", "after-repair-history", "before-repair-stage-unlink", "after-repair-stage-unlink", "after-repair-stage-sync"} {
		t.Run(step, func(t *testing.T) {
			ctx := t.Context()
			r, cfg, backup, path, data := missingRepairFixture(t)
			p, e := previewMissingRepair(ctx, r, testPodcastID, testEpisodeID, backup, nil)
			catMust(t, e)
			fault := errors.New("synthetic interruption")
			hit := false
			e = confirmMissingRepair(ctx, r, testPodcastID, testEpisodeID, p.Transaction, p.Token, func(s string) error {
				if s == step {
					hit = true
					return fault
				}
				return nil
			})
			if !hit || !errors.Is(e, fault) {
				t.Fatalf("fault not reached: %v", e)
			}
			catMust(t, r.Close())
			for range 2 {
				reopened, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
				catMust(t, e)
				catMust(t, recoverAcquisitions(ctx, reopened))
				repairBytes(t, path, data)
				assertExactHistory(t, reopened, p.Transaction, data)
				catMust(t, reopened.Close())
			}
			repairBytes(t, filepath.Join(backup, "media", "Example", testFinalName), data)
		})
	}
}
func TestMissingRepairRefusesChangedEvidence(t *testing.T) {
	for _, kind := range []string{"foreign-final", "foreign-stage", "parent-replaced", "stale-generation", "expiry", "cancel", "damaged", "backup-mismatch"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			r, cfg, backup, path, data := missingRepairFixture(t)
			if kind == "damaged" {
				catMust(t, os.WriteFile(path, []byte("damage"), 0640))
				if _, e := previewMissingRepair(ctx, r, testPodcastID, testEpisodeID, backup, nil); e == nil {
					t.Fatal("damaged path accepted")
				}
				repairBytes(t, path, []byte("damage"))
				catalogueCount(t, r.catalogue, "intents", 0)
				return
			}
			if kind == "backup-mismatch" {
				bad := append([]byte(nil), data...)
				bad[0] ^= 1
				catMust(t, os.WriteFile(filepath.Join(backup, "media", "Example", testFinalName), bad, 0640))
				if _, _, e := planMissingRepair(ctx, r, testPodcastID, testEpisodeID, backup); e == nil {
					t.Fatal("mismatching backup accepted")
				}
				if _, e := previewMissingRepair(ctx, r, testPodcastID, testEpisodeID, backup, nil); e == nil {
					t.Fatal("mismatching preview accepted")
				}
				repairAbsent(t, path)
				return
			}
			p, e := previewMissingRepair(ctx, r, testPodcastID, testEpisodeID, backup, nil)
			catMust(t, e)
			v, e := loadRepair(ctx, r.catalogue, p.Transaction)
			catMust(t, e)
			switch kind {
			case "foreign-final":
				catMust(t, os.WriteFile(path, data, 0640))
			case "foreign-stage":
				stage := filepath.Join(cfg.MediaDir, archivePrivate, archiveStaging, v.stage)
				catMust(t, os.Rename(stage, stage+".saved"))
				catMust(t, os.WriteFile(stage, data, 0640))
			case "parent-replaced":
				catMust(t, os.Rename(filepath.Dir(path), filepath.Dir(path)+"-saved"))
				catMust(t, os.Mkdir(filepath.Dir(path), 0750))
			case "stale-generation":
				catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
					return exactlyOne(tx.Exec(`UPDATE podcasts SET generation=generation+1 WHERE podcast_id=?`, testPodcastID))
				}))
			case "expiry":
				catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
					return exactlyOne(tx.Exec(`UPDATE intents SET preview_expires_at=946684800000 WHERE txn_id=?`, p.Transaction))
				}))
			case "cancel":
				catMust(t, cancelRepairPreview(ctx, r, v))
				catalogueCount(t, r.catalogue, "intents", 0)
				repairAbsent(t, path)
				return
			}
			if e = confirmMissingRepair(ctx, r, testPodcastID, testEpisodeID, p.Transaction, p.Token, nil); e == nil {
				t.Fatal("changed evidence accepted")
			}
			catalogueCount(t, r.catalogue, "repair_history", 0)
			if kind == "foreign-final" {
				repairBytes(t, path, data)
			} else {
				repairAbsent(t, path)
			}
			if kind == "expiry" {
				catMust(t, recoverAcquisitions(ctx, r))
				catalogueCount(t, r.catalogue, "intents", 0)
			}
		})
	}
}
func TestMissingRepairPreviewInterruptions(t *testing.T) {
	for _, step := range []string{"after-preview-intent", "after-preview-create", "after-preview-identity", "after-preview-sync", "after-preview-ready"} {
		t.Run(step, func(t *testing.T) {
			ctx := t.Context()
			r, cfg, backup, path, _ := missingRepairFixture(t)
			fault := errors.New("synthetic interruption")
			hit := false
			_, e := previewMissingRepair(ctx, r, testPodcastID, testEpisodeID, backup, func(s string) error {
				if s == step {
					hit = true
					return fault
				}
				return nil
			})
			if !hit || !errors.Is(e, fault) {
				t.Fatalf("fault not reached: %v", e)
			}
			repairAbsent(t, path)
			catMust(t, r.Close())
			for range 2 {
				reopened, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
				catMust(t, e)
				catMust(t, recoverAcquisitions(ctx, reopened))
				repairAbsent(t, path)
				catalogueCount(t, reopened.catalogue, "repair_history", 0)
				if step == "after-preview-intent" || step == "after-preview-identity" || step == "after-preview-sync" {
					// A positively identified, unapproved partial can be
					// cancelled safely; pre-identity scratch remains held.
					catalogueCount(t, reopened.catalogue, "intents", 0)
				} else {
					catalogueCount(t, reopened.catalogue, "intents", 1)
				}
				catMust(t, reopened.Close())
			}
		})
	}
}
func TestMissingRepairCopiedIntentHeld(t *testing.T) {
	for _, logical := range []bool{false, true} {
		t.Run(map[bool]string{true: "logical", false: "native"}[logical], func(t *testing.T) {
			ctx := t.Context()
			r, cfg, backup, path, data := missingRepairFixture(t)
			p, e := previewMissingRepair(ctx, r, testPodcastID, testEpisodeID, backup, nil)
			catMust(t, e)
			fault := errors.New("synthetic interruption")
			e = confirmMissingRepair(ctx, r, testPodcastID, testEpisodeID, p.Transaction, p.Token, func(s string) error {
				if s == "after-repair-link" {
					return fault
				}
				return nil
			})
			if !errors.Is(e, fault) {
				t.Fatal(e)
			}
			repairBytes(t, path, data)
			catMust(t, r.Close())
			snapshot := privateTestDir(t, filepath.Join(t.TempDir(), "interrupted"))
			catMust(t, backupArchive(ctx, cfg, snapshot, false))
			target := t.TempDir()
			cfg.ConfigDir = privateTestDir(t, filepath.Join(target, "config"))
			cfg.MediaDir = testRestoreMediaDir(t, filepath.Join(target, "media"), cfg.MediaPermissionProfile)
			catMust(t, restoreArchiveMode(ctx, cfg, snapshot, false, logical))
			reopened, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
			catMust(t, e)
			defer reopened.Close()
			catMust(t, recoverAcquisitions(ctx, reopened))
			v, e := loadRepair(ctx, reopened.catalogue, p.Transaction)
			catMust(t, e)
			if v.hold != "restored-identity-unverified" {
				t.Fatal(v.hold)
			}
			catalogueCount(t, reopened.catalogue, "repair_history", 0)
			repairBytes(t, filepath.Join(cfg.MediaDir, "Example", testFinalName), data)
			repairBytes(t, filepath.Join(cfg.MediaDir, archivePrivate, archiveStaging, v.stage), data)
		})
	}
}

func TestRepairReadOnlyPlan(t *testing.T) {
	ctx := t.Context()
	r, cfg, backup, path, _ := missingRepairFixture(t)
	catMust(t, r.Close())
	db := filepath.Join(cfg.ConfigDir, catalogueName)
	before, e := os.ReadFile(db)
	catMust(t, e)
	readOnly, _, e := openConfiguredArchiveMode(ctx, cfg, false, true)
	catMust(t, e)
	_, _, e = planMissingRepair(ctx, readOnly, testPodcastID, testEpisodeID, backup)
	catMust(t, e)
	if e = readOnly.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`UPDATE episodes SET verification_status='missing'`); return e }); e == nil {
		t.Fatal("dry-run handle wrote")
	}
	catMust(t, readOnly.Close())
	repairBytes(t, db, before)
	repairAbsent(t, path)
	repairAbsent(t, db+"-journal")
	catMust(t, os.WriteFile(db+"-journal", []byte("unverified journal"), 0600))
	if r, _, e := openConfiguredArchiveMode(ctx, cfg, false, true); e == nil {
		r.Close()
		t.Fatal("dry run opened journaled database")
	}
	repairBytes(t, db+"-journal", []byte("unverified journal"))
	repairBytes(t, db, before)
}

// This seam permits exercising the real Linux exchange syscall on a synthetic
// same-mount filesystem. It does not qualify that filesystem for production.
func syntheticExchange(stage, target *os.File) error {
	a, e := mountIdentity(stage)
	b, e2 := mountIdentity(target)
	if e != nil || e2 != nil || a != b {
		return errRepairUnsupported
	}
	return nil
}
func TestDamagedRepairExchangeRestarts(t *testing.T) {
	for _, step := range []string{"", "after-repair-approval", "before-repair-exchange", "after-repair-exchange", "before-repair-directory-sync", "after-repair-final-directory-sync", "after-repair-directory-sync", "after-repair-exchanged-commit", "before-repair-history", "after-repair-history", "before-repair-stage-unlink", "after-repair-stage-unlink", "after-repair-stage-sync"} {
		t.Run(step, func(t *testing.T) {
			ctx := t.Context()
			r, cfg, backup, path, data := missingRepairFixture(t)
			old := []byte("damaged original")
			if step == "after-repair-exchange" {
				old = []byte{}
			}
			catMust(t, os.WriteFile(path, old, 0640))
			catMust(t, os.Chmod(path, 0640))
			d, e := verificationOpen(r.media, "Example", unix.O_DIRECTORY)
			catMust(t, e)
			qualification := qualifiedRepairExchange(r.staging, d)
			d.Close()
			if qualification != nil {
				if _, e := previewExactRepair(ctx, r, testPodcastID, testEpisodeID, backup, "damaged-exact", qualifiedRepairExchange, nil); e == nil {
					t.Fatal("unqualified exchange allowed")
				}
				catalogueCount(t, r.catalogue, "intents", 0)
				repairBytes(t, path, old)
			}
			p, e := previewExactRepair(ctx, r, testPodcastID, testEpisodeID, backup, "damaged-exact", syntheticExchange, nil)
			catMust(t, e)
			repairBytes(t, path, old)
			fault := errors.New("synthetic exchange interruption")
			hit := false
			e = confirmExactRepair(ctx, r, testPodcastID, testEpisodeID, p.Transaction, p.Token, "damaged-exact", syntheticExchange, func(s string) error {
				if s == step {
					hit = true
					return fault
				}
				return nil
			})
			if step == "" {
				catMust(t, e)
			} else if !hit || !errors.Is(e, fault) {
				t.Fatalf("fault not reached: %v", e)
			}
			if step != "" {
				if step == "after-repair-approval" || step == "before-repair-exchange" {
					repairBytes(t, path, old)
				} else {
					repairBytes(t, path, data)
					if step != "after-repair-stage-unlink" && step != "after-repair-stage-sync" {
						repairBytes(t, filepath.Join(cfg.MediaDir, archivePrivate, archiveStaging, p.Transaction+".mp3"), old)
					}
				}
			}
			catMust(t, r.Close())
			for range 2 {
				rr, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
				catMust(t, e)
				if step != "" {
					e = recoverRepairWithQualification(ctx, rr, p.Transaction, syntheticExchange)
					if !errors.Is(e, sql.ErrNoRows) {
						catMust(t, e)
					}
				}
				catMust(t, inventoryStagingHolds(ctx, rr))
				repairBytes(t, path, data)
				assertExactHistory(t, rr, p.Transaction, data)
				catMust(t, rr.catalogue.read(ctx, func(c *sql.Conn) error {
					var h string
					var size int64
					e := c.QueryRowContext(ctx, `SELECT damaged_sha256,damaged_size FROM repair_history WHERE txn_id=?`, p.Transaction).Scan(&h, &size)
					if e == nil && (h != catalogueDigest(old) || size != int64(len(old))) {
						t.Fatal("damaged provenance lost")
					}
					return e
				}))
				catMust(t, rr.Close())
			}
			repairBytes(t, filepath.Join(backup, "media", "Example", testFinalName), data)
		})
	}
}
