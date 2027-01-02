package podcairn

import (
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestFilesystemRefusalNamesReason(t *testing.T) {
	log := captureFaultLog(t)
	dir, e := os.Open("/proc")
	catMust(t, e)
	defer dir.Close()
	e = checkFilesystem(dir, "/media")
	if !errors.Is(e, errFilesystem) || !errors.Is(e, errUnsafePath) || !strings.Contains(log.String(), "path=/media") || !strings.Contains(log.String(), "filesystem=0x9fa0") {
		t.Fatal(e, log.String())
	}
	for _, magic := range []int64{unix.NFS_SUPER_MAGIC, unix.CIFS_SUPER_MAGIC, unix.SMB2_SUPER_MAGIC, unix.FUSE_SUPER_MAGIC, unix.OVERLAYFS_SUPER_MAGIC, unix.TMPFS_MAGIC} {
		if supportedFilesystem(magic) || strings.HasPrefix(filesystemName(magic), "0x") {
			t.Errorf("%#x", magic)
		}
	}
}

// A complete backup may go to any drive, but the owner is told when nobody has
// tested that kind.
func TestBackupDriveWarning(t *testing.T) {
	log := captureLog(t)
	for path, want := range map[string]bool{"/proc": true, t.TempDir(): false} {
		log.Reset()
		d, e := os.Open(path)
		catMust(t, e)
		var fs unix.Statfs_t
		catMust(t, unix.Fstatfs(int(d.Fd()), &fs))
		warnBackupDrive(d)
		d.Close()
		if !want && !supportedFilesystem(fs.Type) {
			continue // the test folder itself is on such a drive
		}
		if got := strings.Contains(log.String(), "not tested"); got != want {
			t.Error(path, log.String())
		}
	}
	// Nor does it stay silent when the kind of the drive can't be told.
	d, e := os.Open("/proc")
	catMust(t, e)
	d.Close()
	log.Reset()
	if warnBackupDrive(d); !strings.Contains(log.String(), "filesystem=unknown") {
		t.Error(log.String())
	}
}

// The log names files of the archive. Of others it gives only the number.
func TestStoppedBackupNamesOnlyArchive(t *testing.T) {
	r, _, media := syntheticArchive(t)
	defer r.Close()
	id := seedAcquisition(t, r, media)
	syntheticPrepared(t, r, id)
	catMust(t, finishAcquisition(t.Context(), r, id, nil))
	var name string
	catMust(t, r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT p.folder_name||'/'||n.exact_name FROM podcasts p JOIN path_claims n ON n.podcast_id=p.podcast_id WHERE n.reason='owned'`).Scan(&name)
	}))
	folder := filepath.Dir(name)
	kept := asidePath(strings.Repeat("0a", 16))
	log := captureLog(t)
	for path, want := range map[string]bool{name: true, folder: true, kept: false, folder + "/private note.txt": false, archivePrivate + "/" + archiveRecovery + "/private note": false, "private folder": false, folder + "/deeper/" + filepath.Base(name): false} {
		log.Reset()
		nameUnreadFile(withArchivedNames(t.Context(), "media", r.catalogue), path, 4711, unix.EIO)
		if got := strings.Contains(log.String(), filepath.Base(path)); got != want || strings.Contains(log.String(), "inode=4711") == want || strings.Contains(log.String(), "folder="+archivePrivate+"/"+archiveRecovery+" ") != strings.HasPrefix(path, archivePrivate) || !strings.Contains(log.String(), "disk-read-error") {
			t.Error(path, log.String())
		}
	}
	// The same name in the config directory is not that recording, and nothing
	// is known once the catalogue is closed.
	for tree, c := range map[string]*catalogue{"config": r.catalogue, "media": nil} {
		log.Reset()
		nameUnreadFile(withArchivedNames(t.Context(), tree, c), name, 4711, unix.EIO)
		if strings.Contains(log.String(), filepath.Base(name)) || !strings.Contains(log.String(), "folder="+tree+" inode=4711") {
			t.Error(log.String())
		}
	}
}

func TestZFSVersionAndPool(t *testing.T) {
	for version, want := range map[string]bool{"2.2.2-0ubuntu9.4\n": true, "2.4.1-1": true, "2.10.0": true, "3.0.0": true, "2.2.0": true, "2.2.99-123_gabcdef": true, "2.3.0-rc1": true, "2.2.0-rc4": false, "2.2-rc1": false, "2.2garbage": false, "2.2.0garbage": false, "2.2.2 2.1.0": false, "-2.2.0": false, "2.1.16-1": false, "0.8.3": false, "1.9": false, "": false, "2": false, "2.": false, "x.5": false} {
		if recentZFS(version) != want {
			t.Error(version)
		}
	}
	mounts := "36 25 0:44 / /config rw,noatime shared:1 - zfs tank/apps/config rw,xattr,posixacl\n37 25 0:45 / /media rw - zfs tank rw\n3 25 0:46 / /other rw - ext4 /dev/sda rw\n"
	for id, want := range map[uint64]string{36: "tank", 37: "tank", 3: "", 4: ""} {
		if got := mountedPool(mounts, id); got != want {
			t.Error(id, got)
		}
	}
}

// The list of all mounts is read once for each mount, but again when a device
// number belongs to another one or the pool was not found.
func TestPoolNameIsRemembered(t *testing.T) {
	var names poolNames
	looked := 0
	find := func(device, mount uint64, fsid int32, name string) string {
		return names.find(device, zfsVolume{mount, unix.Fsid{Val: [2]int32{fsid}}}, func() string { looked++; return name })
	}
	for i, c := range []struct {
		device, mount uint64
		fsid          int32
		found, want   string
		looked        int
	}{{1, 7, 1, "", "", 1}, {1, 7, 1, "tank", "tank", 2}, {1, 7, 1, "other", "tank", 2}, {1, 8, 1, "moved", "moved", 3}, {1, 8, 2, "new", "new", 4}, {2, 8, 2, "", "", 5}, {1, 8, 2, "", "new", 5}} {
		if got := find(c.device, c.mount, c.fsid, c.found); got != c.want || looked != c.looked {
			t.Error(i, got, looked)
		}
	}
}

// A copy that can't be written is no fault of the file that is being copied,
// and what is read in a backup is not looked for in the archive.
func TestFailedCopyNamesItsDrive(t *testing.T) {
	source, full := t.TempDir(), "/dev/full"
	catMust(t, os.WriteFile(filepath.Join(source, "private name"), []byte("content"), 0600))
	d, e := os.Open(source)
	catMust(t, e)
	defer d.Close()
	w, e := os.OpenFile(full, os.O_WRONLY, 0)
	catMust(t, e)
	defer w.Close()
	var st unix.Stat_t
	catMust(t, unix.Fstatat(int(d.Fd()), "private name", &st, unix.AT_SYMLINK_NOFOLLOW))
	_, e = hashInventoryFile(t.Context(), d, "private name", st, w)
	log := captureLog(t)
	nameUnreadFile(t.Context(), "private name", 4711, e)
	if text := log.String(); !strings.Contains(text, "could not be written") || !strings.Contains(text, "disk-full") || strings.Contains(text, "4711") || strings.Contains(text, "private name") {
		t.Error(e, text)
	}
	log.Reset()
	nameUnreadFile(withArchivedNames(t.Context(), "backup/media", nil), "private name", 4711, unix.EIO)
	if !strings.Contains(log.String(), "folder=backup/media inode=4711") {
		t.Error(log.String())
	}
}

// Promises in two volumes of one pool add up, and the free space of each of
// them still counts for itself.
func TestDiskPromisesAddUpByPool(t *testing.T) {
	const config, media, other = 1<<40 + 1, 1<<40 + 2, 1<<40 + 3
	diskPools.Store(uint64(config), diskPool{kind: "zfs", name: "tank"})
	diskPools.Store(uint64(media), diskPool{kind: "zfs", name: "tank"})
	defer diskPools.Delete(uint64(config))
	defer diskPools.Delete(uint64(media))
	l := &diskLedger{policy: diskReservePolicy{absolute: 1, rest: 1}}
	space := func(n int64) diskSpace { return func() (int64, int64, error) { return n, n, nil } }
	release, e := l.reserveDevice(media, space(101), 60)
	catMust(t, e)
	if f, e := l.reserveDevice(config, space(101), 60); !errors.Is(e, errBudget) {
		f()
		t.Fatal("the same space was promised twice")
	}
	for _, v := range []filesystemStorage{l.storageSnapshot(config, space(81), "config"), l.storageSnapshot(media, space(101), "media")} {
		if v.Reserved != 60 || v.Headroom != v.Available-61 {
			t.Fatal(v)
		}
	}
	if v := l.storageSnapshot(media, space(101), "media"); v.Deferral != nil {
		t.Fatal("a refusal for one volume counts for the other")
	}
	free, e := l.reserveDevice(other, space(101), 60)
	catMust(t, e)
	free()
	release()
	release, e = l.reserveDeviceFor(config, space(101), 60, true)
	catMust(t, e)
	if f, e := l.reserveDeviceFor(media, space(101), 60, true); !errors.Is(e, errBudget) {
		f()
		t.Fatal("the reserve was promised twice")
	}
	release()
	if len(l.reserved) != 0 || len(l.needed) != 0 {
		t.Fatal("promises were left over")
	}
}

// While the pool of a volume is not known, it can be any of its kind. So its
// promises count for all of them, and theirs for it.
func TestUnknownPoolPromisesNothingTwice(t *testing.T) {
	const known, sibling, other, separate = 1<<41 + 1, 1<<41 + 2, 1<<41 + 3, 1<<41 + 4
	tank := diskPool{kind: "zfs", name: "tank"}
	set := func(device uint64, pool diskPool) { diskPools.Store(device, pool) }
	for _, device := range []uint64{known, sibling, other, separate} {
		defer diskPools.Delete(device)
	}
	set(other, diskPool{kind: "zfs", name: "backup"})
	set(separate, diskPool{kind: "btrfs", name: "fs"})
	space := func() (int64, int64, error) { return 256 << 20, 256 << 20, nil }
	for _, essential := range []bool{false, true} {
		for _, first := range []diskPool{tank, {kind: "zfs"}} {
			l := &diskLedger{policy: diskReservePolicy{absolute: 1, rest: 1}}
			second := diskPool{kind: "zfs"}
			if first == second {
				second = tank
			}
			set(known, first)
			set(sibling, second)
			release, e := l.reserveDeviceFor(known, space, 128<<20, essential)
			catMust(t, e)
			if f, e := l.reserveDeviceFor(sibling, space, 128<<20, essential); !errors.Is(e, errBudget) {
				f()
				t.Fatal("promised twice", first, essential)
			}
			// The same volume, whose pool can't be found out any more, or can again.
			set(known, second)
			if f, e := l.reserveDeviceFor(known, space, 128<<20, essential); !errors.Is(e, errBudget) {
				f()
				t.Fatal("forgotten", first, essential)
			}
			for device, free := range map[uint64]bool{other: first.name != "", separate: true} {
				f, e := l.reserveDeviceFor(device, space, 128<<20, essential)
				if (e == nil) != free {
					t.Fatal(device, e)
				}
				if e == nil {
					f()
				}
			}
			release()
			if len(l.reserved) != 0 || len(l.needed) != 0 {
				t.Fatal("promises were left over")
			}
		}
	}
}

// Btrfs allows an unprivileged user to create subvolumes, so this needs only a
// test folder there.
func TestBtrfsSubvolumes(t *testing.T) {
	switch os.Getenv("PODCAIRN_REQUIRE_FILESYSTEM") {
	case "btrfs":
	case "":
		t.Skip("requires an isolated filesystem test mount")
	default:
		return // the other ones have no subvolumes
	}
	subvolume := func(path string) {
		t.Helper()
		out, e := exec.Command("btrfs", "subvolume", "create", path).CombinedOutput()
		if e != nil {
			t.Fatal(e, string(out))
		}
	}
	base := t.TempDir()
	a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
	subvolume(a)
	subvolume(b)
	var pools [2]diskPool
	var devices [2]uint64
	for i, path := range []string{a, b} {
		d, e := os.Open(path)
		catMust(t, e)
		defer d.Close()
		devices[i], _ = rootDevice(d)
		pools[i] = poolOf(devices[i])
		if btrfsIdentity(d) == "" {
			t.Fatal("the file system has no identity")
		}
	}
	if devices[0] == devices[1] || pools[0] != pools[1] || pools[0].name == "" {
		t.Fatal(devices, pools)
	}

	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	id := seedAcquisition(t, r, media)
	syntheticPrepared(t, r, id)
	folder := filepath.Join(media, "Example")
	replace := func(path string, mode os.FileMode) {
		t.Helper()
		catMust(t, os.Rename(path, path+"-ordinary"))
		subvolume(path)
		catMust(t, os.Chmod(path, mode))
	}
	replace(folder, 0750)
	log := captureFaultLog(t)
	catMust(t, inventoryPodcastClaims(ctx, r, testPodcastID))
	if !strings.Contains(log.String(), "volume of its own") || !strings.Contains(log.String(), "path=Example") {
		t.Fatal(log.String())
	}
	catalogueCount(t, r.catalogue, "podcasts WHERE held_reason='folder-unavailable'", 1)
	catMust(t, os.Rename(folder, filepath.Join(filepath.Dir(media), "nested")))
	catMust(t, os.Rename(folder+"-ordinary", folder))
	catMust(t, inventoryPodcastClaims(ctx, r, testPodcastID))
	catalogueCount(t, r.catalogue, "podcasts WHERE held_reason IS NULL", 1)
	catMust(t, finishAcquisition(ctx, r, id, nil))
	// A complete copy does not take in what lies behind such a boundary,
	// however deep, and does not write a private name into the log.
	tree, e := inventoryTree(ctx, r.media)
	catMust(t, e)
	tree.close()
	hidden := filepath.Join(folder, "private name")
	catMust(t, os.MkdirAll(hidden, 0750))
	subvolume(filepath.Join(hidden, "volume"))
	if _, e := inventoryTree(withArchivedNames(ctx, "media", r.catalogue), r.media); !errors.Is(e, errSeparateVolume) || !strings.Contains(log.String(), "inode=256") || strings.Contains(log.String(), "private name") {
		t.Fatal(e, log.String())
	}
	catMust(t, r.Close())
	replace(filepath.Join(media, archivePrivate, archiveRecovery), 0700)
	if r, e := acquireArchiveRoots(ctx, config, media, false); !errors.Is(e, errSeparateVolume) {
		r.Close()
		t.Fatal(e)
	}
	if !strings.Contains(log.String(), "path="+archivePrivate+"/"+archiveRecovery) {
		t.Fatal(log.String())
	}
}
