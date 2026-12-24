package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

const (
	archivePrivate  = "podcairn-private"
	archiveLock     = "writer.lock"
	archiveSentinel = "archive-id"
	archiveStaging  = "staging"
	archiveRecovery = "recovery"
)

// Both root descriptors and their stable locks survive for the entire writer
// lifetime. Configuration always locks before media.
type archiveRoots struct {
	config, media, private, staging, recovery           *os.File
	configLock, mediaLock                               *os.File
	catalogue                                           *catalogue
	settings                                            *settingsStore
	configuration                                       Config
	id                                                  string
	permissions                                         archivePermissions
	rootInventoryIncomplete, stagingInventoryIncomplete atomic.Bool
	conflictsRead                                       sync.Map // podcast ID, if its feed was read again because of an ID conflict
	olderPagesRead                                      sync.Map // podcast ID to the last complete read of a paged feed
	covers                                              coverCache
	pictures                                            pictureArchive
	heldRetried                                         sync.Map // podcast ID to the ordinal up to which held episodes without a current assessment were retried since the start
}

func (r *archiveRoots) Close() error {
	var result error
	if r.catalogue != nil {
		result = r.catalogue.Close()
		r.catalogue = nil
	}
	if r.settings != nil {
		result = errors.Join(result, r.settings.Close())
		r.settings = nil
	}
	for _, f := range []**os.File{&r.staging, &r.recovery, &r.mediaLock, &r.private, &r.media, &r.configLock, &r.config} {
		if *f != nil {
			result = errors.Join(result, (*f).Close())
			*f = nil
		}
	}
	return result
}

func anchorDir(d *os.File) string { return fdPrefix + strconv.Itoa(int(d.Fd())) }

func openChildDir(parent *os.File, name string) (*os.File, error) {
	if !safeComponent(name) {
		return nil, errUnsafePath
	}
	return openArchiveDir(filepath.Join(anchorDir(parent), name))
}

// Mount IDs are checked from retained file descriptors, not from pathname
// existence. mountinfo additionally detects overlapping bind sources when
// the two distinct mount IDs refer to the same underlying filesystem.
func mountIdentity(dir *os.File) (uint64, error) {
	var st unix.Statx_t
	if unix.Statx(int(dir.Fd()), "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &st) != nil || st.Mask&unix.STATX_MNT_ID == 0 {
		return 0, errUnsafePath
	}
	return st.Mnt_id, nil
}

type mountSource struct{ device, root string }

func mountSources(ids ...uint64) (map[uint64]mountSource, error) {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, errUnsafePath
	}
	defer f.Close()
	data, err := readBounded(f, 2<<20)
	if err != nil {
		return nil, errUnsafePath
	}
	want := map[uint64]bool{}
	for _, id := range ids {
		want[id] = true
	}
	out := map[uint64]mountSource{}
	for _, line := range strings.Split(string(data), "\n") {
		parts := strings.Fields(line)
		if len(parts) < 6 {
			continue
		}
		id, e := strconv.ParseUint(parts[0], 10, 64)
		if e != nil || !want[id] {
			continue
		}
		// mountinfo escapes space, tab, newline and backslash in path fields.
		root := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(parts[3])
		if !filepath.IsAbs(root) {
			return nil, errUnsafePath
		}
		out[id] = mountSource{parts[2], filepath.Clean(root)}
	}
	if len(out) != len(want) {
		return nil, errUnsafePath
	}
	return out, nil
}

func pathWithin(a, b string) bool {
	rel, err := filepath.Rel(a, b)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

func qualifiedMount(dir *os.File, path string) (uint64, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return 0, errUnsafePath
	}
	parent, err := openAbsoluteDir(filepath.Dir(path))
	if err != nil {
		return 0, errUnsafePath
	}
	defer parent.Close()
	a, e1 := mountIdentity(dir)
	b, e2 := mountIdentity(parent)
	var fs unix.Statfs_t
	if e1 != nil || e2 != nil || a == b || unix.Fstatfs(int(dir.Fd()), &fs) != nil || (fs.Type != unix.EXT4_SUPER_MAGIC && fs.Type != unix.XFS_SUPER_MAGIC) {
		return 0, errUnsafePath
	}
	return a, nil
}

