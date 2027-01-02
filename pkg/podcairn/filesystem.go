package podcairn

import (
	"errors"
	"fmt"
	"log/slog"
	"os"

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
	case unix.EXT4_SUPER_MAGIC, unix.XFS_SUPER_MAGIC, unix.BTRFS_SUPER_MAGIC:
		return true
	}
	return false
}

// checkFilesystem tells the owner which folder is on the wrong kind of disk.
func checkFilesystem(d *os.File, path string) error {
	var fs unix.Statfs_t
	if unix.Fstatfs(int(d.Fd()), &fs) != nil {
		return errUnsafePath
	}
	if !supportedFilesystem(fs.Type) {
		slog.Error("a folder is on a file system that PodCairn does not support", "path", path, "filesystem", filesystemName(fs.Type), "action", "use a local disk with ext4, XFS or Btrfs")
		return errFilesystem
	}
	return nil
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
