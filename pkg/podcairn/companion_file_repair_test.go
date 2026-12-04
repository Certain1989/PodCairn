package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// Synthetic filesystem tests exercise Linux exchange and journal recovery;
// only the production qualification function may authorize a real repair.
func syntheticCompanionExchange(_, _ *os.File) error { return nil }

func companionRepairFixture(t *testing.T) (Config, string, string, []byte) {
	t.Helper()
	return companionRepairFixtureBody(t, largeCompanionFixture())
}

func companionRepairFixtureBody(t *testing.T, original []byte) (Config, string, string, []byte) {
	t.Helper()
	ctx := context.Background()
	r, media := companionPendingFixture(t, `<podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/>`)
	config, e := os.Readlink(anchorDir(r.config))
	catMust(t, e)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", DownloadWorkers: 1, PollInterval: time.Hour}
	catMust(t, writeArchiveConfig(r, cfg, true))
	catMust(t, runCompanionBoundaryBody(t, r, original, nil))
	var asset string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT asset_id FROM companion_files`).Scan(&asset)
	}))
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	return cfg, backup, asset, original
}
func companionRepairPath(cfg Config, asset string) string {
	return filepath.Join(cfg.MediaDir, archivePrivate, protectedFolder(testPodcastID), companionFilename(asset))
}
func TestCompanionFileRepairNative(t *testing.T) {
	t.Run("large", func(t *testing.T) { testCompanionFileRepairNative(t, largeCompanionFixture()) })
	t.Run("small", func(t *testing.T) { testCompanionFileRepairNative(t, []byte("Small synthetic transcript.")) })
}

func testCompanionFileRepairNative(t *testing.T, body []byte) {
	ctx := context.Background()
	cfg, backup, asset, original := companionRepairFixtureBody(t, body)
	t.Setenv("REPAIR_BACKUP_DIR", backup)
	path := companionRepairPath(cfg, asset)
	catMust(t, os.Remove(path))
	req := localRequest{Archive: publicID(testPodcastID), Companion: asset, RepairMode: "missing-exact"}
	command := func(action string) (companionRepairReport, error) {
		t.Helper()
		req.Action = action
		raw, e := json.Marshal(req)
		catMust(t, e)
		var out bytes.Buffer
		e = runLocalWithMount(cfg, false, bytes.NewReader(raw), &out, false)
		var v companionRepairReport
		if out.Len() > 0 {
			catMust(t, json.Unmarshal(out.Bytes(), &v))
		}
		return v, e
	}
	plan, e := command("companion-repair-plan")
	catMust(t, e)
	if plan.Status != "exact-backup-available" || plan.Expected != catalogueDigest(original) {
		t.Fatal(plan)
	}
	preview, e := command("companion-repair-preview")
	catMust(t, e)
	req.Transaction = preview.Transaction
	req.Token = preview.Token
	req.Confirm = true
	r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	list, e := listRepairCompanions(ctx, r.catalogue, testPodcastID, "")
	catMust(t, e)
	if len(list.Rows) != 1 || list.Rows[0].RepairTransaction != preview.Transaction || list.Rows[0].RepairState != "preview" {
		t.Fatal(list)
	}
	catMust(t, r.Close())
	// A byte-equal foreign destination is not the prepared inode.
	catMust(t, os.WriteFile(path, original, privateFileMode))
	before, e := os.Stat(path)
	catMust(t, e)
	if _, e = command("companion-repair-confirm"); e == nil {
		t.Fatal("foreign occupant accepted")
	}
	after, e := os.Stat(path)
	catMust(t, e)
	if !os.SameFile(before, after) {
		t.Fatal("foreign occupant replaced")
	}
	catMust(t, os.Remove(path))
	req.Token = "00000000000000000000000000000000"
	if _, e = command("companion-repair-confirm"); e == nil {
		t.Fatal("wrong token accepted")
	}
	req.Token = preview.Token
	r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE podcasts SET generation=generation+1 WHERE podcast_id=?`, testPodcastID)
		return e
	}))
	catMust(t, r.Close())
	if _, e = command("companion-repair-confirm"); e == nil {
		t.Fatal("stale scope accepted")
	}
	_, e = command("companion-repair-cancel")
	catMust(t, e)
	preview, e = command("companion-repair-preview")
	catMust(t, e)
	req.Transaction = preview.Transaction
	req.Token = preview.Token
	result, e := command("companion-repair-confirm")
	catMust(t, e)
	if result.Status != "restored" {
		t.Fatal(result)
	}
	repairBytes(t, path, original)
	if _, e = command("companion-repair-confirm"); e == nil {
		t.Fatal("replay accepted")
	}
	r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	catalogueCount(t, r.catalogue, "companion_file_repairs", 0)
	catalogueCount(t, r.catalogue, "companion_file_repair_history", 1)
	st, _, e := verifyCompanion(ctx, r, testPodcastID, asset, verificationPassBytes)
	catMust(t, e)
	if st != "verified" {
		t.Fatal(st)
	}
	catMust(t, r.Close())
	// Real native backup/restore preserves the restored original and evidence.
	repairedBackup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, repairedBackup, false))
	target := emptyRestoreTargets(t, cfg)
	catMust(t, restoreArchiveMode(ctx, target, repairedBackup, false, true))
	rest, e := acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
	catMust(t, e)
	defer rest.Close()
	repairBytes(t, companionRepairPath(target, asset), original)
	catalogueCount(t, rest.catalogue, "companion_file_repair_history", 1)
}
func TestCompanionFileRepairKillHelper(t *testing.T) {
	if os.Getenv("PODCAIRN_TEST_COMPANION_REPAIR") != "1" {
		return
	}
	ctx := context.Background()
	r, e := acquireArchiveRoots(ctx, os.Getenv("PODCAIRN_TEST_CONFIG"), os.Getenv("PODCAIRN_TEST_MEDIA"), false)
	catMust(t, e)
	defer r.Close()
	var req localRequest
	catMust(t, json.Unmarshal([]byte(os.Getenv("PODCAIRN_TEST_REPAIR_REQUEST")), &req))
	qualify := syntheticCompanionExchange
	if os.Getenv("PODCAIRN_REQUIRE_FILESYSTEM") != "" {
		qualify = qualifiedRepairExchange
	}
	_, e = runLocalCompanionFileRepair(ctx, r, testPodcastID, req, qualify, func(step string) error {
		if step == os.Getenv("PODCAIRN_TEST_STEP") {
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		}
		return nil
	})
	t.Fatal("kill point not reached", e)
}
func TestCompanionFileRepairInterruption(t *testing.T) {
	ctx := context.Background()
	cfg, backup, asset, original := companionRepairFixture(t)
	t.Setenv("REPAIR_BACKUP_DIR", backup)
	damaged := []byte("Damaged synthetic transcript")
	cases := []struct{ mode, step string }{
		{"missing-exact", "companion-repair-intent"}, {"missing-exact", "companion-repair-created"}, {"missing-exact", "companion-repair-identified"}, {"missing-exact", "companion-repair-preview"}, {"missing-exact", "companion-repair-approved"}, {"missing-exact", "companion-repair-after-publication"}, {"missing-exact", "companion-repair-committed"}, {"damaged-exact", "companion-repair-before-publication"}, {"damaged-exact", "companion-repair-after-publication"}, {"damaged-exact", "companion-repair-committed"}, {"damaged-exact", "companion-repair-before-cleanup"}, {"damaged-exact", "companion-repair-after-cleanup"},
	}
	for _, tc := range cases {
		t.Run(tc.mode+"/"+tc.step, func(t *testing.T) {
			target := emptyRestoreTargets(t, cfg)
			catMust(t, restoreArchive(ctx, target, backup, false))
			path := companionRepairPath(target, asset)
			if tc.mode == "missing-exact" {
				catMust(t, os.Remove(path))
			} else {
				catMust(t, os.WriteFile(path, damaged, privateFileMode))
			}
			r, e := acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
			catMust(t, e)
			req := localRequest{Companion: asset, RepairMode: tc.mode, Action: "companion-repair-preview"}
			beforeApproval := tc.step == "companion-repair-intent" || tc.step == "companion-repair-created" || tc.step == "companion-repair-identified" || tc.step == "companion-repair-preview"
			if !beforeApproval {
				v, e := runLocalCompanionFileRepair(ctx, r, testPodcastID, req, syntheticCompanionExchange, nil)
				catMust(t, e)
				req.Action = "companion-repair-confirm"
				req.Transaction = v.Transaction
				req.Token = v.Token
				req.Confirm = true
			}
			catMust(t, r.Close())
			raw, e := json.Marshal(req)
			catMust(t, e)
			cmd := exec.Command(os.Args[0], "-test.run=^TestCompanionFileRepairKillHelper$")
			cmd.Env = append(os.Environ(), "PODCAIRN_TEST_COMPANION_REPAIR=1", "PODCAIRN_TEST_CONFIG="+target.ConfigDir, "PODCAIRN_TEST_MEDIA="+target.MediaDir, "PODCAIRN_TEST_REPAIR_REQUEST="+string(raw), "PODCAIRN_TEST_STEP="+tc.step)
			out, e := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(e, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("child was not killed: %v %s", e, out)
			}
			for i := range 2 {
				r, e = acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
				catMust(t, e)
				var txn string
				e = r.catalogue.read(ctx, func(q *sql.Conn) error {
					return q.QueryRowContext(ctx, `SELECT txn_id FROM companion_file_repairs`).Scan(&txn)
				})
				if e == nil {
					e = reconcileCompanionFileRepair(ctx, r, txn, syntheticCompanionExchange)
					if tc.step == "companion-repair-created" {
						if !errors.Is(e, errRepairHeld) {
							t.Fatal("unidentified staging not held", e)
						}
					} else {
						catMust(t, e)
					}
				} else if !errors.Is(e, sql.ErrNoRows) {
					t.Fatal(e)
				}
				if beforeApproval {
					if _, e = os.Stat(path); !errors.Is(e, os.ErrNotExist) {
						t.Fatal("unapproved publication", e)
					}
					catalogueCount(t, r.catalogue, "companion_file_repair_history", 0)
					switch tc.step {
					case "companion-repair-created":
						v, e := loadCompanionFileRepair(ctx, r.catalogue, txn)
						catMust(t, e)
						if !v.held || v.stage.inode != "" {
							t.Fatal("invented identity")
						}
						f, e := inspectIntentFile(r.staging, companionRepairStage(txn))
						catMust(t, e)
						if f == nil || f.size != 0 {
							t.Fatal("unowned stage removed")
						}
						f.close()
					case "companion-repair-preview":
						if i == 0 {
							v, e := loadCompanionFileRepair(ctx, r.catalogue, txn)
							catMust(t, e)
							if v.phase != "preview" {
								t.Fatal(v.phase)
							}
							catMust(t, cancelCompanionFileRepair(ctx, r, v))
						}
					default:
						catalogueCount(t, r.catalogue, "companion_file_repairs", 0)
					}
				} else {
					repairBytes(t, path, original)
					catalogueCount(t, r.catalogue, "companion_file_repairs", 0)
					catalogueCount(t, r.catalogue, "companion_file_repair_history", 1)
					if _, e = os.Stat(filepath.Join(target.MediaDir, archivePrivate, archiveStaging, companionRepairStage(req.Transaction))); !errors.Is(e, os.ErrNotExist) {
						t.Fatal("cleanup incomplete", e)
					}
				}
				catMust(t, r.Close())
			}
		})
	}
}

