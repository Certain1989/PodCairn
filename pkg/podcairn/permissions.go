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
func noExtendedACL(fd int, directory bool) bool { return checkNoACL(fd, directory) == nil }

// checkNoACL and checkPrivate tell what was found from what could not be looked
// at: the latter is errInspectionUncertain, see foundUnsafe.
func checkNoACL(fd int, directory bool) error {
	names := []string{"system.posix_acl_access", "system.posix_acl_default"}
	if !directory {
		names = names[:1]
	}
	for _, name := range names {
		if _, e := unix.Fgetxattr(fd, name, nil); e == nil {
			return errUnsafePath
		} else if !errors.Is(e, unix.ENODATA) {
			return errInspectionUncertain
		}
	}
	return nil
}

// foundUnsafe reports that a file or folder is not as it has to be, and not
// just that nobody could look at it.
func foundUnsafe(e error) bool {
	return errors.Is(e, errUnsafePath) && !errors.Is(e, errInspectionUncertain)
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

func (p archivePermissions) directory(f *os.File) bool { return p.checkDirectory(f) == nil }

func (p archivePermissions) checkDirectory(f *os.File) error {
	mode, e := mediaDirectoryMode(f)
	if e == nil && (!p.valid() || mode != p.dirMode()) {
		return errUnsafePath
	}
	return e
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

func privateObject(f *os.File, directory bool) bool { return checkPrivate(f, directory) == nil }

func checkPrivate(f *os.File, directory bool) error {
	if f == nil {
		return errInspectionUncertain
	}
	var st unix.Stat_t
	fd := int(f.Fd())
	if unix.Fstat(fd, &st) != nil {
		return errInspectionUncertain
	}
	if !serviceOwned(st) {
		return errUnsafePath
	}
	if directory {
		if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Mode&07777 != privateDirMode {
			return errUnsafePath
		}
	} else if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&07777 != privateFileMode || st.Nlink != 1 {
		return errUnsafePath
	}
	return checkNoACL(fd, directory)
}

func ownedPrivateDir(f *os.File) bool { return privateObject(f, true) }
func privateRegular(f *os.File) bool  { return privateObject(f, false) }

// Initial unbound root admission allows either supported mode. Once bound,
// archivePermissions.directory requires the selected exact directory mode.
func ownedMediaDirectory(f *os.File) bool {
	_, e := mediaDirectoryMode(f)
	return e == nil
}

func mediaDirectoryMode(f *os.File) (uint32, error) {
	var st unix.Stat_t
	if f == nil || unix.Fstat(int(f.Fd()), &st) != nil {
		return 0, errInspectionUncertain
	}
	mode := st.Mode & 07777
	if !serviceOwned(st) || st.Mode&unix.S_IFMT != unix.S_IFDIR || mode != privateDirMode && mode != sharedDirMode {
		return 0, errUnsafePath
	}
	return mode, checkNoACL(int(f.Fd()), true)
}

func (r *archiveRoots) openMediaDirectory(name string) (*os.File, error) {
	root := r.media
	if !validPodcastFolder(name) {
		return nil, errUnsafePath
	}
	if e := r.permissions.checkDirectory(root); e != nil {
		return nil, e
	}
	d, e := openChildDir(root, name)
	if e != nil {
		return nil, e
	}
	if e = r.permissions.checkDirectory(d); e == nil {
		e = checkSameVolume(root, d)
	}
	if e != nil {
		d.Close()
		return nil, e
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
