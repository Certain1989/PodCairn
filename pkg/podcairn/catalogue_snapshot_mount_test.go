package podcairn

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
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
	if os.Getenv("PODCAIRN_SNAPSHOT_TEST_PHASE") == "inventory" || os.Getenv("PODCAIRN_SNAPSHOT_TEST_PHASE") == "inventory-writable-parent" {
		testMountedInventoryReport(t, base)
		return
	}
	ctx := t.Context()
	cfg := remapConfig(filepath.Join(base, "config"), filepath.Join(base, "media"), "private")
	r, e := initializeEmptyArchive(ctx, cfg.ConfigDir, cfg.MediaDir, true, currentArchivePermissions("private"))
	catMust(t, e)
	// This publication fixture establishes canonical file claims and digests;
	// it is an inventory qualification, not a decoder qualification.
	original := prepareSnapshotInventoryFixture(t, r, cfg.MediaDir)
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
	assertSnapshotInventoryRestoreReview(t, dst)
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
	catMust(t, os.WriteFile(filepath.Join(cfg.MediaDir, "Example", "mismatch.mp3"), []byte("changed"), 0600))
	catMust(t, os.Chmod(filepath.Join(cfg.MediaDir, "Example", "unreadable.mp3"), 0))
	catMust(t, os.Remove(filepath.Join(cfg.MediaDir, "Missing", "missing.mp3")))
	catMust(t, os.Remove(filepath.Join(cfg.MediaDir, "Missing")))
	catMust(t, os.Chmod(filepath.Join(cfg.MediaDir, "Wrong"), 0750))
}

// Share the unconfigured inventory fixture and exact review assertion with the
// ordinary snapshot recovery test, so this state is checked without mounts.
func prepareSnapshotInventoryFixture(t *testing.T, r *archiveRoots, media string) []byte {
	t.Helper()
	id := seedAcquisition(t, r, media)
	original := syntheticPrepared(t, r, id)
	catMust(t, finishAcquisition(t.Context(), r, id, nil))
	catMust(t, os.Remove(filepath.Join(media, "Example", "historical.mp3")))
	prepareInventoryComparisonFixture(t, r, media)
	return original
}

func assertSnapshotInventoryRestoreReview(t *testing.T, r *archiveRoots) {
	t.Helper()
	catalogueCount(t, r.catalogue, "episodes", 6)
	catalogueCount(t, r.catalogue, "podcasts", 3)
	v, e := readRestoreReview(t.Context(), r)
	catMust(t, e)
	// The fixture has no restored authority or unresolved transaction. Its
	// three paused subscriptions are deliberate choices, not safety holds.
	if v.Pending || v.Uncertain || len(v.Tasks) != 2 || !hasReviewTask(v, "subscriptions", "operator-choice", 3) || !hasReviewTask(v, "external", "unobservable", 0) {
		t.Fatalf("restored unconfigured inventory review: %+v", v)
	}
}

func TestCatalogueSnapshotInventoryFixtureReview(t *testing.T) {
	r, config, media := syntheticArchiveWithProfile(t, "private")
	cfg := remapConfig(config, media, "private")
	prepareSnapshotInventoryFixture(t, r, media)
	path := snapshotRecoveryCopy(t, r)
	snapshotRemoveSyntheticDB(t, r, cfg)
	catMust(t, restoreCatalogueSnapshot(t.Context(), cfg, path, false, nil))
	dst, e := acquireArchiveRoots(t.Context(), config, media, false)
	catMust(t, e)
	defer dst.Close()
	assertSnapshotInventoryRestoreReview(t, dst)
}

// These are canonical synthetic catalogue/physical claims, not media decoder
// evidence. Establish every object before the snapshot, then damage only the
// disposable retained media after the coherent snapshot restore.
const inventoryFixtureBody = "synthetic inventory bytes"

