package podcairn

import (
	"context"
	"errors"
	"os"
	"strconv"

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

// The physical layout is bound once at provisioning. The designated reader
// group is the service's primary GID, so publication never depends on ambient
// supplementary groups or inherited ACLs. Logical identity is independent.
type archivePermissions struct {
	profile  string
	uid, gid uint32
}

func currentArchivePermissions(profile string) archivePermissions {
	return archivePermissions{profile, uint32(os.Geteuid()), uint32(os.Getegid())}
}

func (p archivePermissions) valid() bool {
	return (p.profile == "private" || p.profile == "shared") && p == currentArchivePermissions(p.profile)
}

func (p archivePermissions) dirMode() uint32 {
	if p.profile == "shared" {
		return sharedDirMode
	}
	return privateDirMode
}

func (p archivePermissions) fileMode(protected bool) uint32 {
	if !protected && p.profile == "shared" {
		return sharedFileMode
	}
	return privateFileMode
}

func (p archivePermissions) directory(f *os.File) bool {
	if !p.valid() || !ownedMediaDirectory(f) {
		return false
	}
	var st unix.Stat_t
	return unix.Fstat(int(f.Fd()), &st) == nil && st.Mode&07777 == p.dirMode()
}

// Source descriptors in verified backup catalogues describe the original
// deployment, not necessarily the effective identity of the restoring service.
func readArchivePermissionRecord(ctx context.Context, q catalogueQuery) (archivePermissions, error) {
	var p archivePermissions
	e := q.QueryRowContext(ctx, `SELECT permission_profile,owner_uid,owner_gid FROM archive WHERE singleton=1`).Scan(&p.profile, &p.uid, &p.gid)
	if e != nil || (p.profile != "private" && p.profile != "shared") || p.uid == ^uint32(0) || p.gid == ^uint32(0) {
		return p, errUnsafePath
	}
	return p, nil
}

func readArchivePermissions(ctx context.Context, q catalogueQuery) (archivePermissions, error) {
	p, e := readArchivePermissionRecord(ctx, q)
	if e != nil || !p.valid() {
		return p, errUnsafePath
	}
	return p, nil
}

// A supplied profile/group on ordinary opens is a confirmation of the
// bound layout, not an instruction to reclassify existing files.
func (p archivePermissions) checkRequested(cfg Config) error {
	if !p.valid() || (cfg.MediaPermissionProfile != "" || cfg.deploymentOverrides["MEDIA_PERMISSION_PROFILE"]) && cfg.MediaPermissionProfile != p.profile {
		return errManagementConfig
	}
	if cfg.MediaReaderGID != "" || cfg.deploymentOverrides["MEDIA_READER_GID"] {
		if p.profile != "shared" || cfg.MediaReaderGID != strconv.FormatUint(uint64(p.gid), 10) {
			return errManagementConfig
		}
	}
	return nil
}

func requestedArchivePermissions(cfg Config) (archivePermissions, error) {
	name := cfg.MediaPermissionProfile
	if name == "" {
		name = "private"
	}
	p := currentArchivePermissions(name)
	if e := p.checkRequested(cfg); e != nil {
		return p, e
	}
	if name == "shared" && cfg.MediaReaderGID == "" {
		return p, errManagementConfig
	}
	return p, nil
}

func (p archivePermissions) effectiveConfig(cfg Config) Config {
	cfg.MediaPermissionProfile = p.profile
	cfg.MediaReaderGID = ""
	if p.profile == "shared" {
		cfg.MediaReaderGID = strconv.FormatUint(uint64(p.gid), 10)
	}
	return cfg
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

// Initial unbound root admission allows either supported mode. Once bound,
// archivePermissions.directory requires the selected exact directory mode.
func ownedMediaDirectory(f *os.File) bool {
	if f == nil {
		return false
	}
	var st unix.Stat_t
	fd := int(f.Fd())
	return unix.Fstat(fd, &st) == nil && serviceOwned(st) && st.Mode&unix.S_IFMT == unix.S_IFDIR && (st.Mode&07777 == privateDirMode || st.Mode&07777 == sharedDirMode) && noExtendedACL(fd, true)
}

func (r *archiveRoots) openMediaDirectory(name string) (*os.File, error) {
	root := r.media
	if !r.permissions.directory(root) || !validPodcastFolder(name) {
		return nil, errUnsafePath
	}
	d, e := openChildDir(root, name)
	if e != nil {
		return nil, e
	}
	if !r.permissions.directory(d) {
		d.Close()
		return nil, errUnsafePath
	}
	return d, nil
}

// Creation is exclusive. Normalize only the directory just created by this
// writer (umask may remove the reader bits), never an existing directory.
func (r *archiveRoots) createMediaDirectory(name string) error {
	root := r.media
	if !r.permissions.directory(root) || !validPodcastFolder(name) {
		return errUnsafePath
	}
	if e := unix.Mkdirat(int(root.Fd()), name, r.permissions.dirMode()); e != nil {
		return e
	}
	d, e := openChildDir(root, name)
	if e != nil {
		return e
	}
	defer d.Close()
	if !ownedMediaDirectory(d) || unix.Fchmod(int(d.Fd()), r.permissions.dirMode()) != nil || !r.permissions.directory(d) || d.Sync() != nil || root.Sync() != nil {
		return errUnsafePath
	}
	return nil
}
