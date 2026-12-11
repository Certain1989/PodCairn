package podcairn

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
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
	if os.Getenv("PODCAIRN_SNAPSHOT_TEST_PHASE") == "inventory" {
		testMountedInventoryReport(t, base)
		return
	}
	ctx := t.Context()
	cfg := remapConfig(filepath.Join(base, "config"), filepath.Join(base, "media"), "private")
	r, e := initializeEmptyArchive(ctx, cfg.ConfigDir, cfg.MediaDir, true, currentArchivePermissions("private"))
	catMust(t, e)
	// This publication fixture establishes canonical file claims and digests;
	// it is an inventory qualification, not a decoder qualification.
	id := seedAcquisition(t, r, cfg.MediaDir)
	original := syntheticPrepared(t, r, id)
	catMust(t, finishAcquisition(ctx, r, id, nil))
	catMust(t, os.Remove(filepath.Join(cfg.MediaDir, "Example", "historical.mp3")))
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
	catalogueCount(t, dst.catalogue, "episodes", 1)
	pending, uncertain, e := restoredReviewState(ctx, dst)
	catMust(t, e)
	if !pending || uncertain {
		t.Fatal("restored canonical checklist missing")
	}
	catMust(t, dst.Close())
	repairBytes(t, filepath.Join(cfg.MediaDir, "Example", testFinalName), original)
	// Inputs are writable at this point. Even a coherent stopped fixture
	// must not be admitted before the supervisor marks both mounts RO.
	output := filepath.Join(base, "scratch", "inventory.jsonl")
	if e := CompareCatalogueSnapshotInventory(ctx, path, cfg.MediaDir, output); !errors.Is(e, errInventoryReport) {
		t.Fatal("writable inventory source admitted", e)
	}
	if _, e := os.Stat(output); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("refusal published output", e)
	}
	// Add unclaimed and unsafe synthetic paths after snapshot/restore. They
	// must not be adopted or hashed by the comparison.
	catMust(t, os.WriteFile(filepath.Join(cfg.MediaDir, "Example", "foreign.bin"), []byte("unclaimed synthetic bytes"), 0600))
	catMust(t, os.Symlink("foreign.bin", filepath.Join(cfg.MediaDir, "Example", "unsafe-link")))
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
	run := func(phase string) {
		t.Helper()
		cmd := exec.Command(exe, "-test.run=^TestCatalogueSnapshotMountHelper$", "-test.v", "-test.timeout=90s")
		cmd.Dir = base
		cmd.Env = []string{"PODCAIRN_SNAPSHOT_TEST_ROOT=" + base, "PODCAIRN_SNAPSHOT_TEST_PHASE=" + phase, "TMPDIR=" + filepath.Join(base, "scratch"), "GOTMPDIR=" + filepath.Join(base, "scratch"), "SQLITE_TMPDIR=" + filepath.Join(base, "scratch")}
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: readerWriterUID, Gid: readerWriterGID, Groups: []uint32{}}}
		out, e := cmd.CombinedOutput()
		if e != nil {
			t.Fatalf("actual snapshot helper phase %s failed: %v\n%s", phase, e, out)
		}
		t.Log(string(out))
	}
	run("prepare")
	// Existing disposable native filesystem supervisor; the application
	// remains non-root. Bind remount only the test input mounts read-only.
	for _, name := range []string{"media", "backup"} {
		catMust(t, unix.Mount("", filepath.Join(base, name), "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY, ""))
	}
	run("inventory")
}

func testMountedInventoryReport(t *testing.T, base string) {
	ctx := t.Context()
	media := filepath.Join(base, "media")
	snapshotRoot := filepath.Join(base, "backup", catalogueSnapshotDir)
	entries, e := os.ReadDir(snapshotRoot)
	catMust(t, e)
	var snapshot string
	for _, entry := range entries {
		if entry.IsDir() && snapshotCandidateName(entry.Name()) {
			if snapshot != "" {
				t.Fatal("multiple snapshot candidates")
			}
			snapshot = filepath.Join(snapshotRoot, entry.Name())
		}
	}
	if snapshot == "" {
		t.Fatal("snapshot not found")
	}
	before, e := os.ReadFile(filepath.Join(snapshot, catalogueName))
	catMust(t, e)
	audio := filepath.Join(media, "Example", testFinalName)
	original, e := os.ReadFile(audio)
	catMust(t, e)
	output := filepath.Join(base, "scratch", "inventory.jsonl")
	catMust(t, CompareCatalogueSnapshotInventory(ctx, snapshot, media, output))
	report, e := os.ReadFile(output)
	catMust(t, e)
	scanner := bufio.NewScanner(bytes.NewReader(report))
	var header inventoryReportHeader
	var footer inventoryReportFooter
	matched, foreign, unsafe := false, false, false
	for scanner.Scan() {
		var row inventoryReportRow
		catMust(t, json.Unmarshal(scanner.Bytes(), &row))
		switch row.Type {
		case "header":
			catMust(t, json.Unmarshal(scanner.Bytes(), &header))
		case "footer":
			catMust(t, json.Unmarshal(scanner.Bytes(), &footer))
		default:
			if row.Path == filepath.Join("Example", testFinalName) {
				matched = row.Status == "matched" && row.ObservedSHA == catalogueDigest(original)
			}
			if row.Path == filepath.Join("Example", "foreign.bin") {
				foreign = row.Status == "unmatched" && row.ObservedSHA == ""
			}
			if row.Path == filepath.Join("Example", "unsafe-link") {
				unsafe = row.ObservedSHA == ""
			}
		}
	}
	catMust(t, scanner.Err())
	if header.SnapshotCatalogueSHA256 != catalogueDigest(before) || !footer.Complete || !matched || !foreign || !unsafe {
		t.Fatalf("unexpected mounted report: header=%+v footer=%+v matched=%t foreign=%t unsafe=%t", header, footer, matched, foreign, unsafe)
	}
	if e := CompareCatalogueSnapshotInventory(ctx, snapshot, media, output); !errors.Is(e, errInventoryReport) {
		t.Fatal("existing report was not refused", e)
	}
	repairBytes(t, output, report)
	repairBytes(t, filepath.Join(snapshot, catalogueName), before)
	repairBytes(t, audio, original)
	link, e := os.Readlink(filepath.Join(media, "Example", "unsafe-link"))
	catMust(t, e)
	if link != "foreign.bin" {
		t.Fatal("unsafe link changed")
	}
	if _, e := os.Stat(output + ".partial"); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("partial output remained", e)
	}
}
