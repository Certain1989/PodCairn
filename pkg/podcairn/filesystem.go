package podcairn

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// The archive depends on atomic names, lasting directory entries and reliable
// locks. Only file systems for which that was tested are accepted.
var errFilesystem = fmt.Errorf("unsupported file system: %w", errUnsafePath)

// A subvolume inside the media folder is a file system boundary without a
// mount: files can't move across it in one step.
var errSeparateVolume = fmt.Errorf("the folder is a volume of its own: %w", errUnsafePath)

func supportedFilesystem(magic int64) bool {
	switch magic {
	case unix.EXT4_SUPER_MAGIC, unix.XFS_SUPER_MAGIC, unix.BTRFS_SUPER_MAGIC, zfsMagic:
		return true
	}
	return false
}

// warnBackupDrive says so when a complete backup goes to a drive for which
// nobody tested that it keeps what it has confirmed. That is allowed: a copy
// on another machine is worth more than none.
func warnBackupDrive(d *os.File) {
	var fs unix.Statfs_t
	name := "unknown"
	known := unix.Fstatfs(int(d.Fd()), &fs) == nil
	if known {
		name = filesystemName(fs.Type)
	}
	if !known || !supportedFilesystem(fs.Type) {
		slog.Warn("the backup goes to a file system on which PodCairn is not tested", "filesystem", name, "action", "keep another complete backup on a local disk with ext4, XFS, Btrfs or ZFS, and try a restore from this one")
	}
}

// checkFilesystem tells the owner which folder is on the wrong kind of disk.
func checkFilesystem(d *os.File, path string) error {
	var fs unix.Statfs_t
	if unix.Fstatfs(int(d.Fd()), &fs) != nil {
		return errUnsafePath
	}
	if !supportedFilesystem(fs.Type) {
		slog.Error("a folder is on a file system that PodCairn does not support", "path", path, "filesystem", filesystemName(fs.Type), "action", "use a local disk with ext4, XFS, Btrfs or ZFS")
		return errFilesystem
	}
	if fs.Type == zfsMagic {
		return checkZFS(d, path)
	}
	return nil
}

// zfsVersion is where the running kernel module names its version.
const zfsVersion = "/sys/module/zfs/version"

// checkZFS explains the two reasons why an archive can't work on a dataset.
// Before 2.2, ZFS can neither exchange two names in one step nor refuse to
// replace one. And without POSIX access lists it does not tell whether a file
// has additional ones, so nobody knows who else can read or change it.
func checkZFS(d *os.File, path string) error {
	version, e := os.ReadFile(zfsVersion)
	if e != nil || !recentZFS(string(version)) {
		slog.Error("a folder is on a ZFS that is older than 2.2 or does not tell its version", "path", path, "version", strings.TrimSpace(string(version)), "action", "update ZFS, and let the container read "+zfsVersion)
		return errFilesystem
	}
	if _, e := unix.Fgetxattr(int(d.Fd()), "system.posix_acl_access", nil); errors.Is(e, unix.EOPNOTSUPP) {
		slog.Error("a folder is on a ZFS dataset that does not support POSIX access lists, so its permissions can’t be checked", "path", path, "action", "set acltype=posix and xattr=sa for the dataset")
		return errFilesystem
	}
	return nil
}

var zfsRelease = regexp.MustCompile(`^(\d{1,4})\.(\d{1,4})\.(\d{1,4})(?:-([0-9A-Za-z.+~_-]+))?$`)

// recentZFS accepts nothing that it can't read completely, and no release
// candidate of 2.2.0.
func recentZFS(version string) bool {
	parts := zfsRelease.FindStringSubmatch(strings.TrimSpace(version))
	if parts == nil {
		return false
	}
	major, _ := strconv.Atoi(parts[1])
	minor, _ := strconv.Atoi(parts[2])
	patch, _ := strconv.Atoi(parts[3])
	if major == 2 && minor == 2 && patch == 0 && strings.HasPrefix(parts[4], "rc") {
		return false
	}
	return major > 2 || major == 2 && minor >= 2
}

func filesystemName(magic int64) string {
	switch magic {
	case unix.NFS_SUPER_MAGIC:
		return "NFS"
	case unix.CIFS_SUPER_MAGIC, unix.SMB2_SUPER_MAGIC, unix.SMB_SUPER_MAGIC:
		return "SMB"
	case unix.FUSE_SUPER_MAGIC:
		return "FUSE"
	case unix.OVERLAYFS_SUPER_MAGIC:
		return "overlay"
	case unix.TMPFS_MAGIC:
		return "tmpfs"
	case unix.F2FS_SUPER_MAGIC:
		return "F2FS"
	case unix.MSDOS_SUPER_MAGIC:
		return "FAT"
	case unix.EXFAT_SUPER_MAGIC:
		return "exFAT"
	}
	return fmt.Sprintf("%#x", uint32(magic))
}

func checkSameVolume(parent, child *os.File) error {
	var a, b unix.Stat_t
	if unix.Fstat(int(parent.Fd()), &a) != nil || unix.Fstat(int(child.Fd()), &b) != nil {
		return errInspectionUncertain
	}
	if a.Dev != b.Dev {
		return errSeparateVolume
	}
	return nil
}

// nameSeparateVolume does so in the log, if that is what e is about.
func nameSeparateVolume(e error, path string) {
	if errors.Is(e, errSeparateVolume) {
		slog.Error("a folder of the archive is a volume of its own, so files can’t be moved into it safely", "path", path, "action", "stop PodCairn and replace the nested subvolume by an ordinary folder with the same files, owner and permissions")
	}
}