func prepareInventoryComparisonFixture(t *testing.T, r *archiveRoots, media string) {
	t.Helper()
	ctx := t.Context()
	body := []byte(inventoryFixtureBody)
	digest := catalogueDigest(body)
	wrong, missing := fmt.Sprintf("%032x", 100), fmt.Sprintf("%032x", 101)
	for _, folder := range []string{"Wrong", "Missing"} {
		catMust(t, r.createMediaDirectory(folder))
	}
	private, e := protectedDirectory(ctx, r, testPodcastID, true)
	catMust(t, e)
	catMust(t, private.Close())
	type owned struct {
		podcast, folder, name string
		ordinal               int
		protected             bool
	}
	objects := []owned{{testPodcastID, "Example", "mismatch.mp3", 2, false}, {testPodcastID, "Example", "unreadable.mp3", 3, false}, {wrong, "Wrong", "exact.mp3", 1, false}, {missing, "Missing", "missing.mp3", 1, false}, {testPodcastID, archivePrivate + "/" + protectedFolder(testPodcastID), "protected.mp3", 4, true}}
	asset := strings.Repeat("a", 64)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		for _, v := range []struct{ id, folder string }{{wrong, "Wrong"}, {missing, "Missing"}} {
			if _, e := tx.Exec(`INSERT INTO podcasts(podcast_id,folder_name,folder_claim_key,source_url,next_ordinal) VALUES(?,?,?,?,2)`, v.id, v.folder, foldName(v.folder), "https://example.invalid/"+v.folder); e != nil {
				return e
			}
			if _, e := tx.Exec(`INSERT INTO folder_claims VALUES(?,?,?,'owned')`, foldName(v.folder), v.folder, v.id); e != nil {
				return e
			}
		}
		if _, e := tx.Exec(`UPDATE podcasts SET next_ordinal=5 WHERE podcast_id=?`, testPodcastID); e != nil {
			return e
		}
		for i, v := range objects {
			id := fmt.Sprintf("%032x", 200+i)
			if _, e := tx.Exec(`INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,title,published,phase,ordinal,format,tag_status,raw_sha256,final_size,final_sha256,hash_origin,verification_status) VALUES(?,?,1767225600000,'guid',?,'Synthetic episode','Synthetic episode',1767225600000,'archived',?,'mp3','passthrough',?,?,?,'acquired_final','verified')`, id, v.podcast, id, v.ordinal, digest, len(body), digest); e != nil {
				return e
			}
			if _, e := tx.Exec(`INSERT INTO path_claims VALUES(?,?,?,?,?,'owned')`, v.podcast, v.name, foldName(v.name), claimStem(v.name), id); e != nil {
				return e
			}
			if v.protected {
				if _, e := tx.Exec(`INSERT INTO protected_originals VALUES(?,'unqualified-media')`, id); e != nil {
					return e
				}
			}
		}
		if _, e := tx.Exec(`INSERT INTO companion_assets(asset_id,podcast_id,kind,locator,mime,language,source_generation,generation,state,storage_kind,sha256) VALUES(?,?,'transcript','https://example.invalid/transcript','text/plain','en',0,0,'retained','file',?)`, asset, testPodcastID, digest); e != nil {
			return e
		}
		_, e := tx.Exec(`INSERT INTO companion_files(asset_id,size) VALUES(?,?)`, asset, len(body))
		return e
	}))
	for _, v := range objects {
		catMust(t, os.WriteFile(filepath.Join(media, v.folder, v.name), body, 0600))
	}
	catMust(t, os.WriteFile(filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), companionFilename(asset)), body, 0600))
	catMust(t, r.catalogue.fullIntegrity(ctx))
}

func TestInventoryMountedFixtureClaims(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchiveWithProfile(t, "private")
	id := seedAcquisition(t, r, media)
	syntheticPrepared(t, r, id)
	catMust(t, finishAcquisition(ctx, r, id, nil))
	prepareInventoryComparisonFixture(t, r, media)
	expected, e := snapshotExpectedMediaIndex(ctx, r.catalogue, r.permissions)
	catMust(t, e)
	defer expected.Close()
	observed, e := inventoryTreeWithExpected(ctx, r.media, expected)
	catMust(t, e)
	defer observed.close()
	counts, e := compareSnapshotInventory(ctx, expected, observed, r.permissions, func(inventoryReportRow) error { return nil })
	catMust(t, e)
	if counts.Matched != 7 || counts.Missing != 0 || counts.Mismatch != 0 || counts.Unknown != 0 || counts.MissingDirectories != 0 || counts.UnqualifiedDirectories != 0 {
		t.Fatal(counts)
	}
}

