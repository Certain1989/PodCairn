package podcairn

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

const (
	privateDirMode  = 0700
	privateFileMode = 0600
	sharedDirMode   = 0750
	sharedFileMode  = 0640
)

// Archive-owned private objects have no additional ACL authority. An ACL
// with a zero mask can still contain named entries, and a directory's default
// ACL can affect subsequently created objects without changing its mode bits.
// Refuse any extended ACL or unverifiable ACL state; do not repair existing
// ownership or permissions implicitly.
func noExtendedACL(fd int, directory bool) bool {
	if _, e := unix.Fgetxattr(fd, "system.posix_acl_access", nil); !errors.Is(e, unix.ENODATA) {
		return false
	}
	if directory {
		if _, e := unix.Fgetxattr(fd, "system.posix_acl_default", nil); !errors.Is(e, unix.ENODATA) {
			return false
		}
	}
	return true
}

// Retained protected audio and companion originals are never reader-group
// accessible, regardless of the published-media policy.
func retainedAudioMode(protected bool) uint32 {
	if protected {
		return privateFileMode
	}
	return sharedFileMode
}

func serviceOwned(st unix.Stat_t) bool {
	return st.Uid == uint32(os.Geteuid()) && st.Gid == uint32(os.Getegid())
}

func privateObject(f *os.File, directory bool) bool {
	if f == nil {
		return false
	}
	var st unix.Stat_t
	fd := int(f.Fd())
	if unix.Fstat(fd, &st) != nil || !serviceOwned(st) {
		return false
	}
	if directory {
		if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Mode&07777 != privateDirMode {
			return false
		}
	} else if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&07777 != privateFileMode || st.Nlink != 1 {
		return false
	}
	return noExtendedACL(fd, directory)
}

func ownedPrivateDir(f *os.File) bool { return privateObject(f, true) }
func privateRegular(f *os.File) bool  { return privateObject(f, false) }

// Media namespace admission checks the actual descriptor. The published
// directory policy currently admits the two safe modes, with the service
// group; private namespaces must independently require privateObject.
func ownedMediaDirectory(f *os.File) bool {
	if f == nil {
		return false
	}
	var st unix.Stat_t
	fd := int(f.Fd())
	return unix.Fstat(fd, &st) == nil && serviceOwned(st) && st.Mode&unix.S_IFMT == unix.S_IFDIR && (st.Mode&07777 == privateDirMode || st.Mode&07777 == sharedDirMode) && noExtendedACL(fd, true)
}

func openMediaDirectory(root *os.File, name string) (*os.File, error) {
	if !ownedMediaDirectory(root) {
		return nil, errUnsafePath
	}
	d, e := openChildDir(root, name)
	if e != nil {
		return nil, e
	}
	if !ownedMediaDirectory(d) {
		d.Close()
		return nil, errUnsafePath
	}
	return d, nil
}

// Creation is exclusive. Normalize only the directory just created by this
// writer (umask may remove the reader bits), never an existing directory.
func createMediaDirectory(root *os.File, name string) error {
	if !ownedMediaDirectory(root) || !safeComponent(name) {
		return errUnsafePath
	}
	if e := unix.Mkdirat(int(root.Fd()), name, sharedDirMode); e != nil {
		return e
	}
	d, e := openMediaDirectory(root, name)
	if e != nil {
		return e
	}
	defer d.Close()
	if unix.Fchmod(int(d.Fd()), sharedDirMode) != nil || !ownedMediaDirectory(d) || d.Sync() != nil || root.Sync() != nil {
		return errUnsafePath
	}
	return nil
}
