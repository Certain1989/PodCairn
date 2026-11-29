package podstash

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Offline inventory and copy limits are admission limits, not eviction or
// truncation rules. Oversized/unstable archives remain untouched and held.
const maxInventoryEntries = 100000
const maxInventoryManifest = 64 << 20
const maxInventoryBytes int64 = 1 << 40
const maxInventoryDepth = 32

type inventoryEntry struct {
	Path      string `json:"path"`
	Kind      string `json:"kind"`
	Mode      uint32 `json:"mode"`
	UID       uint32 `json:"uid"`
	GID       uint32 `json:"gid"`
	Size      int64  `json:"size"`
	MtimeSec  int64  `json:"mtime_sec"`
	MtimeNsec int64  `json:"mtime_nsec"`
	Device    string `json:"device"`
	Inode     string `json:"inode"`
	Links     uint64 `json:"links"`
	SHA256    string `json:"sha256,omitempty"`
	Target    string `json:"target,omitempty"`
	Alias     string `json:"alias,omitempty"`
}
type treeInventory struct {
	Mount   uint64           `json:"mount"`
	Root    inventoryEntry   `json:"root"`
	Entries []inventoryEntry `json:"entries"`
}

func inventoryStat(path, kind string, s unix.Stat_t) inventoryEntry {
	return inventoryEntry{Path: path, Kind: kind, Mode: s.Mode & 07777, UID: s.Uid, GID: s.Gid, Size: s.Size, MtimeSec: s.Mtim.Sec, MtimeNsec: s.Mtim.Nsec, Device: strconv.FormatUint(uint64(s.Dev), 10), Inode: strconv.FormatUint(s.Ino, 10), Links: uint64(s.Nlink)}
}
func statStable(a, b unix.Stat_t) bool {
	return a.Dev == b.Dev && a.Ino == b.Ino && a.Mode == b.Mode && a.Nlink == b.Nlink && a.Uid == b.Uid && a.Gid == b.Gid && a.Size == b.Size && a.Mtim == b.Mtim && a.Ctim == b.Ctim
}
func openInventoryRegular(d *os.File, name string) (*os.File, error) {
	if !safeComponent(name) {
		return nil, errUnsafePath
	}
	fd, e := unix.Openat2(int(d.Fd()), name, &unix.OpenHow{Flags: unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC, Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV})
	if e != nil {
		return nil, errUnsafePath
	}
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(fd)
		return nil, errUnsafePath
	}
	return os.NewFile(uintptr(fd), name), nil
}
func hashInventoryFile(ctx context.Context, d *os.File, name string, before unix.Stat_t, w io.Writer) (string, error) {
	if before.Size < 0 || before.Size > maxInventoryBytes {
		return "", errBudget
	}
	f, e := openInventoryRegular(d, name)
	if e != nil {
		return "", e
	}
	defer f.Close()
	var a, b unix.Stat_t
	if unix.Fstat(int(f.Fd()), &a) != nil || !statStable(before, a) {
		return "", errAcquisitionHeld
	}
	h := sha256.New()
	if w != nil {
		w = io.MultiWriter(h, w)
	} else {
		w = h
	}
	buf := make([]byte, 128<<10)
	var n int64
	for n < before.Size {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		want := min(int64(len(buf)), before.Size-n)
		read, re := io.ReadFull(f, buf[:want])
		if re != nil || int64(read) != want {
			return "", errBodyRead
		}
		written, we := w.Write(buf[:read])
		if we != nil || written != read {
			return "", errBodyRead
		}
		n += int64(read)
	}
	var extra [1]byte
	if n, e := f.Read(extra[:]); n != 0 || e != io.EOF {
		return "", errAcquisitionHeld
	}
	if unix.Fstat(int(f.Fd()), &b) != nil || !statStable(a, b) || f.Close() != nil {
		return "", errAcquisitionHeld
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func inventoryTree(ctx context.Context, root *os.File) (treeInventory, error) {
	var out treeInventory
	var st unix.Stat_t
	if unix.Fstat(int(root.Fd()), &st) != nil {
		return out, errUnsafePath
	}
	out.Root = inventoryStat(".", "dir", st)
	m, e := mountIdentity(root)
	if e != nil {
		return out, e
	}
	out.Mount = m
	var total int64
	var walk func(*os.File, string, int) error
	walk = func(d *os.File, prefix string, depth int) error {
		if depth > maxInventoryDepth {
			return errBudget
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		fresh, e := openArchiveDir(anchorDir(d))
		if e != nil {
			return e
		}
		defer fresh.Close()
		var before, after unix.Stat_t
		if unix.Fstat(int(fresh.Fd()), &before) != nil {
			return errUnsafePath
		}
		entries, e := fresh.ReadDir(maxInventoryEntries - len(out.Entries) + 1)
		if e != nil && e != io.EOF || len(entries)+len(out.Entries) > maxInventoryEntries {
			return errBudget
		}
		slices.SortFunc(entries, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
		for _, entry := range entries {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if len(out.Entries) >= maxInventoryEntries {
				return errBudget
			}
			name := entry.Name()
			if !safeComponent(name) {
				return errUnsafePath
			}
			p := name
			if prefix != "" {
				p = prefix + "/" + name
			}
			if len(p) > 4096 {
				return errBudget
			}
			var s unix.Stat_t
			if unix.Fstatat(int(fresh.Fd()), name, &s, unix.AT_SYMLINK_NOFOLLOW) != nil {
				return errUnsafePath
			}
			switch s.Mode & unix.S_IFMT {
			case unix.S_IFDIR:
				child, e := openChildDir(fresh, name)
				if e != nil {
					return e
				}
				var opened unix.Stat_t
				if unix.Fstat(int(child.Fd()), &opened) != nil || !statStable(s, opened) {
					child.Close()
					return errUnsafePath
				}
				out.Entries = append(out.Entries, inventoryStat(p, "dir", s))
				e = walk(child, p, depth+1)
				ce := child.Close()
				if e != nil || ce != nil {
					return errAcquisitionHeld
				}
			case unix.S_IFREG:
				if s.Size < 0 || s.Size > maxInventoryBytes-total {
					return errBudget
				}
				total += s.Size
				v := inventoryStat(p, "file", s)
				v.SHA256, e = hashInventoryFile(ctx, fresh, name, s, nil)
				if e != nil {
					return e
				}
				out.Entries = append(out.Entries, v)
			case unix.S_IFLNK:
				b := make([]byte, 4097)
				n, e := unix.Readlinkat(int(fresh.Fd()), name, b)
				if e != nil || n >= len(b) {
					return errUnsafePath
				}
				var cur unix.Stat_t
				if unix.Fstatat(int(fresh.Fd()), name, &cur, unix.AT_SYMLINK_NOFOLLOW) != nil || !statStable(s, cur) {
					return errAcquisitionHeld
				}
				v := inventoryStat(p, "symlink", s)
				v.Target = string(b[:n])
				v.SHA256 = catalogueDigest(b[:n])
				out.Entries = append(out.Entries, v)
			default:
				return errUnsafePath // never read devices, FIFOs or sockets
			}
		}
		if unix.Fstat(int(fresh.Fd()), &after) != nil || !statStable(before, after) {
			return errAcquisitionHeld
		}
		return nil
	}
	if e = walk(root, "", 0); e != nil {
		return out, e
	}
	// Determine aliases only after a complete inventory. An out-of-tree
	// alias is not a portable topology and cannot be qualified for migration.
	slices.SortFunc(out.Entries, func(a, b inventoryEntry) int { return strings.Compare(a.Path, b.Path) })
	first := map[string]string{}
	counts := map[string]uint64{}
	for i := range out.Entries {
		v := &out.Entries[i]
		if v.Kind != "file" {
			continue
		}
		k := v.Device + ":" + v.Inode
		counts[k]++
		if f, ok := first[k]; ok {
			v.Alias = f
		} else {
			first[k] = v.Path
		}
	}
	for _, v := range out.Entries {
		if v.Kind == "file" && counts[v.Device+":"+v.Inode] != v.Links {
			return out, errAcquisitionHeld
		}
	}
	var after unix.Stat_t
	if unix.Fstat(int(root.Fd()), &after) != nil || !statStable(st, after) {
		return out, errAcquisitionHeld
	}
	raw, e := json.Marshal(out)
	if e != nil || len(raw) > maxInventoryManifest {
		return out, errBudget
	}
	return out, nil
}

// Compare portable content, names, metadata and alias topology, deliberately
// excluding physical identity. This is restore evidence, not intent rebind.
func samePortableInventory(a, b treeInventory) bool {
	if len(a.Entries) != len(b.Entries) {
		return false
	}
	norm := func(v inventoryEntry) inventoryEntry {
		v.Device = ""
		v.Inode = ""
		if v.Kind == "dir" {
			v.Size = 0
			v.Links = 0
		}
		return v
	}
	for i, v := range a.Entries {
		if norm(v) != norm(b.Entries[i]) {
			return false
		}
	}
	return true
}
func samePhysicalRoot(a, b treeInventory) bool {
	return a.Root.Device == b.Root.Device && a.Root.Inode == b.Root.Inode
}
func inventoryFingerprint(v any) (string, error) {
	data, e := json.Marshal(v)
	if e != nil || len(data) > 2*maxInventoryManifest {
		return "", errBudget
	}
	return catalogueDigest(data), nil
}
func inventoryParent(root *os.File, path string) (*os.File, string, error) {
	if path == "" || filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, "", errUnsafePath
	}
	parts := strings.Split(path, "/")
	for _, v := range parts {
		if !safeComponent(v) {
			return nil, "", errUnsafePath
		}
	}
	d, e := openArchiveDir(filepath.Join(anchorDir(root), filepath.Dir(path)))
	if e != nil {
		return nil, "", e
	}
	return d, parts[len(parts)-1], nil
}
func setInventoryTimes(d *os.File, name string, v inventoryEntry) error {
	ts := []unix.Timespec{{Sec: v.MtimeSec, Nsec: v.MtimeNsec}, {Sec: v.MtimeSec, Nsec: v.MtimeNsec}}
	return unix.UtimesNanoAt(int(d.Fd()), name, ts, unix.AT_SYMLINK_NOFOLLOW)
}
func setInventoryOwnership(f *os.File, v inventoryEntry) error {
	var st unix.Stat_t
	if unix.Fstat(int(f.Fd()), &st) != nil {
		return errUnsafePath
	}
	if st.Uid != v.UID || st.Gid != v.GID {
		if f.Chown(int(v.UID), int(v.GID)) != nil {
			return errUnsafePath
		}
	}
	return f.Chmod(os.FileMode(v.Mode & 0777))
}

// Copy only into an explicit empty/provisioning destination using exclusive
// creation. Symlink targets are copied as text, never followed. Intentional
// hardlinks are recreated inside the destination; all other aliases fail.
func copyInventoryTree(ctx context.Context, source, dest *os.File, inventory treeInventory, preexisting map[string]bool) error {
	for _, v := range inventory.Entries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if v.Mode&07000 != 0 {
			return errUnsafePath
		}
		src, name, e := inventoryParent(source, v.Path)
		if e != nil {
			return e
		}
		var before unix.Stat_t
		if unix.Fstatat(int(src.Fd()), name, &before, unix.AT_SYMLINK_NOFOLLOW) != nil {
			src.Close()
			return errUnsafePath
		}
		identity := inventoryStat(v.Path, v.Kind, before)
		if identity.Device != v.Device || identity.Inode != v.Inode || identity.Size != v.Size || identity.MtimeSec != v.MtimeSec || identity.MtimeNsec != v.MtimeNsec || identity.Mode != v.Mode || identity.Links != v.Links {
			src.Close()
			return errAcquisitionHeld
		}
		dst, _, e := inventoryParent(dest, v.Path)
		if e != nil {
			src.Close()
			return e
		}
		copyOne := func() error {
			switch v.Kind {
			case "dir":
				if !preexisting[v.Path] {
					if e := unix.Mkdirat(int(dst.Fd()), name, 0700); e != nil {
						return e
					}
				}
				d, e := openChildDir(dst, name)
				if e != nil {
					return e
				}
				defer d.Close()
				return d.Sync()
			case "symlink":
				if e := unix.Symlinkat(v.Target, int(dst.Fd()), name); e != nil {
					return e
				}
				if e := unix.Fchownat(int(dst.Fd()), name, int(v.UID), int(v.GID), unix.AT_SYMLINK_NOFOLLOW); e != nil {
					return e
				}
				return setInventoryTimes(dst, name, v)
			case "file":
				if preexisting[v.Path] {
					// Only stable locks created by the restore routine may
					// exist already, and their bytes must be identical.
					f, e := openRegularAt(dst, name, unix.O_RDONLY, 0)
					if e != nil {
						return e
					}
					defer f.Close()
					var st unix.Stat_t
					if unix.Fstat(int(f.Fd()), &st) != nil {
						return errUnsafePath
					}
					h, e := hashInventoryFile(ctx, dst, name, st, nil)
					if e != nil || h != v.SHA256 {
						return errAcquisitionHeld
					}
					if e = setInventoryOwnership(f, v); e != nil {
						return e
					}
					return setInventoryTimes(dst, name, v)
				}
				if v.Alias != "" {
					a, base, e := inventoryParent(dest, v.Alias)
					if e != nil {
						return e
					}
					defer a.Close()
					if e = unix.Linkat(int(a.Fd()), base, int(dst.Fd()), name, 0); e != nil {
						return e
					}
					return setInventoryTimes(dst, name, v)
				}
				f, e := openRegularAt(dst, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
				if e != nil {
					return e
				}
				defer f.Close()
				h, e := hashInventoryFile(ctx, src, name, before, f)
				if e != nil || h != v.SHA256 {
					return errAcquisitionHeld
				}
				if e = setInventoryOwnership(f, v); e != nil {
					return e
				}
				if e = setInventoryTimes(dst, name, v); e != nil {
					return e
				}
				return errors.Join(f.Sync(), f.Close())
			default:
				return errUnsafePath
			}
		}
		e = copyOne()
		se := dst.Sync()
		ce := errors.Join(src.Close(), dst.Close())
		if e != nil || se != nil || ce != nil {
			return errors.Join(e, se, ce)
		}
	}
	// Child creation changes directory mtimes; restore directory metadata
	// from leaves to root after all entries have been copied.
	for i := len(inventory.Entries) - 1; i >= 0; i-- {
		v := inventory.Entries[i]
		if v.Kind != "dir" {
			continue
		}
		d, name, e := inventoryParent(dest, v.Path)
		if e != nil {
			return e
		}
		child, e := openChildDir(d, name)
		if e != nil {
			d.Close()
			return e
		}
		e = setInventoryOwnership(child, v)
		se := setInventoryTimes(d, name, v)
		ce := errors.Join(child.Sync(), child.Close(), d.Sync(), d.Close())
		if e != nil || se != nil || ce != nil {
			return errors.Join(e, se, ce)
		}
	}
	return dest.Sync()
}