// Capture all relevant input names, metadata and content from the disposable
// native supervisor, including bytes the non-root report cannot read.
func mountedInventoryEvidence(t *testing.T, roots ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, root := range roots {
		catMust(t, filepath.WalkDir(root, func(path string, d os.DirEntry, e error) error {
			if e != nil {
				return e
			}
			var st unix.Stat_t
			if e = unix.Lstat(path, &st); e != nil {
				return e
			}
			value := fmt.Sprintf("%d:%d:%d:%d:%d:%d:%d:%v:%v", st.Dev, st.Ino, st.Mode, st.Uid, st.Gid, st.Nlink, st.Size, st.Mtim, st.Ctim)
			if d.Type().IsRegular() {
				f, e := os.Open(path)
				if e != nil {
					return e
				}
				h := sha256.New()
				_, e = io.Copy(h, f)
				ce := f.Close()
				if e != nil || ce != nil {
					return errors.Join(e, ce)
				}
				value += fmt.Sprintf(":%x", h.Sum(nil))
			} else if d.Type()&os.ModeSymlink != 0 {
				v, e := os.Readlink(path)
				if e != nil {
					return e
				}
				value += ":" + v
			}
			out[path] = value
			return nil
		}))
	}
	return out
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
	catMust(t, os.Chown(filepath.Join(base, "media", "Wrong"), readerWriterUID, readerWriterGID+1))
	// The child alone is read-only, while its owning namespace is writable.
	// This is not a coherent snapshot source even with a valid manifest.
	snapshotRoot := filepath.Join(base, "backup", catalogueSnapshotDir)
	entries, e := os.ReadDir(snapshotRoot)
	catMust(t, e)
	var snapshot string
	for _, entry := range entries {
		if entry.IsDir() && snapshotCandidateName(entry.Name()) {
			snapshot = filepath.Join(snapshotRoot, entry.Name())
		}
	}
	if snapshot == "" {
		t.Fatal("snapshot not found")
	}
	catMust(t, unix.Mount("", filepath.Join(base, "media"), "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY, ""))
	catMust(t, unix.Mount(snapshot, snapshot, "", unix.MS_BIND, ""))
	mounts = append(mounts, snapshot)
	catMust(t, unix.Mount("", snapshot, "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY, ""))
	before := mountedInventoryEvidence(t, filepath.Join(base, "media"), snapshotRoot)
	run("inventory-writable-parent")
	if !reflect.DeepEqual(before, mountedInventoryEvidence(t, filepath.Join(base, "media"), snapshotRoot)) {
		t.Fatal("refused comparison mutated source")
	}
	catMust(t, unix.Unmount(snapshot, 0))
	mounts = mounts[:len(mounts)-1]
	// Existing disposable native filesystem supervisor; the application
	// remains non-root. Bind remount only the test input mounts read-only.
	for _, name := range []string{"media", "backup"} {
		catMust(t, unix.Mount("", filepath.Join(base, name), "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY, ""))
	}
	before = mountedInventoryEvidence(t, filepath.Join(base, "media"), snapshotRoot)
	run("inventory")
	if !reflect.DeepEqual(before, mountedInventoryEvidence(t, filepath.Join(base, "media"), snapshotRoot)) {
		t.Fatal("comparison mutated source metadata or bytes")
	}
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
	if os.Getenv("PODCAIRN_SNAPSHOT_TEST_PHASE") == "inventory-writable-parent" {
		if e := CompareCatalogueSnapshotInventory(ctx, snapshot, media, output); !errors.Is(e, errInventoryReport) {
			t.Fatal("writable parent admitted", e)
		}
		if _, e := os.Stat(output); !errors.Is(e, os.ErrNotExist) {
			t.Fatal("refusal published report", e)
		}
		return
	}
	catMust(t, CompareCatalogueSnapshotInventory(ctx, snapshot, media, output))
	report, e := os.ReadFile(output)
	catMust(t, e)
	scanner := bufio.NewScanner(bytes.NewReader(report))
	var header inventoryReportHeader
	var footer inventoryReportFooter
	matched, foreign, unsafe := false, false, false
	rows := map[string]inventoryReportRow{}
	for scanner.Scan() {
		var row inventoryReportRow
		catMust(t, json.Unmarshal(scanner.Bytes(), &row))
		switch row.Type {
		case "header":
			catMust(t, json.Unmarshal(scanner.Bytes(), &header))
		case "footer":
			catMust(t, json.Unmarshal(scanner.Bytes(), &footer))
		default:
			rows[row.Path] = row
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
	if footer.Counts.MissingDirectories != 1 || footer.Counts.UnqualifiedDirectories != 1 || rows["Wrong/exact.mp3"].Status != "unknown" || rows["Wrong/exact.mp3"].ByteStatus != "matched" || rows["Wrong"].Ownership != "uncertain" || rows["Missing"].Status != "missing" || rows["Missing/missing.mp3"].Status != "missing" || rows["Example/mismatch.mp3"].Status != "mismatch" || rows["Example/unreadable.mp3"].Reason != "expected-file-unreadable" || rows["Example/unreadable.mp3"].ObservedSHA != "" {
		t.Fatal("inventory classifications", footer, rows)
	}
	private := archivePrivate + "/" + protectedFolder(testPodcastID) + "/"
	if v := rows[private+"protected.mp3"]; v.Class != "protected_audio" || v.Status != "matched" {
		t.Fatal(v)
	}
	if v := rows[private+companionFilename(strings.Repeat("a", 64))]; v.Class != "companion_file" || v.Status != "matched" {
		t.Fatal(v)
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
