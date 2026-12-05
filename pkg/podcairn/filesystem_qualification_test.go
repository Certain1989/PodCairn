package podcairn

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// Run only on an explicitly selected disposable ext4/XFS test mount. A
// requested qualification cannot silently fall back to synthetic exchange.
func TestCompanionActualFilesystemRepair(t *testing.T) {
	fs := os.Getenv("PODCAIRN_REQUIRE_FILESYSTEM")
	if fs == "" {
		t.Skip("requires an isolated ext4 or XFS test mount")
	}
	var magic int64
	switch fs {
	case "ext4":
		magic = unix.EXT4_SUPER_MAGIC
	case "xfs":
		magic = unix.XFS_SUPER_MAGIC
	default:
		t.Fatal("unexpected filesystem qualification request")
	}
	var st unix.Statfs_t
	tmp := t.TempDir()
	catMust(t, unix.Statfs(tmp, &st))
	if int64(st.Type) != magic {
		t.Fatalf("requested %s, got filesystem magic %#x", fs, st.Type)
	}
	t.Logf("verified test data filesystem %s (magic %#x)", fs, st.Type)
	ctx := context.Background()
	cfg, backup, asset, original := companionRepairFixture(t)
	t.Setenv("REPAIR_BACKUP_DIR", backup)
	for _, step := range []string{"companion-repair-before-publication", "companion-repair-after-publication", "companion-repair-committed"} {
		t.Run(step, func(t *testing.T) {
			target := emptyRestoreTargets(t, cfg)
			catMust(t, restoreArchive(ctx, target, backup, false))
			path := companionRepairPath(target, asset)
			catMust(t, os.WriteFile(path, []byte("Damaged synthetic transcript"), privateFileMode))
			r, e := acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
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
			cmd.Env = append(os.Environ(), "PODCAIRN_TEST_COMPANION_REPAIR=1", "PODCAIRN_TEST_CONFIG="+target.ConfigDir, "PODCAIRN_TEST_MEDIA="+target.MediaDir, "PODCAIRN_TEST_REPAIR_REQUEST="+string(raw), "PODCAIRN_TEST_STEP="+step)
			out, e := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(e, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("child was not killed: %v %s", e, out)
			}
			for range 2 {
				r, e := acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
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