func TestCompanionFileRepairCopiedJournalHeld(t *testing.T) {
	ctx := context.Background()
	cfg, backup, asset, original := companionRepairFixture(t)
	t.Setenv("REPAIR_BACKUP_DIR", backup)
	path := companionRepairPath(cfg, asset)
	damaged := []byte("Damaged synthetic transcript")
	catMust(t, os.WriteFile(path, damaged, privateFileMode))
	r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	req := localRequest{Action: "companion-repair-plan", Companion: asset, RepairMode: "damaged-exact"}
	if d, e := protectedDirectory(ctx, r, testPodcastID, false); e == nil {
		qual := qualifiedRepairExchange(r.staging, d)
		d.Close()
		if qual != nil {
			report, e := runLocalCompanionFileRepair(ctx, r, testPodcastID, req, qualifiedRepairExchange, nil)
			if !errors.Is(e, errRepairUnsupported) || report.Status != "exchange-unqualified" {
				t.Fatal(report, e)
			}
		}
	} else {
		t.Fatal(e)
	}
	req.Action = "companion-repair-preview"
	v, e := runLocalCompanionFileRepair(ctx, r, testPodcastID, req, syntheticCompanionExchange, nil)
	catMust(t, e)
	req.Action = "companion-repair-confirm"
	req.Transaction = v.Transaction
	req.Token = v.Token
	req.Confirm = true
	interrupted := errors.New("synthetic interruption")
	_, e = runLocalCompanionFileRepair(ctx, r, testPodcastID, req, syntheticCompanionExchange, func(step string) error {
		if step == "companion-repair-committed" {
			return interrupted
		}
		return nil
	})
	if !errors.Is(e, interrupted) {
		t.Fatal(e)
	}
	repairBytes(t, path, original)
	stage := filepath.Join(cfg.MediaDir, archivePrivate, archiveStaging, companionRepairStage(req.Transaction))
	repairBytes(t, stage, damaged)
	catMust(t, r.Close())
	inFlight := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, inFlight, false))
	for _, logical := range []bool{false, true} {
		target := emptyRestoreTargets(t, cfg)
		catMust(t, restoreArchiveMode(ctx, target, inFlight, false, logical))
		rest, e := acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
		catMust(t, e)
		catMust(t, recoverAcquisitions(ctx, rest))
		intent, e := loadCompanionFileRepair(ctx, rest.catalogue, req.Transaction)
		catMust(t, e)
		if !intent.restored || intent.phase != "cleanup" {
			t.Fatal("copied authority was adopted", intent)
		}
		repairBytes(t, companionRepairPath(target, asset), original)
		repairBytes(t, filepath.Join(target.MediaDir, archivePrivate, archiveStaging, companionRepairStage(req.Transaction)), damaged)
		if e = reconcileCompanionFileRepair(ctx, rest, req.Transaction, syntheticCompanionExchange); !errors.Is(e, errRepairHeld) {
			t.Fatal(e)
		}
		catMust(t, rest.Close())
	}
	r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	defer r.Close()
	catMust(t, reconcileCompanionFileRepair(ctx, r, req.Transaction, syntheticCompanionExchange))
	catalogueCount(t, r.catalogue, "companion_file_repairs", 0)
	catalogueCount(t, r.catalogue, "companion_file_repair_history", 1)
}
