package podcairn

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// requestedFilesystem refuses a qualification that runs on another file system.
func requestedFilesystem(t *testing.T, name, path string) {
	t.Helper()
	magic, ok := map[string]int64{"ext4": unix.EXT4_SUPER_MAGIC, "xfs": unix.XFS_SUPER_MAGIC, "btrfs": unix.BTRFS_SUPER_MAGIC, "zfs": zfsMagic}[name]
	if !ok {
		t.Fatal("unexpected filesystem qualification request")
	}
	var st unix.Statfs_t
	catMust(t, unix.Statfs(path, &st))
	if st.Type != magic {
		t.Fatalf("requested %s, got filesystem magic %#x", name, st.Type)
	}
	t.Logf("verified test data filesystem %s (magic %#x)", name, st.Type)
}

// Run only on an explicitly selected disposable test mount. A
// requested qualification cannot silently fall back to synthetic exchange.
func TestCompanionActualFilesystemRepair(t *testing.T) {
	fs := os.Getenv("PODCAIRN_REQUIRE_FILESYSTEM")
	if fs == "" {
		t.Skip("requires an isolated filesystem test mount")
	}
	requestedFilesystem(t, fs, t.TempDir())
	ctx := t.Context()
	cfg, backup, asset, original := companionRepairFixture(t)
	cfg.RepairBackupDir = backup
	for _, step := range []string{"companion-repair-before-publication", "companion-repair-after-publication", "companion-repair-committed"} {
		t.Run(step, func(t *testing.T) {
			target := emptyRestoreTargets(t, cfg)
			catMust(t, restoreArchive(ctx, target, backup, false))
			path := companionRepairPath(target, asset)
			catMust(t, os.WriteFile(path, []byte("Damaged synthetic transcript"), privateFileMode))
			r, e := acquireConfiguredRoots(ctx, target, false, false, false)
			catMust(t, e)
			req := localRequest{Companion: asset, RepairMode: "damaged-exact", Action: "companion-repair-preview"}
			preview, e := runLocalCompanionFileRepair(ctx, r, testPodcastID, req, qualifiedRepairExchange, nil)
			catMust(t, e)
			req.Action = "companion-repair-confirm"
			req.Transaction, req.Token, req.Confirm = preview.Transaction, preview.Token, true
			catMust(t, r.Close())
			raw, e := json.Marshal(req)
			catMust(t, e)
			cmd := exec.Command(os.Args[0], "-test.run=^TestCompanionFileRepairKillHelper$")
			cmd.Env = append(os.Environ(), "PODCAIRN_TEST_COMPANION_REPAIR=1", "PODCAIRN_TEST_CONFIG="+target.ConfigDir, "REPAIR_BACKUP_DIR="+target.RepairBackupDir, "PODCAIRN_TEST_MEDIA="+target.MediaDir, "PODCAIRN_TEST_REPAIR_REQUEST="+string(raw), "PODCAIRN_TEST_STEP="+step)
			out, e := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(e, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("child was not killed: %v %s", e, out)
			}
			for range 2 {
				r, e := acquireConfiguredRoots(ctx, target, false, false, false)
				catMust(t, e)
				catMust(t, recoverAcquisitions(ctx, r))
				repairBytes(t, path, original)
				catalogueCount(t, r.catalogue, "companion_file_repairs", 0)
				catalogueCount(t, r.catalogue, "companion_file_repair_history", 1)
				_, e = os.Stat(filepath.Join(target.MediaDir, archivePrivate, archiveStaging, companionRepairStage(req.Transaction)))
				if !errors.Is(e, os.ErrNotExist) {
					t.Fatal("cleanup incomplete", e)
				}
				status, _, e := verifyCompanion(ctx, r, testPodcastID, asset, verificationPassBytes)
				catMust(t, e)
				if status != "verified" {
					t.Fatal(status)
				}
				catMust(t, r.Close())
			}
		})
	}
}
