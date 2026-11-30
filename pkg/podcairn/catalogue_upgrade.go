package podcairn

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

const catalogueUpgradeBackup = "catalogue-v2-to-v3"
const catalogueUpgradeBackupV4 = "catalogue-v3-to-v4"

var (
	errUpgradeBackup = errors.New("catalogue upgrade backup unavailable or unverified")
	errUpgradeHeld   = errors.New("catalogue upgrade blocked by unresolved transaction or staging evidence")
	errUpgradeSchema = errors.New("catalogue schema upgrade failed")
)

// The offline command is retained for compatibility. Normal startup uses the
// same backed-up migration while holding both existing writer locks.
func UpgradeCatalogue(cfg Config) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	return upgradeCatalogue(ctx, cfg, true)
}
func upgradeCatalogue(ctx context.Context, cfg Config, requireMount bool) error {
	r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, requireMount)
	if e != nil {
		return e
	}
	defer r.Close()
	return upgradeLockedCatalogue(ctx, r)
}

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
	if e != nil || !privateRegular(f) || st.Size() != size || size <= 0 || size > maxInventoryBytes {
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
// check its exact binding/schema/integrity and compare its bytes before SQL.
func verifyUpgradeBackup(ctx context.Context, r *archiveRoots) error {
	c := r.catalogue
	if c.checkFile() != nil || pathExistsAt(r.config, catalogueName+"-journal") || c.fullIntegrity(ctx) != nil || pathExistsAt(r.config, catalogueName+"-journal") {
		return errUpgradeBackup
	}
	st, e := c.file.Stat()
	if e != nil || st.Size() <= 0 || st.Size() > maxInventoryBytes {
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
	name := catalogueUpgradeBackup
	if c.version == 3 {
		name = catalogueUpgradeBackupV4
	}
	d, e := upgradeBackupDir(backups, name)
	if e != nil {
		return e
	}
	defer d.Close()
	if !pathExistsAt(d, catalogueName) {
		release, e := reserveSharedDisk(d, size+(64<<20))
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
	valid := copyDB.version == c.version && digestErr == nil && got == want && copyDB.fullIntegrity(ctx) == nil && copyDB.checkFile() == nil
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

func upgradeLockedCatalogue(ctx context.Context, r *archiveRoots) error {
	if !supportedCatalogueVersion(r.catalogue.version) {
		return errCatalogue
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	for r.catalogue.version < catalogueVersion {
		from := r.catalogue.version
		migration := catalogueMigrationV3
		if from == 3 {
			migration = catalogueMigrationV4
		}
		if e := upgradeCatalogueStep(ctx, r, migration); e != nil {
			return e
		}
		slog.Info("catalogue schema upgraded", "from", from, "to", from+1)
	}
	return nil
}

// The SQL argument is an internal seam for testing transaction rollback; the
// only production caller uses the embedded, exact v2-to-v3 migration.
func upgradeCatalogueStep(ctx context.Context, r *archiveRoots, migration string) error {
	from := r.catalogue.version
	if (from != 2 && from != 3) || r.catalogue.readOnly {
		return errCatalogue
	}
	// A recorded staging hold alone is not evidence that bytes still exist.
	// Require complete stable empty directories, preserve all rows through the
	// migration, and leave actual reconciliation to the upgraded writer.
	if !upgradeScratchEmpty(r) {
		return errUpgradeHeld
	}
	var busy bool
	busyQuery := `SELECT EXISTS(SELECT 1 FROM intents)`
	if from == 3 {
		busyQuery += ` OR EXISTS(SELECT 1 FROM deletion_intents)`
	}
	if e := r.catalogue.read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, busyQuery).Scan(&busy)
	}); e != nil {
		return errUpgradeSchema
	}
	if busy {
		return errUpgradeHeld
	}
	if e := verifyUpgradeBackup(ctx, r); e != nil {
		return e
	}
	e := r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if e := tx.QueryRowContext(ctx, busyQuery).Scan(&busy); e != nil {
			return e
		}
		if busy || !upgradeScratchEmpty(r) {
			return errUpgradeHeld
		}
		before := sha256.New()
		n, e := exportLogicalRows(ctx, tx, before, catalogueLogicalTables(from))
		if e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, migration); e != nil {
			return e
		}
		var v int
		if e := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&v); e != nil || v != from+1 {
			return errUpgradeSchema
		}
		after := sha256.New()
		m, e := exportLogicalRows(ctx, tx, after, catalogueLogicalTables(from))
		if e != nil || n != m || !bytes.Equal(before.Sum(nil), after.Sum(nil)) {
			return errUpgradeSchema
		}
		return validateCatalogueQuery(ctx, tx, r.id, false, true)
	})
	if e != nil {
		if errors.Is(e, errCatalogueUncertain) {
			return errCatalogueUncertain
		}
		if errors.Is(e, errUpgradeHeld) {
			return errUpgradeHeld
		}
		return errUpgradeSchema
	}
	r.catalogue.version = from + 1
	if r.config.Sync() != nil || r.catalogue.fullIntegrity(ctx) != nil {
		return errCatalogueUncertain
	}
	return nil
}

func upgradeScratchEmpty(r *archiveRoots) bool {
	for _, name := range []string{archiveStaging, archiveRecovery} {
		d, e := openChildDir(r.private, name)
		if e != nil {
			return false
		}
		var before, after unix.Stat_t
		ok := unix.Fstat(int(d.Fd()), &before) == nil && emptyDir(d) && unix.Fstat(int(d.Fd()), &after) == nil && statStable(before, after)
		if d.Close() != nil || !ok {
			return false
		}
	}
	return true
}