func openDistinctRoots(configPath, mediaPath string, requireMount bool) (*archiveRoots, error) {
	config, err := openAbsoluteDir(configPath)
	if err != nil {
		return nil, errUnsafePath
	}
	r := &archiveRoots{config: config}
	fail := func(e error) (*archiveRoots, error) { _ = r.Close(); return nil, e }
	r.media, err = openAbsoluteDir(mediaPath)
	if err != nil {
		return fail(errUnsafePath)
	}
	a, e1 := config.Stat()
	b, e2 := r.media.Stat()
	if e1 != nil || e2 != nil || os.SameFile(a, b) || !ownedPrivateDir(config) || !ownedMediaDirectory(r.media) {
		return fail(errUnsafePath)
	}
	ca, _ := filepath.Abs(configPath)
	ma, _ := filepath.Abs(mediaPath)
	if pathWithin(ca, ma) || pathWithin(ma, ca) {
		return fail(errUnsafePath)
	}
	if requireMount {
		cid, e1 := qualifiedMount(config, configPath)
		mid, e2 := qualifiedMount(r.media, mediaPath)
		if e1 != nil || e2 != nil || cid == mid {
			return fail(errUnsafePath)
		}
		sources, e := mountSources(cid, mid)
		if e != nil {
			return fail(e)
		}
		x, y := sources[cid], sources[mid]
		if x.device == y.device && (pathWithin(x.root, y.root) || pathWithin(y.root, x.root)) {
			return fail(errUnsafePath)
		}
	}
	return r, nil
}

func takeStableArchiveLock(dir *os.File, create bool) (*os.File, error) {
	flags := unix.O_RDWR
	var mode uint64
	if create {
		flags |= unix.O_CREAT | unix.O_EXCL
		mode = 0600
	}
	f, err := openRegularAt(dir, archiveLock, flags, mode)
	if err != nil {
		return nil, errWriterBusy
	}
	if !privateRegular(f) || unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		_ = f.Close()
		return nil, errWriterBusy
	}
	if create && (f.Sync() != nil || dir.Sync() != nil) {
		_ = f.Close()
		return nil, errWriterBusy
	}
	return f, nil
}

// Reject a provisional namespace and aliases of the reserved visible root.
// This also applies to the source of a restore, before creating target state.
func checkPrivateNamespace(ctx context.Context, media *os.File) error {
	if pathExistsAt(media, ".podcairn-private") || checkFolderName(ctx, media, archivePrivate) != nil {
		return errUnsafePath
	}
	return nil
}

func (r *archiveRoots) openPrivateDirs(ctx context.Context) error {
	if err := checkPrivateNamespace(ctx, r.media); err != nil {
		return err
	}
	var err error
	r.private, err = openChildDir(r.media, archivePrivate)
	if err != nil || !ownedPrivateDir(r.private) {
		return errUnsafePath
	}
	r.mediaLock, err = takeStableArchiveLock(r.private, false)
	if err != nil {
		return err
	}
	return r.openPrivateWorkDirs()
}

func (r *archiveRoots) openPrivateWorkDirs() error {
	var err error
	r.staging, err = openChildDir(r.private, archiveStaging)
	if err != nil || !ownedPrivateDir(r.staging) {
		return errUnsafePath
	}
	r.recovery, err = openChildDir(r.private, archiveRecovery)
	if err != nil || !ownedPrivateDir(r.recovery) {
		return errUnsafePath
	}
	return nil
}

func readArchiveID(dir *os.File) (string, error) {
	f, err := openRegularAt(dir, archiveSentinel, unix.O_RDONLY, 0)
	if err != nil {
		return "", errCatalogue
	}
	if !privateRegular(f) {
		_ = f.Close()
		return "", errCatalogue
	}
	data, e := readBounded(f, 33)
	closeErr := f.Close()
	id := strings.TrimSuffix(string(data), "\n")
	if e != nil || closeErr != nil || len(data) != 33 || !strings.HasSuffix(string(data), "\n") || !validRootBinding(id) {
		return "", errCatalogue
	}
	return id, nil
}

