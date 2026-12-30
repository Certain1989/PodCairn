package podcairn

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"

	"golang.org/x/sys/unix"
)

// Backup names are part of the existing recovery convention. Only an
// explicitly selected adjacent transition may name or create a backup.
func catalogueUpgradeBackupName(from, target int) (string, error) {
	if !supportedCatalogueVersion(from) || target <= from || target-from != 1 {
		return "", errUpgradeSchema
	}
	return fmt.Sprintf("catalogue-v%d-to-v%d", from, target), nil
}

var (
	errUpgradeBackup = errors.New("catalogue upgrade backup unavailable or unverified")
	errUpgradeHeld   = errors.New("catalogue upgrade blocked by unresolved transaction or staging evidence")
	errUpgradeSchema = errors.New("catalogue schema upgrade failed")
)

// Copies are kept at a known, visible place, one for each schema step. Never
// overwrite or silently adopt an interrupted or unrelated backup.
func upgradeBackupDir(parent *os.File, name string) (*os.File, error) {
	var d *os.File
	var e error
	if pathExistsAt(parent, name) {
		d, e = openChildDir(parent, name)
	} else {
		d, e = mkdirOwned(parent, name)
	}
	if e != nil {
		return nil, errUpgradeBackup
	}
	a, e := mountIdentity(parent)
	b, e2 := mountIdentity(d)
	if !ownedPrivateDir(d) || e != nil || e2 != nil || a != b {
		d.Close()
		return nil, errUpgradeBackup
	}
	return d, nil
}

func emptyDirectory(dir *os.File) bool {
	d, e := openArchiveDir(anchorDir(dir))
	if e != nil {
		return false
	}
	defer d.Close()
	_, e = d.ReadDir(1)
	return e == io.EOF
}

// wholePrivateOutput is privateOutput for a file that gets its name only when
// it is complete, so that an interrupted start leaves no part of it behind.
// Where the filesystem has no files without a name, only an error is cleaned up.
func wholePrivateOutput(dir *os.File, name string, write func(io.Writer) error) error {
	if done, e := unnamedOutput(dir, name, write); done {
		return e
	}
	return namedPrivateOutput(dir, name, write)
}

var openUnnamed = unix.Openat // tests replace it

