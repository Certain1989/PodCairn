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

// A known, visible backup location bounds retained copies to one per schema
// step. Never overwrite or silently adopt an interrupted or unrelated backup.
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
// copy that an interrupted upgrade left must hold the same rows.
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
	d, e := upgradeBackupDir(backups, name)
	if e != nil {
		return e
	}
	defer d.Close()
	if !pathExistsAt(d, catalogueName) {
		need, e := checkedArchiveBytes(size, 64<<20)
		if e != nil {
			return errUpgradeBackup
		}
		release, e := reserveSharedDisk(d, need)
		if e != nil {
			return errUpgradeBackup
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
	current, e := upgradeDBDigest(ctx, c.file, size)
	if e != nil || current != want || c.checkFile() != nil || pathExistsAt(r.config, catalogueName+"-journal") {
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

// upgradeLockedCatalogue brings a released schema up to date, under both writer
// locks and before the catalogue is used. A refused step leaves the old schema
// in place. An error alone does not prove that, nor does the missing log line:
// the change can be stored although its confirmation fails. The old release is
// certain to fit only while the directory of the verified copy does not exist,
// because that precedes every change. Otherwise this release finishes the step.
func upgradeLockedCatalogue(ctx context.Context, r *archiveRoots) error {
	if ctx.Err() != nil || r.catalogue == nil {
		return errUpgradeSchema
	}
	if r.catalogue.version == 36 {
		if e := upgradeCatalogue37(ctx, r); e != nil {
			return e
		}
		slog.Info("catalogue upgraded", "from", 36, "to", 37)
	}
	if r.catalogue.version == 37 {
		if e := upgradeCatalogue38(ctx, r); e != nil {
			return e
		}
		slog.Info("catalogue upgraded", "from", 37, "to", 38)
	}
	if r.catalogue.version == 38 {
		if e := upgradeCatalogue39(ctx, r); e != nil {
			return e
		}
		slog.Info("catalogue upgraded", "from", 38, "to", 39)
	}
	if r.catalogue.version != catalogueVersion {
		return errUpgradeSchema
	}
	return nil
}

// Schema 37 adds empty tables, lets two triggers accept a new mount, and
// makes the table of unfinished work anew for one more kind of repair. Every
// existing row must stay the same.
func upgradeCatalogue37(ctx context.Context, r *archiveRoots) error {
	return upgradeKeepingRows(ctx, r, 37, catalogueAdditions37)
}

// Schema 38 only adds empty tables.
func upgradeCatalogue38(ctx context.Context, r *archiveRoots) error {
	return upgradeKeepingRows(ctx, r, 38, catalogueAdditions38)
}

// Schema 39 only adds empty tables.
func upgradeCatalogue39(ctx context.Context, r *archiveRoots) error {
	return upgradeKeepingRows(ctx, r, 39, catalogueAdditions39)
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
// table first, as schema 37 does. Adding columns or tables is safe.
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
