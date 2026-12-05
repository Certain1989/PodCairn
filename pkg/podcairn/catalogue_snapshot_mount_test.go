package podcairn

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestCatalogueSnapshotMountHelper(t *testing.T) {
	base := os.Getenv("PODCAIRN_SNAPSHOT_TEST_ROOT")
	if base == "" {
		return
	}
	if os.Geteuid() != readerWriterUID || os.Getegid() != readerWriterGID {
		t.Fatal("wrong backup service identity")
	}
	unix.Umask(077)
	ctx := context.Background()
	cfg := remapConfig(filepath.Join(base, "config"), filepath.Join(base, "media"), "private")
	r, e := initializeEmptyArchive(ctx, cfg.ConfigDir, cfg.MediaDir, true, currentArchivePermissions("private"))
	catMust(t, e)
	catMust(t, writeArchiveConfig(r, cfg, true))
	seedCatalogue(t, r.catalogue)
	// The ordinary directory is private but is not a qualified mount.
	if s, e := openSnapshotStore(r, filepath.Join(base, "unmounted"), true); e == nil {
		s.close()
		t.Fatal("fallback directory admitted")
	}
	if pathExistsAt(r.config, catalogueSnapshotDir) {
		t.Fatal("fallback in config")
	}
	root := filepath.Join(base, "backup")
	s, e := openSnapshotStore(r, root, true)
	catMust(t, e)
	m, e := s.publish(ctx, time.Now(), nil)
	catMust(t, e)
	path := filepath.Join(root, catalogueSnapshotDir, m.name())
	catMust(t, s.prune(ctx, m, 1, nil))
	s.close()
	catMust(t, r.Close())
	catMust(t, os.Rename(filepath.Join(cfg.ConfigDir, catalogueName), filepath.Join(cfg.ConfigDir, "synthetic-original.sqlite")))
	catMust(t, restoreCatalogueSnapshot(ctx, cfg, path, true, nil))
	dst, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, true)
	catMust(t, e)
	defer dst.Close()
	catalogueCount(t, dst.catalogue, "episodes", 1)
}

// Only the disposable qualification supervisor mounts filesystems and sets
// ownership. All application code in the helper runs as a non-root identity.
func TestCatalogueSnapshotMountQualification(t *testing.T) {
	root := os.Getenv("PODCAIRN_READER_TEST_ROOT")
	if root == "" {
		t.Skip("requires disposable mounted snapshot qualification")
	}
	if os.Geteuid() != 0 || !filepath.IsAbs(root) {
		t.Fatal("requires privileged disposable test supervisor")
	}
	var st unix.Statfs_t
	catMust(t, unix.Statfs(root, &st))
	switch os.Getenv("PODCAIRN_REQUIRE_FILESYSTEM") {
	case "ext4":
		if int64(st.Type) != unix.EXT4_SUPER_MAGIC {
			t.Fatal("wrong ext4 filesystem")
		}
	case "xfs":
		if int64(st.Type) != unix.XFS_SUPER_MAGIC {
			t.Fatal("wrong XFS filesystem")
		}
	default:
		t.Fatal("actual filesystem qualification required")
	}
	base, e := os.MkdirTemp(root, "snapshot-qualification-")
	catMust(t, e)
	// Mount qualification opens the immediate parent with a checked read-only
	// directory descriptor. Give the disposable service its own private parent,
	// not a root-owned traversal-only directory.
	catMust(t, os.Chown(base, readerWriterUID, readerWriterGID))
	catMust(t, os.Chmod(base, privateDirMode))
	var mounts []string
	defer func() {
		clean := true
		for i := len(mounts) - 1; i >= 0; i-- {
			if e := unix.Unmount(mounts[i], 0); e != nil {
				t.Error("disposable unmount failed", e)
				clean = false
			}
		}
		if clean {
			catMust(t, os.RemoveAll(base))
		}
	}()
	for _, name := range []string{"config", "media", "backup", "unmounted", "scratch"} {
		source := filepath.Join(base, name+"-source")
		catMust(t, os.Mkdir(source, 0700))
		catMust(t, os.Chown(source, readerWriterUID, readerWriterGID))
		if name == "unmounted" || name == "scratch" {
			catMust(t, os.Rename(source, filepath.Join(base, name)))
			continue
		}
		target := filepath.Join(base, name)
		catMust(t, os.Mkdir(target, 0700))
		catMust(t, unix.Mount(source, target, "", unix.MS_BIND, ""))
		mounts = append(mounts, target)
	}
	exe, e := os.Executable()
	catMust(t, e)
	cmd := exec.Command(exe, "-test.run=^TestCatalogueSnapshotMountHelper$", "-test.v", "-test.timeout=90s")
	cmd.Dir = base
	cmd.Env = []string{"PODCAIRN_SNAPSHOT_TEST_ROOT=" + base, "TMPDIR=" + filepath.Join(base, "scratch"), "GOTMPDIR=" + filepath.Join(base, "scratch"), "SQLITE_TMPDIR=" + filepath.Join(base, "scratch")}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: readerWriterUID, Gid: readerWriterGID, Groups: []uint32{}}}
	out, e := cmd.CombinedOutput()
	if e != nil {
		t.Fatalf("actual snapshot helper failed: %v\n%s", e, out)
	}
	t.Log(string(out))
}
