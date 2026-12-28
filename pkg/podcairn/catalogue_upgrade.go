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

// Copies are kept at a known, visible place, one for each time an archive takes
// a schema step. It takes one again only after an older backup was restored.
const maxUpgradeCopies = 20

// Never overwrite or silently adopt an interrupted or unrelated backup.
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
// copy that an interrupted upgrade left holds the same rows. A sound copy with
// other rows is from before a restore: it stays, and the next name is taken.
func verifyUpgradeBackup(ctx context.Context, r *archiveRoots, target int) error {
	c := r.catalogue
	name, e := catalogueUpgradeBackupName(c.version, target)
	if e != nil {
		return e
	}
	if c.checkFile() != nil || pathExistsAt(r.config, catalogueName+"-journal") || c.fullIntegrity(ctx) != nil || pathExistsAt(r.config, catalogueName+"-journal") {
		return errUpgradeBackup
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
	for n := 1; ; n++ {
		place := upgradeCopyName(name, n)
		same, e := verifyUpgradeCopy(ctx, r, backups, place, size, want)
		if e != nil {
			noteUpgradeCopy(place)
			return e
		}
		if same {
			break
		}
		if n == maxUpgradeCopies {
			return errUpgradeBackup
		}
	}
	current, e := upgradeDBDigest(ctx, c.file, size)
	if e != nil || current != want || c.checkFile() != nil || pathExistsAt(r.config, catalogueName+"-journal") {
		return errUpgradeBackup
	}
	return nil
}

func upgradeCopyName(name string, n int) string {
	if n == 1 {
		return name
	}
	return fmt.Sprintf("%s-%d", name, n)
}

func noteUpgradeCopy(name string) {
	slog.Error("the copy of the catalogue from before a database upgrade can't be written or used", "folder", "config/backups/"+name, "action", "check the free space and the owner and permissions of the folder; if it holds something else, move it out of config/backups and keep it")
}

// checkUpgradeCopies finds out before a backup is restored whether the copies
// that are there would keep it from being upgraded afterwards.
func checkUpgradeCopies(ctx context.Context, r *archiveRoots, version int) error {
	if version == catalogueVersion || !pathExistsAt(r.config, "backups") {
		return nil
	}
	backups, e := upgradeBackupDir(r.config, "backups")
	if e != nil {
		return e
	}
	defer backups.Close()
	for ; version < catalogueVersion; version++ {
		name, e := catalogueUpgradeBackupName(version, version+1)
		if e != nil {
			return e
		}
		for n := 1; pathExistsAt(backups, upgradeCopyName(name, n)); n++ {
			if place := upgradeCopyName(name, n); n >= maxUpgradeCopies || !soundUpgradeCopy(ctx, r.id, backups, place, version) {
				noteUpgradeCopy(place)
				return errUpgradeBackup
			}
		}
	}
	return nil
}

func soundUpgradeCopy(ctx context.Context, archiveID string, backups *os.File, name string, version int) bool {
	d, e := upgradeBackupDir(backups, name)
	if e != nil {
		return false
	}
	defer d.Close()
	if !pathExistsAt(d, catalogueName) {
		return true // not written yet
	}
	c, e := openCatalogueMode(ctx, d, archiveID, false, true)
	if e != nil {
		return false
	}
	sound := c.version == version && c.fullIntegrity(ctx) == nil && c.checkFile() == nil
	return c.Close() == nil && sound
}

// verifyUpgradeCopy makes the copy if there is none, and reports whether the
// sound copy that is there holds what the catalogue holds now.
func verifyUpgradeCopy(ctx context.Context, r *archiveRoots, backups *os.File, name string, size int64, want [32]byte) (bool, error) {
	c := r.catalogue
	d, e := upgradeBackupDir(backups, name)
	if e != nil {
		return false, e
	}
	defer d.Close()
	fresh := !pathExistsAt(d, catalogueName)
	if fresh {
		need, e := checkedArchiveBytes(size, 64<<20)
		if e != nil {
			return false, errUpgradeBackup
		}
		release, e := reserveEssentialDisk(d, need)
		if e != nil {
			return false, errUpgradeBackup
		}
		e = privateOutput(d, catalogueName, func(w io.Writer) error {
			n, e := io.Copy(w, backupContextReader{ctx, io.NewSectionReader(c.file, 0, size)})
			if e != nil || n != size || ctx.Err() != nil {
				return errUpgradeBackup
			}
			return nil
		})
		release()
		if e != nil {
			return false, errUpgradeBackup
		}
	}
	copyDB, e := openCatalogueMode(ctx, d, r.id, false, true)
	if e != nil {
		return false, errUpgradeBackup
	}
	got, digestErr := upgradeDBDigest(ctx, copyDB.file, size)
	same := digestErr == nil && got == want
	if !same {
		// Rolling back an interrupted upgrade restores every row, but not the
		// bytes of pages that were unused before.
		same = sameCatalogueRows(ctx, c, copyDB)
	}
	valid := copyDB.version == c.version && copyDB.fullIntegrity(ctx) == nil && copyDB.checkFile() == nil
	// Sync the independently verified exact file descriptor even when reusing
	// a copy left by interrupted startup, then persist the directory entries.
	syncErr := copyDB.file.Sync()
	closeErr := copyDB.Close()
	if !valid || fresh && !same || syncErr != nil || closeErr != nil || d.Sync() != nil || backups.Sync() != nil || r.config.Sync() != nil {
		return false, errUpgradeBackup
	}
	return same, nil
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
// because that precedes every change. Otherwise this release finishes the step.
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
