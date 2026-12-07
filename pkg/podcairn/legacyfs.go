package podcairn

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"golang.org/x/sys/unix"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	maxMetadataJSONBytes = 8 << 20
	metadataHoldName     = "podcairn-metadata-uncertain"
	fdPrefix             = "/proc/self/fd/"
)

var (
	errArchiveNotFound   = errors.New("archive not found")
	errUnsafePath        = errors.New("unsafe or inaccessible archive path")
	errOccupied          = errors.New("archive name occupied or ownership uncertain")
	errLegacyState       = errors.New("legacy state missing, invalid or exceeds limits")
	errWriterBusy        = errors.New("archive writer lock unavailable")
	errMetadataUncertain = errors.New("metadata commit uncertain; archive held")
)

func openAbsoluteDir(path string) (*os.File, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, errUnsafePath
	}
	root, err := unix.Open("/", unix.O_DIRECTORY|unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, errUnsafePath
	}
	defer unix.Close(root)
	rel := strings.TrimPrefix(abs, "/")
	if rel == "" {
		rel = "."
	}
	fd, err := unix.Openat2(root, rel, &unix.OpenHow{Flags: unix.O_DIRECTORY | unix.O_RDONLY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS})
	if err != nil {
		return nil, errUnsafePath
	}
	return os.NewFile(uintptr(fd), abs), nil
}

func openArchiveDir(path string) (*os.File, error) {
	if !strings.HasPrefix(path, fdPrefix) {
		return openAbsoluteDir(path)
	}
	first, rest, _ := strings.Cut(strings.TrimPrefix(path, fdPrefix), "/")
	fd, err := strconv.Atoi(first)
	if err != nil || fd < 3 {
		return nil, errUnsafePath
	}
	if rest == "" {
		rest = "."
	}
	n, err := unix.Openat2(fd, rest, &unix.OpenHow{Flags: unix.O_DIRECTORY | unix.O_RDONLY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV})
	if err != nil {
		return nil, errUnsafePath
	}
	return os.NewFile(uintptr(n), path), nil
}

func foldName(s string) string { return norm.NFC.String(cases.Fold().String(norm.NFC.String(s))) }

func safeComponent(s string) bool {
	return utf8.ValidString(s) && s != "" && s != "." && s != ".." && len(s) <= 255 && !strings.ContainsAny(s, "/\\\x00")
}

func openRegularAt(dir *os.File, name string, flags int, mode uint64) (*os.File, error) {
	if !safeComponent(name) {
		return nil, errUnsafePath
	}
	fd, err := unix.Openat2(int(dir.Fd()), name, &unix.OpenHow{Flags: uint64(flags | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK), Mode: mode, Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV})
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), name)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
		_ = f.Close()
		return nil, errUnsafePath
	}
	if flags&(unix.O_CREAT|unix.O_EXCL) == unix.O_CREAT|unix.O_EXCL && mode == privateFileMode && !privateRegular(f) {
		_ = f.Close()
		return nil, errUnsafePath
	}
	return f, nil
}

func validRootBinding(s string) bool {
	return len(s) == 32 && strings.Trim(s, "0123456789abcdef") == ""
}

// Visible names are an ownership constraint, not a filter on foreign inventory.
// Generic checked filesystem operations must still preserve unknown hidden files.
func visibleComponent(s string) bool {
	return safeComponent(s) && !strings.HasPrefix(s, ".")
}

func validPodcastFolder(s string) bool {
	return visibleComponent(s) && foldName(s) != archivePrivate
}

func metadataWritePending(dir *os.File) bool {
	return pathExistsAt(dir, metadataHoldName) || pathExistsAt(dir, ".podcairn-metadata-uncertain")
}

func randomName(prefix string) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b[:]), nil
}

func readRegularAt(dir *os.File, name string, max int64) ([]byte, error) {
	f, err := openRegularAt(dir, name, unix.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	data, err := readBounded(f, max)
	closeErr := f.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, errBodyRead
	}
	return data, nil
}

