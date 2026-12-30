package podcairn

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

const (
	maxMetadataJSONBytes = 8 << 20
	metadataHoldName     = "podcairn-metadata-uncertain"
	fdPrefix             = "/proc/self/fd/"
)

var (
	errArchiveNotFound = errors.New("archive not found")
	errUnsafePath      = errors.New("unsafe or inaccessible archive path")
	errOccupied        = errors.New("archive name occupied or ownership uncertain")
	errLegacyState     = errors.New("legacy state missing, invalid or exceeds limits")
	errWriterBusy      = errors.New("archive writer lock unavailable")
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
	switch {
	case errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.EXDEV):
		return nil, errUnsafePath
	case err != nil:
		return nil, errInspectionUncertain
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

// seenAt reports an entry that was found. pathExistsAt is for the opposite: only
// if it is false, the name is certainly free.
func seenAt(dir *os.File, name string) bool {
	var st unix.Stat_t
	return unix.Fstatat(int(dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil
}

func pathExistsAt(dir *os.File, name string) bool {
	var st unix.Stat_t
	return !errors.Is(unix.Fstatat(int(dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW), unix.ENOENT)
}
