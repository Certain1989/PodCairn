package podcairn

import (
	"hash/fnv"
	"os"
	"sync"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Btrfs gives every subvolume a device number of its own, although they all take
// their space from one pool. Space that was promised in one of them is missing
// in all others. So promises are counted by
// pool; everything else stays with the device number, because free space and
// capacity can differ through quotas.
const btrfsFilesystemInfo = 0x8400941f // BTRFS_IOC_FS_INFO

var diskPools sync.Map // device number to pool

func diskPool(device uint64) uint64 {
	if pool, ok := diskPools.Load(device); ok {
		return pool.(uint64)
	}
	return device
}

// notePool looks each time, since a device number can be used again after a
// file system was mounted anew.
func notePool(d *os.File, device uint64) {
	var fs unix.Statfs_t
	if unix.Fstatfs(int(d.Fd()), &fs) != nil {
		return
	}
	// A pool that can't be told apart counts as the same one as all others of
	// its kind, which can only promise too little.
	var name string
	switch fs.Type {
	case unix.BTRFS_SUPER_MAGIC:
		name = "btrfs " + btrfsIdentity(d)
	default:
		diskPools.Delete(device)
		return
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(name))
	pool := h.Sum64() | 1<<63 // no device number
	if old, ok := diskPools.Load(device); !ok || old != pool {
		diskPools.Store(device, pool)
	}
}

func btrfsIdentity(d *os.File) string {
	var info struct {
		_    [2]uint64
		fsid [16]byte
		_    [992]byte
	}
	if _, _, e := unix.Syscall(unix.SYS_IOCTL, d.Fd(), btrfsFilesystemInfo, uintptr(unsafe.Pointer(&info))); e != 0 {
		return ""
	}
	return string(info.fsid[:])
}