// Metadata files are the only replaceable owned objects. Only a known
// regular, single-link file may be replaced; all other occupants are held.
// A unique exclusive temp file, checked fsync/close and parent sync prevent
// false success. Existing bytes are never truncated in place.
func writeMetadataJSON(path string, data []byte) error {
	return writeMetadataJSONWithFault(path, data, nil)
}

// The fault hook is passed only by tests, at actual operation boundaries. A
// durable pre-rename marker is conservative: a surviving marker always holds
// this archive, even if the final metadata is readable. Never auto-clear it.
func writeMetadataJSONWithFault(path string, data []byte, fault func(string) error) error {
	fail := func(step string) bool { return fault != nil && fault(step) != nil }
	if len(data) > maxMetadataJSONBytes {
		return errLegacyState
	}
	dir, err := openArchiveDir(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	if metadataWritePending(dir) {
		return errMetadataUncertain
	}
	name := filepath.Base(path)
	old, err := readRegularAt(dir, name, maxMetadataJSONBytes)
	exists := err == nil
	if err != nil && !errors.Is(err, unix.ENOENT) {
		return errLegacyState
	}
	if exists && bytes.Equal(old, data) {
		return nil
	}
	// Nonblocking shared admission covers temp JSON plus the hold marker,
	// including writes initiated by HTTP while acquisition reserves space.
	release, err := reserveSharedDisk(dir, int64(len(data))+8192)
	if err != nil {
		return err
	}
	defer release()
	tmp, err := randomName("podcairn-json-")
	if err != nil {
		return errLegacyState
	}
	f, err := openRegularAt(dir, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
	if err != nil {
		return errLegacyState
	}
	defer unix.Unlinkat(int(dir.Fd()), tmp, 0)
	n, writeErr := 0, error(nil)
	if fail("write") {
		writeErr = errLegacyState
	} else {
		n, writeErr = f.Write(data)
	}
	syncErr := error(nil)
	if fail("file-sync") {
		syncErr = errLegacyState
	} else {
		syncErr = f.Sync()
	}
	closeErr := f.Close()
	if fail("close") {
		closeErr = errLegacyState
	}
	if n != len(data) || writeErr != nil || syncErr != nil || closeErr != nil {
		return errLegacyState
	}
	// Sync the marker before any namespace change. If the process or disk
	// fails afterwards, a subsequent reader refuses to use either generation.
	marker, err := openRegularAt(dir, metadataHoldName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
	if err != nil {
		return errMetadataUncertain
	}
	markerSync := marker.Sync()
	markerClose := marker.Close()
	if markerSync != nil || markerClose != nil || fail("marker-sync") || dir.Sync() != nil {
		return errMetadataUncertain
	}
	if fail("rename") {
		return errMetadataUncertain
	}
	if exists {
		// Writers are serialized by the root and podcast locks. Refuse a
		// changed occupant even if an unsupported external writer intervened.
		current, e := readRegularAt(dir, name, maxMetadataJSONBytes)
		if e != nil || !bytes.Equal(current, old) {
			return errOccupied
		}
		err = unix.Renameat(int(dir.Fd()), tmp, int(dir.Fd()), name)
	} else {
		err = unix.Renameat2(int(dir.Fd()), tmp, int(dir.Fd()), name, unix.RENAME_NOREPLACE)
	}
	if err != nil {
		return errMetadataUncertain
	}
	if fail("parent-sync") || dir.Sync() != nil {
		return errMetadataUncertain
	}
	// New metadata is now durable. If marker cleanup fails it can only
	// result in a conservative hold, never stale state or a false success.
	if unix.Unlinkat(int(dir.Fd()), metadataHoldName, 0) != nil || dir.Sync() != nil {
		return errMetadataUncertain
	}
	return nil
}

func pathExistsAt(dir *os.File, name string) bool {
	var st unix.Stat_t
	return !errors.Is(unix.Fstatat(int(dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW), unix.ENOENT)
}