// Normal writer open never creates locks, directories, sentinel or catalogue.
// It also refuses pending initialization/restore; recovery is explicit.
func acquireArchiveRoots(ctx context.Context, configPath, mediaPath string, requireMount bool) (*archiveRoots, error) {
	return acquireArchiveRootsMode(ctx, configPath, mediaPath, requireMount, false)
}
func acquireArchiveRootsMode(ctx context.Context, configPath, mediaPath string, requireMount, readOnly bool) (*archiveRoots, error) {
	return acquireArchiveRootsPolicy(ctx, configPath, mediaPath, requireMount, readOnly, false)
}
func acquireArchiveRootsPolicy(ctx context.Context, configPath, mediaPath string, requireMount, readOnly, refuseJournal bool) (*archiveRoots, error) {
	return acquireConfiguredRoots(ctx, Config{ConfigDir: configPath, MediaDir: mediaPath, ManagementMode: "headless"}, requireMount, readOnly, refuseJournal)
}

// Acquire the two existing archive locks and establish independent binding
// before any SQLite connection can replay a journal.
func lockBoundArchiveRoots(ctx context.Context, cfg Config, requireMount bool) (*archiveRoots, error) {
	r, err := openDistinctRoots(cfg.ConfigDir, cfg.MediaDir, requireMount)
	if err != nil {
		return nil, err
	}
	fail := func(e error) (*archiveRoots, error) { _ = r.Close(); return nil, e }
	r.configLock, err = takeStableArchiveLock(r.config, false)
	if err != nil {
		return fail(err)
	}
	if restorePending(r.config) || metadataWritePending(r.config) || pathExistsAt(r.config, "config.json") || pathExistsAt(r.config, settingsRecoveryPending) {
		return fail(errCatalogue)
	}
	if err = r.openPrivateDirs(ctx); err != nil {
		return fail(err)
	}
	r.id, err = readArchiveID(r.private)
	if err != nil {
		return fail(err)
	}
	return r, nil
}

func acquireConfiguredRoots(ctx context.Context, cfg Config, requireMount, readOnly, refuseJournal bool) (*archiveRoots, error) {
	return acquireAdmittedRoots(ctx, cfg, requireMount, readOnly, refuseJournal, nil)
}

// Validate the bound catalogue, actual permissions and caller-specific
// admission against the recovered settings preview before consuming the
// original settings journal.
func acquireAdmittedRoots(ctx context.Context, cfg Config, requireMount, readOnly, refuseJournal bool, admit func(*archiveRoots, Config, settingsRecord) error) (*archiveRoots, error) {
	r, err := lockBoundArchiveRoots(ctx, cfg, requireMount)
	if err != nil {
		return nil, err
	}
	fail := func(e error) (*archiveRoots, error) { _ = r.Close(); return nil, e }
	if refuseJournal && (pathExistsAt(r.config, catalogueName+"-journal") || pathExistsAt(r.config, settingsName+"-journal")) {
		return fail(errCatalogue)
	}
	// Refuse an absent, incompatible or unsafe catalogue before opening
	// either store for recovery. The catalogue's full proof follows below.
	f, err := openRegularAt(r.config, catalogueName, unix.O_RDONLY, 0)
	if err != nil {
		return fail(errCatalogue)
	}
	version, ve := catalogueHeaderVersion(f)
	if ve == nil && privateRegular(f) && catalogueHeaderOK(f) {
		ve = catalogueVersionError(version)
	} else {
		ve = errCatalogue
	}
	if e := f.Close(); ve != nil {
		return fail(ve)
	} else if e != nil || !catalogueJournalSafe(r.config) {
		return fail(errCatalogue)
	}
	err = r.resolveAdmittedSettings(ctx, cfg, readOnly || refuseJournal, func(resolved Config, record settingsRecord) error {
		var e error
		r.catalogue, e = openCatalogueMode(ctx, r.config, r.id, false, readOnly)
		if e != nil {
			return e
		}
		if e = r.loadPermissions(ctx); e != nil {
			return e
		}
		if e = r.permissions.checkRequested(cfg); e != nil {
			return e
		}
		r.configuration = r.permissions.effectiveConfig(resolved)
		if admit != nil {
			return admit(r, r.configuration, record)
		}
		return nil
	})
	if err != nil {
		return fail(err)
	}
	return r, nil
}

