package podcairn

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Depth is a per-path traversal safety limit, not a total archive limit.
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
	Mount   uint64         `json:"mount"`
	Root    inventoryEntry `json:"root"`
	index   *sql.DB
	exclude [2]string
}

func inventoryStat(path, kind string, s unix.Stat_t) inventoryEntry {
	return inventoryEntry{Path: path, Kind: kind, Mode: s.Mode & 07777, UID: s.Uid, GID: s.Gid, Size: s.Size, MtimeSec: s.Mtim.Sec, MtimeNsec: s.Mtim.Nsec, Device: strconv.FormatUint(uint64(s.Dev), 10), Inode: strconv.FormatUint(s.Ino, 10), Links: uint64(s.Nlink)}
}
func statStable(a, b unix.Stat_t) bool {
	return a.Dev == b.Dev && a.Ino == b.Ino && a.Mode == b.Mode && a.Nlink == b.Nlink && a.Uid == b.Uid && a.Gid == b.Gid && a.Size == b.Size && a.Mtim == b.Mtim && a.Ctim == b.Ctim
}
func openInventoryRegular(d *os.File, name string, report bool) (*os.File, error) {
	if !safeComponent(name) {
		return nil, errUnsafePath
	}
	fd, e := unix.Openat2(int(d.Fd()), name, &unix.OpenHow{Flags: unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC, Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV})
	if e != nil {
		if report && localInventoryReadFailure(e) {
			return nil, e
		}
		return nil, errUnsafePath
	}
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(fd)
		return nil, errUnsafePath
	}
	return os.NewFile(uintptr(fd), name), nil
}

// Only an individually inaccessible regular file with unchanged checked
// identity may lack a digest in a report. A strict inventory never uses this
// exception, and ambiguous topology or a short/changing file still fails.
var errInventoryUnreadable = errors.New("inventory file unreadable")

func localInventoryReadFailure(err error) bool {
	return errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) || errors.Is(err, unix.EIO)
}

func checkedInventoryReadFailure(d *os.File, name string, before unix.Stat_t, cause error) error {
	if !localInventoryReadFailure(cause) || before.Mode&unix.S_IFMT != unix.S_IFREG {
		return errAcquisitionHeld
	}
	fd, err := unix.Openat2(int(d.Fd()), name, &unix.OpenHow{Flags: unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC, Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV})
	if err != nil {
		return errAcquisitionHeld
	}
	defer unix.Close(fd)
	var pinned, current unix.Stat_t
	if unix.Fstat(fd, &pinned) != nil || !statStable(before, pinned) || unix.Fstatat(int(d.Fd()), name, &current, unix.AT_SYMLINK_NOFOLLOW) != nil || !statStable(pinned, current) {
		return errAcquisitionHeld
	}
	return errInventoryUnreadable
}

func hashInventoryFile(ctx context.Context, d *os.File, name string, before unix.Stat_t, w io.Writer) (string, error) {
	return hashInventoryFileMode(ctx, d, name, before, w, false)
}

