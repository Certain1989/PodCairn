package podcairn

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

const (
	privateDirMode  = 0700
	privateFileMode = 0600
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

func privateObject(f *os.File, directory bool) bool {
	if f == nil {
		return false
	}
	var st unix.Stat_t
	fd := int(f.Fd())
	if unix.Fstat(fd, &st) != nil || st.Uid != uint32(os.Geteuid()) || st.Gid != uint32(os.Getegid()) {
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