func emptyDir(dir *os.File) bool {
	entries, err := dir.ReadDir(1)
	return len(entries) == 0 && err == io.EOF
}

func mkdirOwned(parent *os.File, name string) (*os.File, error) {
	if !visibleComponent(name) || unix.Mkdirat(int(parent.Fd()), name, 0700) != nil {
		return nil, errOccupied
	}
	if parent.Sync() != nil {
		return nil, errCatalogue
	}
	d, e := openChildDir(parent, name)
	if e != nil {
		return nil, e
	}
	if !ownedPrivateDir(d) {
		_ = d.Close()
		return nil, errUnsafePath
	}
	return d, nil
}

func writeArchiveID(dir *os.File, id string) error {
	if !validRootBinding(id) {
		return errCatalogue
	}
	f, err := openRegularAt(dir, archiveSentinel, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
	if err != nil {
		return errCatalogue
	}
	n, e := f.WriteString(id + "\n")
	s := f.Sync()
	c := f.Close()
	d := dir.Sync()
	if n != 33 || e != nil || s != nil || c != nil || d != nil {
		return errCatalogueUncertain
	}
	return nil
}

// Explicit initialization for a verified empty pair of roots only. No
// retry automatically adopts partial state. Pending or partial initialization
// is preserved, and ordinary startup refuses it.
func initializeEmptyArchive(ctx context.Context, configPath, mediaPath string, requireMount bool, permissions archivePermissions) (*archiveRoots, error) {
	r, err := openDistinctRoots(configPath, mediaPath, requireMount)
	if err != nil {
		return nil, err
	}
	if !emptyDir(r.config) || !emptyDir(r.media) {
		_ = r.Close()
		return nil, errOccupied
	}
	return initializeVerifiedEmptyRoots(ctx, r, permissions)
}

// Consumes the validated, empty root descriptors; on success the caller owns
// both writer locks. The exclusive creations remain the initialization gate.
func initializeVerifiedEmptyRoots(ctx context.Context, r *archiveRoots, permissions archivePermissions) (*archiveRoots, error) {
	fail := func(e error) (*archiveRoots, error) { _ = r.Close(); return nil, e }
	if !permissions.directory(r.media) {
		return fail(errUnsafePath)
	}
	r.permissions = permissions
	var err error
	r.configLock, err = takeStableArchiveLock(r.config, true)
	if err != nil {
		return fail(err)
	}
	r.private, err = mkdirOwned(r.media, archivePrivate)
	if err != nil {
		return fail(err)
	}
	r.mediaLock, err = takeStableArchiveLock(r.private, true)
	if err != nil {
		return fail(err)
	}
	r.staging, err = mkdirOwned(r.private, archiveStaging)
	if err != nil {
		return fail(err)
	}
	r.recovery, err = mkdirOwned(r.private, archiveRecovery)
	if err != nil {
		return fail(err)
	}
	r.id, err = randomName("")
	if err != nil {
		return fail(errCatalogue)
	}
	r.catalogue, err = initCatalogue(ctx, r.config, r.id, r.permissions)
	if err != nil {
		return fail(err)
	}
	r.settings, err = initSettingsStore(ctx, r.config, r.id)
	if err != nil {
		return fail(err)
	}
	record, err := r.settings.read(ctx)
	if err != nil {
		return fail(err)
	}
	r.configuration = permissions.effectiveConfig(r.configuration.withPreferences(defaultLocalPreferences(), record.revision))
	if err = writeArchiveID(r.private, r.id); err != nil {
		return fail(err)
	}
	if err = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE archive SET state='active' WHERE singleton=1 AND state='pending'")
		return err
	}); err != nil {
		return fail(err)
	}
	return r, nil
}

func (r *archiveRoots) loadPermissions(ctx context.Context) error {
	if e := r.catalogue.read(ctx, func(q *sql.Conn) error {
		var e error
		r.permissions, e = readArchivePermissions(ctx, q)
		return e
	}); e != nil {
		return e
	}
	if !r.permissions.directory(r.media) {
		return errUnsafePath
	}
	return nil
}
