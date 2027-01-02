package podcairn

import (
	"os"
	"strconv"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Btrfs gives every subvolume a device number of its own, and ZFS every
// dataset, although they all take their space from one pool. Space that was
// promised in one of them is missing in all others. So promises are counted by
// pool; everything else stays with the device number, because free space and
// capacity can differ through quotas.
const (
	zfsMagic            = 0x2fc12fc1
	btrfsFilesystemInfo = 0x8400941f // BTRFS_IOC_FS_INFO
)

// diskPool is the device number, or a pool: what kind of one, and its identity
// unless that could not be found out.
type diskPool struct {
	kind   string
	name   string
	device uint64
}

// shares reports whether both can take their space from the same place. A pool
// without an identity can be any of its kind, which promises too little rather
// than too much.
func (p diskPool) shares(o diskPool) bool {
	return p == o || p.kind != "" && p.kind == o.kind && (p.name == "" || o.name == "")
}

// promised adds up what is missing for p.
func (p diskPool) promised(all map[diskPool]int64) (sum int64) {
	for o, n := range all {
		if p.shares(o) {
			sum += n
		}
	}
	return sum
}

var diskPools sync.Map // device number to pool

func poolOf(device uint64) diskPool {
	if pool, ok := diskPools.Load(device); ok {
		return pool.(diskPool)
	}
	return diskPool{device: device}
}

// notePool looks each time, since a device number can be used again after a
// file system was mounted anew. It fails when the kind can't be told.
func notePool(d *os.File, device uint64) error {
	var fs unix.Statfs_t
	if e := unix.Fstatfs(int(d.Fd()), &fs); e != nil {
		return e
	}
	var pool diskPool
	switch fs.Type {
	case unix.BTRFS_SUPER_MAGIC:
		pool = diskPool{kind: "btrfs", name: btrfsIdentity(d)}
	case zfsMagic:
		pool = diskPool{kind: "zfs", name: zfsPool(d, device, fs.Fsid)}
	default:
		diskPools.Delete(device)
		return nil
	}
	if old, ok := diskPools.Load(device); !ok || old != pool {
		diskPools.Store(device, pool)
	}
	return nil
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

// zfsPool is the first part of the name of the dataset that is mounted there.
func zfsPool(d *os.File, device uint64, fsid unix.Fsid) string {
	id, e := mountIdentity(d)
	if e != nil {
		return ""
	}
	return zfsNames.find(device, zfsVolume{id, fsid}, func() string {
		data, e := os.ReadFile("/proc/self/mountinfo")
		if e != nil {
			return ""
		}
		return mountedPool(string(data), id)
	})
}

// zfsVolume is one mount of one dataset. Its pool can only get another name
// while it is not mounted, so the list of all mounts is read once for each.
type zfsVolume struct {
	mount uint64
	fsid  unix.Fsid
}
type poolName struct {
	volume zfsVolume
	name   string
}
type poolNames struct{ known sync.Map } // device number to poolName

var zfsNames poolNames

func (p *poolNames) find(device uint64, volume zfsVolume, look func() string) string {
	if old, ok := p.known.Load(device); ok && old.(poolName).volume == volume {
		return old.(poolName).name
	}
	name := look()
	if name != "" {
		p.known.Store(device, poolName{volume, name})
	}
	return name
}

func mountedPool(mounts string, id uint64) string {
	want := strconv.FormatUint(id, 10)
	for line := range strings.Lines(mounts) {
		mount, _, _ := strings.Cut(line, " ")
		if mount != want {
			continue
		}
		_, source, _ := strings.Cut(line, " - ")
		if fields := strings.Fields(source); len(fields) > 1 && fields[0] == "zfs" {
			pool, _, _ := strings.Cut(fields[1], "/")
			return pool
		}
	}
	return ""
}