// unnamedOutput writes a file without a name and gives it one when it is
// complete. It is not done if the filesystem can't do that.
func unnamedOutput(dir *os.File, name string, write func(io.Writer) error) (done bool, result error) {
	if !visibleComponent(name) {
		return true, errUnsafePath
	}
	fd, e := openUnnamed(int(dir.Fd()), ".", unix.O_TMPFILE|unix.O_WRONLY|unix.O_CLOEXEC, 0600)
	if e != nil {
		return !lacks(e, unix.EOPNOTSUPP, unix.EINVAL, unix.ENOSYS, unix.EISDIR), e
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()
	if e = errors.Join(write(f), f.Sync()); e != nil {
		return true, e
	}
	if e = unix.Linkat(unix.AT_FDCWD, fmt.Sprint("/proc/self/fd/", fd), int(dir.Fd()), name, unix.AT_SYMLINK_FOLLOW); e == nil || e == unix.EEXIST {
		return true, errors.Join(e, dir.Sync())
	}
	return !lacks(e, unix.EOPNOTSUPP, unix.EINVAL, unix.ENOSYS, unix.EPERM, unix.ENOENT, unix.EXDEV), e
}

// lacks tells a filesystem or container that can't do something, which these
// errors say, from one that could not do it now, as with a full disk.
func lacks(e error, signs ...unix.Errno) bool {
	return slices.ContainsFunc(signs, func(sign unix.Errno) bool { return errors.Is(e, sign) })
}

func namedPrivateOutput(dir *os.File, name string, write func(io.Writer) error) error {
	made := createdFiles{}
	defer made.close()
	e := made.output(dir, name, write)
	if e != nil && made[name] != nil {
		e = errors.Join(e, made.remove(dir, name), dir.Sync())
	} else if e == nil && !made.owns(dir, name) {
		return errUnsafePath
	}
	return e
}

func upgradeDBDigest(ctx context.Context, f *os.File, size int64) ([32]byte, error) {
	var digest [32]byte
	st, e := f.Stat()
	if e != nil || !privateRegular(f) || st.Size() != size || size <= 0 {
		return digest, errUpgradeBackup
	}
	h := sha256.New()
	n, e := io.Copy(h, backupContextReader{ctx, io.NewSectionReader(f, 0, size)})
	if e != nil || ctx.Err() != nil || n != size {
		return digest, errUpgradeBackup
	}
	copy(digest[:], h.Sum(nil))
	return digest, nil
}

// No scheduler or other catalogue users exist here. The retained root locks,
// checked file identity, full integrity check and absence of a DELETE journal
// make a stopped-writer copy consistent. Open the copy independently read-only,
// check its exact binding/schema/integrity and compare its bytes before SQL. A
// copy that an interrupted upgrade left holds the same rows. Anything else in
// its place stays there, and nothing is upgraded. While a backup is restored,
// that backup is the copy, so whatever is in this place doesn't matter.
func verifyUpgradeBackup(ctx context.Context, r *archiveRoots, target int) error {
	c := r.catalogue
	name, e := catalogueUpgradeBackupName(c.version, target)
	if e != nil {
		return e
	}
	if c.checkFile() != nil || pathExistsAt(r.config, catalogueName+"-journal") || c.fullIntegrity(ctx) != nil || pathExistsAt(r.config, catalogueName+"-journal") {
		return errUpgradeBackup
	}
	if r.catalogueKept {
		return nil
	}
	st, e := c.file.Stat()
	if e != nil || st.Size() <= 0 {
		return errUpgradeBackup
	}
	size := st.Size()
	want, e := upgradeDBDigest(ctx, c.file, size)
	if e != nil {
		return e
	}
	backups, e := upgradeBackupDir(r.config, "backups")
	if e != nil {
		return e
	}
	defer backups.Close()
	if e = verifyUpgradeCopy(ctx, r, backups, name, size, want); e != nil {
		slog.Error("the copy of the catalogue from before a database upgrade can't be written or used", "folder", "config/backups/"+name, "action", "check the free space and the owner and permissions of the folder; if it holds something else, move it out of config/backups and keep it")
		return e
	}
	current, e := upgradeDBDigest(ctx, c.file, size)
	if e != nil || current != want || c.checkFile() != nil || pathExistsAt(r.config, catalogueName+"-journal") {
		return errUpgradeBackup
	}
	return nil
}

// verifyUpgradeCopy makes the copy if its folder is empty, and refuses one that
// does not hold what the catalogue holds now.
func verifyUpgradeCopy(ctx context.Context, r *archiveRoots, backups *os.File, name string, size int64, want [32]byte) error {
	c := r.catalogue
	d, e := upgradeBackupDir(backups, name)
	if e != nil {
		return e
	}
	defer d.Close()
	if !pathExistsAt(d, catalogueName) {
		if !emptyDirectory(d) {
			return errUpgradeBackup
		}
		need, e := checkedArchiveBytes(size, 64<<20)
		if e != nil {
			return errUpgradeBackup
		}
		release, e := reserveEssentialDisk(d, need)
		if e != nil {
			return errUpgradeBackup
		}
		e = wholePrivateOutput(d, catalogueName, func(w io.Writer) error {
			n, e := io.Copy(w, backupContextReader{ctx, io.NewSectionReader(c.file, 0, size)})
			if e != nil || n != size || ctx.Err() != nil {
				return errUpgradeBackup
			}
			return nil
		})
		release()
		if e != nil {
			return errUpgradeBackup
		}
	}
	copyDB, e := openCatalogueMode(ctx, d, r.id, false, true)
	if e != nil {
		return errUpgradeBackup
	}
	got, digestErr := upgradeDBDigest(ctx, copyDB.file, size)
	same := digestErr == nil && got == want
	if !same {
		// Rolling back an interrupted upgrade restores every row, but not the
		// bytes of pages that were unused before.
		same = sameCatalogueRows(ctx, c, copyDB)
	}
	valid := copyDB.version == c.version && same && copyDB.fullIntegrity(ctx) == nil && copyDB.checkFile() == nil
	// Sync the independently verified exact file descriptor even when reusing
	// a copy left by interrupted startup, then persist the directory entries.
	syncErr := copyDB.file.Sync()
	closeErr := copyDB.Close()
	if !valid || syncErr != nil || closeErr != nil || d.Sync() != nil || backups.Sync() != nil || r.config.Sync() != nil {
		return errUpgradeBackup
	}
	return nil
}

func sameCatalogueRows(ctx context.Context, a, b *catalogue) bool {
	if a.version != b.version {
		return false
	}
	digest := func(c *catalogue) (v string, e error) {
		e = c.read(ctx, func(q *sql.Conn) error {
			v, e = catalogueRowsDigest(ctx, q, c.version)
			return e
		})
		return v, e
	}
	x, e := digest(a)
	y, e2 := digest(b)
	return e == nil && e2 == nil && x == y
}

func catalogueRowsDigest(ctx context.Context, q catalogueQuery, version int) (string, error) {
	h := sha256.New()
	_, e := exportLogicalRows(ctx, q, h, catalogueLogicalTables(version))
	return hex.EncodeToString(h.Sum(nil)), e
}

// upgradeLockedCatalogue brings the previous released schema up to date, under both writer
// locks and before the catalogue is used. A refused step leaves the old schema
// in place. An error alone does not prove that, nor does the missing log line:
// the change can be stored although its confirmation fails. The old release is
// certain to fit only while the directory of the verified copy does not exist,
// because that precedes every change, except while a backup is restored.
// Otherwise this release finishes the step.
func upgradeLockedCatalogue(ctx context.Context, r *archiveRoots) error {
	if ctx.Err() != nil || r.catalogue == nil {
		return errUpgradeSchema
	}
	if r.catalogue.version == 39 {
		if e := upgradeCatalogue40(ctx, r); e != nil {
			return e
		}
		slog.Info("database upgraded", "from", 39, "to", 40)
	}
	if r.catalogue.version != catalogueVersion {
		return errUpgradeSchema
	}
	return nil
}

// Schema 40 only adds an empty table.
func upgradeCatalogue40(ctx context.Context, r *archiveRoots) error {
	return upgradeKeepingRows(ctx, r, 40, catalogueAdditions40)
}

// upgradeKeepingRows applies the additions of one schema and proves that every
// row of every table of the version before is still the same.
func upgradeKeepingRows(ctx context.Context, r *archiveRoots, target int, additions string) error {
	want, e := expectedSchemaDigest(ctx, target)
	if e != nil {
		return e
	}
	var before string
	return commitCatalogueTransition(ctx, r, target, nil, func(tx *sql.Tx) (e error) {
		if before, e = catalogueRowsDigest(ctx, tx, target-1); e != nil {
			return e
		}
		_, e = tx.ExecContext(ctx, additions)
		return e
	}, func(ctx context.Context, q catalogueQuery) error {
		if e := validateCatalogueStructure(ctx, q, r.id, false, true, target, want); e != nil {
			return e
		}
		if after, e := catalogueRowsDigest(ctx, q, target-1); e != nil || after != before {
			return errUpgradeSchema
		}
		return checkCatalogueInvariants(ctx, q)
	})
}

// commitCatalogueTransition is used only while both writer roots are held,
// before the catalogue is exposed to normal runtime users. Each registered
// transition supplies its preservation proof and exact destination validator.
// A future schema is not admitted simply because this mechanism can test it.
//
// Foreign keys stay on. A change that rebuilds a referenced table must not
// drop it here: even with deferred foreign keys, DROP TABLE deletes the rows
// that reference it through ON DELETE CASCADE. Set those aside and drop their
// table first, as catalogue_v37.sql does. Adding columns or tables is safe.
func commitCatalogueTransition(ctx context.Context, r *archiveRoots, target int, preflight func() error, change func(*sql.Tx) error, validate func(context.Context, catalogueQuery) error) error {
	c := r.catalogue
	if c == nil || c.readOnly || c.recoveryRequired() || target <= c.version || target-c.version != 1 || change == nil || validate == nil {
		return errUpgradeSchema
	}
	if preflight != nil {
		if e := preflight(); e != nil {
			return e
		}
	}
	if e := verifyUpgradeBackup(ctx, r, target); e != nil {
		return e
	}
	if preflight != nil {
		if e := preflight(); e != nil {
			return e
		}
	}
	check := func(ctx context.Context, q catalogueQuery) error {
		var actual int
		if q.QueryRowContext(ctx, "PRAGMA user_version").Scan(&actual) != nil || actual != target {
			return errUpgradeSchema
		}
		return validate(ctx, q)
	}
	e := c.writeValidated(ctx, change, check)
	if e != nil {
		if errors.Is(e, errCatalogueUncertain) {
			return errCatalogueUncertain
		}
		if errors.Is(e, errUpgradeHeld) {
			return errUpgradeHeld
		}
		return errUpgradeSchema
	}
	c.version = target
	if r.config.Sync() != nil || c.read(ctx, func(q *sql.Conn) error { return check(ctx, q) }) != nil {
		c.poison()
		return errCatalogueUncertain
	}
	if target != catalogueVersion {
		return nil
	}
	// Ordinary writes compare the schema with the one validated here.
	return c.validate(ctx, false)
}
