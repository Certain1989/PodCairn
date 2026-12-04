package podcairn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func cloneCommand(t *testing.T, cfg Config, req localRequest) (companionCloneReport, error) {
	t.Helper()
	raw, e := json.Marshal(req)
	catMust(t, e)
	var out bytes.Buffer
	e = runLocalWithMount(cfg, false, bytes.NewReader(raw), &out, false)
	var report companionCloneReport
	if out.Len() > 0 {
		catMust(t, json.Unmarshal(out.Bytes(), &report))
	}
	return report, e
}

func TestCompanionAcquisitionCloneReconciliation(t *testing.T) {
	ctx := context.Background()
	stop := errors.New("synthetic interruption")
	for _, step := range []string{"companion-created", "companion-identified", "companion-prepared", "companion-published"} {
		t.Run(step, func(t *testing.T) {
			r, media := companionPendingFixture(t, `<podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/>`)
			config, e := os.Readlink(anchorDir(r.config))
			catMust(t, e)
			cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", DownloadWorkers: 1, PollInterval: time.Hour}
			catMust(t, writeArchiveConfig(r, cfg, true))
			e = runCompanionBoundary(t, r, func(s string) error {
				if s == step {
					return stop
				}
				return nil
			})
			if !errors.Is(e, stop) {
				t.Fatal(e)
			}
			v, e := loadCompanionFileIntent(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			catMust(t, r.Close())
			backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
			catMust(t, backupArchive(ctx, cfg, backup, false))
			t.Setenv("REPAIR_BACKUP_DIR", backup)
			for _, logical := range []bool{false, true} {
				target := emptyRestoreTargets(t, cfg)
				catMust(t, restoreArchiveMode(ctx, target, backup, false, logical))
				req := localRequest{Archive: publicID(testPodcastID), Action: "companion-clone-plan", RepairMode: "acquisition", Transaction: v.stage}
				report, e := cloneCommand(t, target, req)
				if step == "companion-created" {
					if e == nil {
						t.Fatal("unknown copied scratch authorized")
					}
					st, e := os.Stat(filepath.Join(target.MediaDir, archivePrivate, archiveStaging, v.stage))
					catMust(t, e)
					if st.Size() != 0 {
						t.Fatal("unknown scratch changed")
					}
					continue
				}
				catMust(t, e)
				if report.Status != "awaiting-confirmation" || !validCompanionID(report.Token) {
					t.Fatal(report)
				}
				req.Action = "companion-clone-confirm"
				req.Token = report.Token
				if _, e = cloneCommand(t, target, req); e == nil {
					t.Fatal("unconfirmed clone operation allowed")
				}
				req.Confirm = true
				req.Token = string(bytes.Repeat([]byte("0"), 64))
				if _, e = cloneCommand(t, target, req); e == nil {
					t.Fatal("wrong proof accepted")
				}
				req.Token = report.Token
				if step == "companion-prepared" { // Byte-equal unexpected destination must never be adopted.
					name := companionRepairPath(target, v.asset)
					catMust(t, os.WriteFile(name, largeCompanionFixture(), privateFileMode))
					if _, e = cloneCommand(t, target, req); e == nil {
						t.Fatal("unknown destination adopted")
					}
					repairBytes(t, name, largeCompanionFixture())
					catMust(t, os.Remove(name))
				}
				report, e = cloneCommand(t, target, req)
				catMust(t, e)
				if report.Status != "reconciled" {
					t.Fatal(report)
				}
				if _, e = cloneCommand(t, target, req); e == nil {
					t.Fatal("approval replayed")
				}
				for range 2 {
					rest, e := acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
					catMust(t, e)
					catMust(t, recoverAcquisitions(ctx, rest))
					catalogueCount(t, rest.catalogue, "companion_file_intents", 0)
					catalogueCount(t, rest.catalogue, "companion_clone_rebindings", 1)
					if step == "companion-identified" {
						catalogueCount(t, rest.catalogue, "companion_files", 0)
					} else {
						catalogueCount(t, rest.catalogue, "companion_files", 1)
						repairBytes(t, companionRepairPath(target, v.asset), largeCompanionFixture())
					}
					catMust(t, rest.Close())
				}
			}
		})
	}
}

func TestCompanionRepairCloneReconciliation(t *testing.T) {
	ctx := context.Background()
	stop := errors.New("synthetic interruption")
	for _, phase := range []string{"preview", "approved", "published", "cleanup"} {
		t.Run(phase, func(t *testing.T) {
			cfg, backup, asset, original := companionRepairFixture(t)
			t.Setenv("REPAIR_BACKUP_DIR", backup)
			damaged := []byte("Damaged synthetic transcript")
			catMust(t, os.WriteFile(companionRepairPath(cfg, asset), damaged, privateFileMode))
			r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
			catMust(t, e)
			req := localRequest{Action: "companion-repair-preview", Companion: asset, RepairMode: "damaged-exact"}
			report, e := runLocalCompanionFileRepair(ctx, r, testPodcastID, req, syntheticCompanionExchange, nil)
			catMust(t, e)
			req.Action = "companion-repair-confirm"
			req.Transaction = report.Transaction
			req.Token = report.Token
			req.Confirm = true
			if phase != "preview" {
				step := map[string]string{"approved": "companion-repair-approved", "published": "companion-repair-after-publication", "cleanup": "companion-repair-committed"}[phase]
				_, e = runLocalCompanionFileRepair(ctx, r, testPodcastID, req, syntheticCompanionExchange, func(s string) error {
					if s == step {
						return stop
					}
					return nil
				})
				if !errors.Is(e, stop) {
					t.Fatal(e)
				}
			}
			catMust(t, r.Close())
			inFlight := privateTestDir(t, filepath.Join(t.TempDir(), "inflight"))
			catMust(t, backupArchive(ctx, cfg, inFlight, false))
			t.Setenv("REPAIR_BACKUP_DIR", inFlight)
			for _, logical := range []bool{false, true} {
				target := emptyRestoreTargets(t, cfg)
				catMust(t, restoreArchiveMode(ctx, target, inFlight, false, logical))
				rest, e := acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
				catMust(t, e)
				catMust(t, recoverAcquisitions(ctx, rest))
				clone := localRequest{Action: "companion-clone-plan", RepairMode: "repair", Companion: asset, Transaction: req.Transaction}
				p, e := runCompanionClone(ctx, rest, testPodcastID, clone, syntheticCompanionExchange, nil)
				catMust(t, e)
				if p.Status != "awaiting-confirmation" {
					t.Fatal(p)
				}
				scratch := filepath.Join(target.MediaDir, archivePrivate, archiveStaging, companionRepairStage(req.Transaction))
				b, e := os.ReadFile(scratch)
				catMust(t, e)
				clone.Action = "companion-clone-confirm"
				clone.Confirm = true
				clone.Token = p.Token
				// A same-size altered file invalidates the plan before any mutation.
				changed := append([]byte(nil), b...)
				changed[0] ^= 1
				catMust(t, os.WriteFile(scratch, changed, privateFileMode))
				if _, e = runCompanionClone(ctx, rest, testPodcastID, clone, syntheticCompanionExchange, nil); e == nil {
					t.Fatal("changed scratch accepted")
				}
				repairBytes(t, scratch, changed)
				catMust(t, os.WriteFile(scratch, b, privateFileMode))
				p, e = runCompanionClone(ctx, rest, testPodcastID, clone, syntheticCompanionExchange, func(s string) error {
					if s == "companion-clone-rebound" {
						return stop
					}
					return nil
				})
				if !errors.Is(e, stop) {
					t.Fatal(p, e)
				}
				catMust(t, rest.Close())
				for range 2 {
					rest, e = acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
					catMust(t, e)
					e = reconcileCompanionFileRepair(ctx, rest, req.Transaction, syntheticCompanionExchange)
					if !errors.Is(e, os.ErrNotExist) && !errors.Is(e, errRepairHeld) && e != nil {
						t.Fatal(e)
					}
					catalogueCount(t, rest.catalogue, "companion_file_repairs", 0)
					catalogueCount(t, rest.catalogue, "companion_clone_rebindings", 1)
					if phase == "preview" {
						repairBytes(t, companionRepairPath(target, asset), damaged)
						catalogueCount(t, rest.catalogue, "companion_file_repair_history", 0)
					} else {
						repairBytes(t, companionRepairPath(target, asset), original)
						catalogueCount(t, rest.catalogue, "companion_file_repair_history", 1)
					}
					if _, e = os.Stat(scratch); !errors.Is(e, os.ErrNotExist) {
						t.Fatal("stage not reconciled", e)
					}
					catMust(t, rest.Close())
				}
			}
		})
	}
}

func TestCompanionMissingRepairCloneReconciliation(t *testing.T) {
	ctx := context.Background()
	cfg, backup, asset, original := companionRepairFixture(t)
	t.Setenv("REPAIR_BACKUP_DIR", backup)
	catMust(t, os.Remove(companionRepairPath(cfg, asset)))
	// A missing file with no journal is not a qualified backup.
	rejected := privateTestDir(t, filepath.Join(t.TempDir(), "unqualified"))
	if e := backupArchive(ctx, cfg, rejected, false); e == nil {
		t.Fatal("unproven missing target accepted")
	}
	r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	req := localRequest{Action: "companion-repair-preview", Companion: asset, RepairMode: "missing-exact"}
	v, e := runLocalCompanionFileRepair(ctx, r, testPodcastID, req, qualifiedRepairExchange, nil)
	catMust(t, e)
	req.Action = "companion-repair-confirm"
	req.Transaction = v.Transaction
	req.Token = v.Token
	req.Confirm = true
	stop := errors.New("synthetic interruption")
	_, e = runLocalCompanionFileRepair(ctx, r, testPodcastID, req, qualifiedRepairExchange, func(s string) error {
		if s == "companion-repair-approved" {
			return stop
		}
		return nil
	})
	if !errors.Is(e, stop) {
		t.Fatal(e)
	}
	catMust(t, r.Close())
	inFlight := privateTestDir(t, filepath.Join(t.TempDir(), "inflight"))
	catMust(t, backupArchive(ctx, cfg, inFlight, false))
	t.Setenv("REPAIR_BACKUP_DIR", inFlight)
	target := emptyRestoreTargets(t, cfg)
	catMust(t, restoreArchiveMode(ctx, target, inFlight, false, true))
	clone := localRequest{Archive: publicID(testPodcastID), Action: "companion-clone-plan", RepairMode: "repair", Companion: asset, Transaction: v.Transaction}
	p, e := cloneCommand(t, target, clone)
	catMust(t, e)
	clone.Action = "companion-clone-confirm"
	clone.Confirm = true
	clone.Token = p.Token
	p, e = cloneCommand(t, target, clone)
	catMust(t, e)
	if p.Status != "reconciled" {
		t.Fatal(p)
	}
	repairBytes(t, companionRepairPath(target, asset), original)
	rest, e := acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
	catMust(t, e)
	catMust(t, recoverAcquisitions(ctx, rest))
	catalogueCount(t, rest.catalogue, "companion_file_repairs", 0)
	catalogueCount(t, rest.catalogue, "companion_clone_rebindings", 1)
	catalogueCount(t, rest.catalogue, "companion_file_repair_history", 1)
	catMust(t, rest.Close())
	// The new ownership proof is portable evidence, not another active journal.
	second := privateTestDir(t, filepath.Join(t.TempDir(), "resolved"))
	catMust(t, backupArchive(ctx, target, second, false))
	third := emptyRestoreTargets(t, target)
	catMust(t, restoreArchiveMode(ctx, third, second, false, true))
	rest, e = acquireArchiveRoots(ctx, third.ConfigDir, third.MediaDir, false)
	catMust(t, e)
	catalogueCount(t, rest.catalogue, "companion_clone_rebindings", 1)
	catalogueCount(t, rest.catalogue, "companion_file_repairs", 0)
	catMust(t, rest.Close())
	repairBytes(t, companionRepairPath(third, asset), original)
}