func hashInventoryFileMode(ctx context.Context, d *os.File, name string, before unix.Stat_t, w io.Writer, report bool) (string, error) {
	if before.Size < 0 {
		return "", errBudget
	}
	f, e := openInventoryRegular(d, name, report)
	if e != nil {
		if report && localInventoryReadFailure(e) {
			return "", checkedInventoryReadFailure(d, name, before, e)
		}
		return "", e
	}
	defer f.Close()
	var a, b unix.Stat_t
	if unix.Fstat(int(f.Fd()), &a) != nil || !statStable(before, a) || !noExtendedACL(int(f.Fd()), false) {
		return "", errAcquisitionHeld
	}
	h := sha256.New()
	if w != nil {
		w = io.MultiWriter(h, w)
	} else {
		w = h
	}
	buf := make([]byte, min(before.Size, 128<<10))
	var n int64
	for n < before.Size {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		want := min(int64(len(buf)), before.Size-n)
		read, re := io.ReadFull(f, buf[:want])
		if re != nil || int64(read) != want {
			if report && localInventoryReadFailure(re) && unix.Fstat(int(f.Fd()), &b) == nil && statStable(a, b) {
				return "", checkedInventoryReadFailure(d, name, before, re)
			}
			return "", errors.Join(errBodyRead, re)
		}
		written, we := w.Write(buf[:read])
		if we != nil || written != read {
			return "", errors.Join(errCopyWrite, we)
		}
		n += int64(read)
	}
	var extra [1]byte
	if n, e := f.Read(extra[:]); n != 0 || e != io.EOF {
		if report && n == 0 && localInventoryReadFailure(e) && unix.Fstat(int(f.Fd()), &b) == nil && statStable(a, b) {
			return "", checkedInventoryReadFailure(d, name, before, e)
		}
		return "", errAcquisitionHeld
	}
	if unix.Fstat(int(f.Fd()), &b) != nil || !statStable(a, b) || f.Close() != nil {
		return "", errAcquisitionHeld
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// errCopyWrite is a failure of the drive that receives a copy.
var errCopyWrite = fmt.Errorf("the copy could not be written: %w", errBodyRead)

type archivedNames struct{}
type archivedTree struct {
	name string // config or media, in a backup below backup/
	c    *catalogue
}

// withArchivedNames tells the log which directory is being read. While the
// catalogue is open, it also lets a complete copy name the files of the archive.
func withArchivedNames(ctx context.Context, tree string, c *catalogue) context.Context {
	return context.WithValue(ctx, archivedNames{}, archivedTree{tree, c})
}

// archivedName tells where something lies, for the log. Names that are not
// from the archive can be private, so they are left out: the number finds them.
func archivedName(ctx context.Context, path string, inode uint64) []any {
	known := false
	tree, _ := ctx.Value(archivedNames{}).(archivedTree)
	if c := tree.c; c != nil && tree.name == "media" {
		folder, name, file := strings.Cut(path, "/")
		_ = c.read(ctx, func(q *sql.Conn) error {
			if !file {
				return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM podcasts WHERE folder_name=?)`, folder).Scan(&known)
			}
			return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM podcasts p JOIN path_claims n ON n.podcast_id=p.podcast_id WHERE p.folder_name=? AND n.exact_name=? AND n.reason='owned')`, folder, name).Scan(&known)
		})
	}
	if known {
		return []any{"path", path}
	}
	folder := tree.name
	if folder == "" {
		folder = "config or media"
	}
	if folder == "media" && strings.HasPrefix(path, archivePrivate+"/"+archiveRecovery+"/") {
		folder = archivePrivate + "/" + archiveRecovery
	}
	return []any{"folder", folder, "inode", inode}
}

// nameUnreadFile tells which file ends a complete copy or comparison. Its
// result says only that there was one.
func nameUnreadFile(ctx context.Context, path string, inode uint64, e error) {
	if errors.Is(e, errCopyWrite) {
		reason := "write-error"
		if errors.Is(e, unix.ENOSPC) || errors.Is(e, unix.EDQUOT) {
			reason = "disk-full"
		}
		slog.Error("stopped because the copy of a file could not be written", "reason", reason)
		return
	}
	reason := "changed-or-unsuitable"
	switch {
	case errors.Is(e, context.Canceled) || errors.Is(e, context.DeadlineExceeded):
		return
	case errors.Is(e, unix.EIO):
		reason = "disk-read-error"
	case errors.Is(e, unix.EACCES) || errors.Is(e, unix.EPERM):
		reason = "permission-denied"
	}
	slog.Error("stopped at a file that could not be read completely", append(archivedName(ctx, path, inode), "reason", reason)...)
}

func inventoryTree(ctx context.Context, root *os.File) (treeInventory, error) {
	return inventoryTreeWithExpected(ctx, root, nil)
}

// inventoryTreeWithExpected is the report-only variant. When an expected
// path index is supplied, hash only regular files already claimed by that
// index. Unknown names can be classified from their checked namespace metadata
// without reading their contents.
func inventoryTreeWithExpected(ctx context.Context, root *os.File, expected *sql.DB) (out treeInventory, result error) {
	var e error
	out.index, e = newInventoryIndex(ctx)
	if e != nil {
		return out, e
	}
	defer func() {
		if result != nil {
			out.close()
		}
	}()
	tx, e := out.index.BeginTx(ctx, nil)
	if e != nil {
		return out, e
	}
	defer tx.Rollback()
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
		if unix.Fstat(int(fresh.Fd()), &before) != nil || !noExtendedACL(int(fresh.Fd()), true) {
			return errUnsafePath
		}
		for {
			entries, re := fresh.ReadDir(256)
			if re != nil && re != io.EOF {
				return re
			}
			for _, entry := range entries {
				if e := ctx.Err(); e != nil {
					return e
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
				if expected != nil {
					// Even an unclaimed file must belong to this mount. Do not
					// mistake a nested bind mount for stable namespace custody.
					var x unix.Statx_t
					if unix.Statx(int(fresh.Fd()), name, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID|unix.STATX_INO, &x) != nil || x.Mask&(unix.STATX_MNT_ID|unix.STATX_INO) != unix.STATX_MNT_ID|unix.STATX_INO || x.Mnt_id != out.Mount || x.Ino != s.Ino {
						return errUnsafePath
					}
				}
				switch s.Mode & unix.S_IFMT {
				case unix.S_IFDIR:
					// A subvolume can be entered like any folder, but what is in
					// it was never part of the archive.
					if s.Dev != st.Dev {
						slog.Error("stopped at a folder that is a volume of its own", append(archivedName(ctx, p, s.Ino), "action", "replace it by an ordinary folder, or move it out of the archive")...)
						return errSeparateVolume
					}
					child, e := openChildDir(fresh, name)
					if e != nil {
						return e
					}
					var opened unix.Stat_t
					if unix.Fstat(int(child.Fd()), &opened) != nil || !statStable(s, opened) {
						child.Close()
						return errUnsafePath
					}
					if e = insertInventory(ctx, tx, inventoryStat(p, "dir", s)); e != nil {
						child.Close()
						return e
					}
					e = walk(child, p, depth+1)
					ce := child.Close()
					if errors.Is(e, errSeparateVolume) {
						return e
					}
					if e != nil || ce != nil {
						return errAcquisitionHeld
					}
				case unix.S_IFREG:
					total, e = checkedArchiveBytes(total, s.Size)
					if e != nil {
						return e
					}
					v := inventoryStat(p, "file", s)
					hash := expected == nil
					if expected != nil {
						if e = expected.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM expected WHERE path=? AND kind='file')`, p).Scan(&hash); e != nil {
							return e
						}
					}
					if hash {
						v.SHA256, e = hashInventoryFileMode(ctx, fresh, name, s, nil, expected != nil)
						if e != nil && !(expected != nil && errors.Is(e, errInventoryUnreadable)) {
							nameUnreadFile(ctx, p, s.Ino, e)
							return e
						}
					}
					if e = insertInventory(ctx, tx, v); e != nil {
						return e
					}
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
					if e = insertInventory(ctx, tx, v); e != nil {
						return e
					}
				default:
					return errUnsafePath // never read devices, FIFOs or sockets
				}
			}
			if re == io.EOF {
				break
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
	// alias is not a portable topology and cannot be qualified for a portable backup.
	if e = finishInventory(ctx, tx); e != nil {
		return out, e
	}

	var after unix.Stat_t
	if unix.Fstat(int(root.Fd()), &after) != nil || !statStable(st, after) {
		return out, errAcquisitionHeld
	}
	if e = tx.Commit(); e != nil {
		return out, e
	}
	return out, nil
}

const expectedMediaIndexDDL = `CREATE TABLE expected(path TEXT PRIMARY KEY,kind TEXT NOT NULL,class TEXT NOT NULL,object_id TEXT NOT NULL,mode INTEGER NOT NULL,size INTEGER NOT NULL,sha256 TEXT NOT NULL) WITHOUT ROWID; CREATE TABLE expected_directory(path TEXT PRIMARY KEY,mode INTEGER NOT NULL,required INTEGER NOT NULL) WITHOUT ROWID`

func snapshotExpectedMediaIndex(ctx context.Context, c *catalogue, p archivePermissions) (_ *sql.DB, result error) {
	expected, err := newScratchIndex(ctx, expectedMediaIndexDDL)
	if err != nil {
		return nil, err
	}
	defer func() {
		if result != nil {
			expected.Close()
		}
	}()
	tx, err := expected.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	for _, path := range []string{archivePrivate, archivePrivate + "/" + archiveStaging, archivePrivate + "/" + archiveRecovery} {
		if _, err = tx.ExecContext(ctx, `INSERT INTO expected_directory VALUES(?,?,1)`, path, privateDirMode); err != nil {
			return nil, err
		}
	}
	add := func(path, class, id string, mode uint32, size int64, digest string) error {
		validID := validRootBinding(id)
		if class == "companion_file" {
			validID = len(id) == 64 && strings.Trim(id, "0123456789abcdef") == ""
		}
		if len(path) > 4096 || size <= 0 || !validID || len(digest) != 64 || strings.Trim(digest, "0123456789abcdef") != "" {
			return errCatalogueSnapshot
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO expected VALUES(?,'file',?,?,?,?,?)`, path, class, id, mode, size, digest); err != nil {
			return err
		}
		// Publication/retention claims require the containing directory.
		// Other podcast directories may be created lazily.
		return exactlyOne(tx.ExecContext(ctx, `UPDATE expected_directory SET required=1 WHERE path=?`, filepath.Dir(path)))
	}
	if err = c.read(ctx, func(q *sql.Conn) error {
		rows, e := q.QueryContext(ctx, `SELECT podcast_id,folder_name FROM podcasts`)
		if e != nil {
			return e
		}
		for rows.Next() {
			var podcast, folder string
			if e = rows.Scan(&podcast, &folder); e != nil {
				rows.Close()
				return e
			}
			if !validRootBinding(podcast) || !validPodcastFolder(folder) {
				rows.Close()
				return errCatalogueSnapshot
			}
			if _, e = tx.ExecContext(ctx, `INSERT INTO expected_directory VALUES(?,?,0),(?,?,0)`, folder, p.dirMode(), archivePrivate+"/"+protectedFolder(podcast), privateDirMode); e != nil {
				rows.Close()
				return e
			}
		}
		if e = rows.Err(); e != nil {
			rows.Close()
			return e
		}
		rows.Close()
		rows, e = q.QueryContext(ctx, `SELECT p.folder_name,p.podcast_id,n.exact_name,e.episode_id,e.final_size,e.final_sha256,EXISTS(SELECT 1 FROM protected_originals o WHERE o.episode_id=e.episode_id) FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id JOIN path_claims n ON n.podcast_id=e.podcast_id AND n.episode_id=e.episode_id AND n.reason='owned' WHERE e.phase='archived'`)
		if e != nil {
			return e
		}
		for rows.Next() {
			var folder, podcast, name, episode, digest string
			var size int64
			var protected bool
			if e = rows.Scan(&folder, &podcast, &name, &episode, &size, &digest, &protected); e != nil {
				rows.Close()
				return e
			}
			if !validPodcastFolder(folder) || !visibleComponent(name) || !validRootBinding(podcast) || !validRootBinding(episode) {
				rows.Close()
				return errCatalogueSnapshot
			}
			class := "audio"
			mode := p.fileMode(false)
			if protected {
				folder, class, mode = archivePrivate+"/"+protectedFolder(podcast), "protected_audio", privateFileMode
			}
			if e = add(folder+"/"+name, class, episode, mode, size, digest); e != nil {
				rows.Close()
				return e
			}
		}
		if e = rows.Err(); e != nil {
			rows.Close()
			return e
		}
		rows.Close()
		rows, e = q.QueryContext(ctx, `SELECT p.podcast_id,p.folder_name,n.exact_name,a.size,a.sha256,n.reason FROM artwork_evidence a JOIN podcasts p ON p.podcast_id=a.podcast_id JOIN path_claims n ON n.podcast_id=a.podcast_id AND n.claim_key=a.claim_key`)
		if e != nil {
			return e
		}
		for rows.Next() {
			var podcast, folder, name, digest, reason string
			var size int64
			if e = rows.Scan(&podcast, &folder, &name, &size, &digest, &reason); e != nil {
				rows.Close()
				return e
			}
			if !validRootBinding(podcast) || !validPodcastFolder(folder) || name != coverFilename || reason != "sidecar" {
				rows.Close()
				return errCatalogueSnapshot
			}
			if e = add(folder+"/"+name, "cover", podcast, p.fileMode(false), size, digest); e != nil {
				rows.Close()
				return e
			}
		}
		if e = rows.Err(); e != nil {
			rows.Close()
			return e
		}
		rows.Close()
		rows, e = q.QueryContext(ctx, `SELECT a.podcast_id,a.asset_id,f.size,a.sha256 FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id WHERE a.state='retained'`)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var podcast, asset, digest string
			var size int64
			if e = rows.Scan(&podcast, &asset, &size, &digest); e != nil {
				return e
			}
			name := companionFilename(asset)
			if !validRootBinding(podcast) || !safeComponent(name) {
				return errCatalogueSnapshot
			}
			if e = add(archivePrivate+"/"+protectedFolder(podcast)+"/"+name, "companion_file", asset, privateFileMode, size, digest); e != nil {
				return e
			}
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return expected, nil
}

// Compare portable content, names, metadata and alias topology, deliberately
// excluding physical identity. This is restore evidence, not intent rebind.
type inventoryMapping func(inventoryEntry) (inventoryEntry, error)

func samePortableInventory(ctx context.Context, a, b treeInventory) bool {
	return samePortableInventoryMapped(ctx, a, b, nil)
}

func samePortableInventoryMapped(ctx context.Context, a, b treeInventory, mapEntry inventoryMapping) bool {
	na, e := a.count(ctx)
	if e != nil {
		return false
	}
	nb, e := b.count(ctx)
	if e != nil || na != nb {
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
	return a.each(ctx, false, func(v inventoryEntry) error {
		w, ok, e := b.entry(ctx, v.Path)
		if e != nil || !ok {
			return errCatalogue
		}
		if mapEntry != nil {
			v, e = mapEntry(v)
			if e != nil {
				return e
			}
		}
		if norm(v) != norm(w) {
			return errCatalogue
		}
		return nil
	}) == nil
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
	return copyInventoryTreeMapped(ctx, source, dest, inventory, preexisting, nil)
}

func copyInventoryTreeMapped(ctx context.Context, source, dest *os.File, inventory treeInventory, preexisting map[string]bool, mapEntry inventoryMapping) error {
	if e := inventory.each(ctx, false, func(v inventoryEntry) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if v.Mode&07000 != 0 {
			return errUnsafePath
		}
		target := v
		if mapEntry != nil {
			var e error
			target, e = mapEntry(v)
			if e != nil {
				return e
			}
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
		if identity.Device != v.Device || identity.Inode != v.Inode || identity.Size != v.Size || identity.MtimeSec != v.MtimeSec || identity.MtimeNsec != v.MtimeNsec || identity.Mode != v.Mode || identity.UID != v.UID || identity.GID != v.GID || identity.Links != v.Links {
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
				if e := unix.Fchownat(int(dst.Fd()), name, int(target.UID), int(target.GID), unix.AT_SYMLINK_NOFOLLOW); e != nil {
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
					if e = setInventoryOwnership(f, target); e != nil {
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
					nameUnreadFile(ctx, v.Path, before.Ino, e)
					return errAcquisitionHeld
				}
				if e = setInventoryOwnership(f, target); e != nil {
					return e
				}
				if e = setInventoryTimes(dst, name, v); e != nil {
					return e
				}
				if e = errors.Join(f.Sync(), f.Close()); e != nil {
					nameUnreadFile(ctx, v.Path, before.Ino, errors.Join(errCopyWrite, e))
				}
				return e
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
		return nil
	}); e != nil {
		return e
	}
	// Child creation changes directory mtimes; restore directory metadata
	// from leaves to root after all entries have been copied.
	if e := inventory.each(ctx, true, func(v inventoryEntry) error {
		if v.Kind != "dir" {
			return nil
		}
		target := v
		if mapEntry != nil {
			var e error
			target, e = mapEntry(v)
			if e != nil {
				return e
			}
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
		e = setInventoryOwnership(child, target)
		se := setInventoryTimes(d, name, v)
		ce := errors.Join(child.Sync(), child.Close(), d.Sync(), d.Close())
		if e != nil || se != nil || ce != nil {
			return errors.Join(e, se, ce)
		}
		return nil
	}); e != nil {
		return e
	}
	return dest.Sync()
}
