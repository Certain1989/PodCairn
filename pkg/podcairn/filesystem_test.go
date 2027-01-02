package podcairn

import (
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

func TestZFSVersionAndPool(t *testing.T) {
	for version, want := range map[string]bool{"2.2.2-0ubuntu9.4\n": true, "2.4.1-1": true, "2.10.0": true, "3.0.0": true, "2.2-rc1": true, "2.1.16-1": false, "0.8.3": false, "1.9": false, "": false, "2": false, "2.": false, "x.5": false} {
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

// Promises in two volumes of one pool add up, and the free space of each of
// them still counts for itself.
func TestDiskPromisesAddUpByPool(t *testing.T) {
	const config, media, other, pool = 1<<40 + 1, 1<<40 + 2, 1<<40 + 3, 1<<63 + 7
	diskPools.Store(uint64(config), uint64(pool))
	diskPools.Store(uint64(media), uint64(pool))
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
	var pools [2]uint64
	var devices [2]uint64
	for i, path := range []string{a, b} {
		d, e := os.Open(path)
		catMust(t, e)
		defer d.Close()
		devices[i], _ = rootDevice(d)
		pools[i] = diskPool(devices[i])
		if btrfsIdentity(d) == "" {
			t.Fatal("the file system has no identity")
		}
	}
	if devices[0] == devices[1] || pools[0] != pools[1] || pools[0] == devices[0] {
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
	catMust(t, os.Rename(folder, folder+"-nested"))
	catMust(t, os.Rename(folder+"-ordinary", folder))
	catMust(t, inventoryPodcastClaims(ctx, r, testPodcastID))
	catalogueCount(t, r.catalogue, "podcasts WHERE held_reason IS NULL", 1)
	catMust(t, finishAcquisition(ctx, r, id, nil))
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
