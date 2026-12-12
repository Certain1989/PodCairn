package podcairn

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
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
// check its exact binding/schema/integrity and compare its bytes before SQL.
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

// Apply the one registered v29-to-v30 cursor transition under both writer
// locks before runtime access. Unknown or older schemas remain refused.
func upgradeLockedCatalogue(ctx context.Context, r *archiveRoots) error {
	if ctx.Err() != nil || r.catalogue == nil {
		return errUpgradeSchema
	}
	if r.catalogue.version == catalogueVersion {
		return nil
	}
	if r.catalogue.version != 29 || catalogueVersion != 30 {
		return errUpgradeSchema
	}
	digest, err := expectedSchemaDigest(ctx, catalogueVersion)
	if err != nil {
		return errUpgradeSchema
	}
	change := func(tx *sql.Tx) error {
		for _, statement := range []string{
			`ALTER TABLE archive ADD COLUMN verification_pass_complete INTEGER NOT NULL DEFAULT 0 CHECK(verification_pass_complete IN (0,1))`,
			`ALTER TABLE archive ADD COLUMN verification_bytes INTEGER NOT NULL DEFAULT 0 CHECK(verification_bytes>=0)`,
			`ALTER TABLE archive ADD COLUMN verification_objects INTEGER NOT NULL DEFAULT 0 CHECK(verification_objects>=0)`,
			`ALTER TABLE archive ADD COLUMN verification_class INTEGER NOT NULL DEFAULT 0 CHECK(verification_class BETWEEN 0 AND 2)`,
			`ALTER TABLE archive ADD COLUMN verification_wrapped INTEGER NOT NULL DEFAULT 0 CHECK(verification_wrapped BETWEEN 0 AND 7)`,
			`ALTER TABLE archive ADD COLUMN verification_cover_podcast_cursor TEXT NOT NULL DEFAULT '' CHECK(verification_cover_podcast_cursor='' OR (length(verification_cover_podcast_cursor)=32 AND verification_cover_podcast_cursor NOT GLOB '*[^0-9a-f]*'))`,
			`ALTER TABLE archive ADD COLUMN verification_cover_claim_cursor TEXT NOT NULL DEFAULT '' CHECK(length(CAST(verification_cover_claim_cursor AS BLOB))<=512)`,
			`ALTER TABLE archive ADD COLUMN verification_companion_cursor TEXT NOT NULL DEFAULT '' CHECK(verification_companion_cursor='' OR (length(verification_companion_cursor)=64 AND verification_companion_cursor NOT GLOB '*[^0-9a-f]*'))`,
			`UPDATE archive SET verification_class=2 WHERE singleton=1 AND EXISTS(SELECT 1 FROM companion_verification_schedule WHERE singleton=1 AND companion_first=1)`,
			`DROP TABLE companion_verification_schedule`,
			`CREATE INDEX episode_observation_age ON episodes(checked_at) WHERE phase='archived' AND checked_at IS NOT NULL`,
			`CREATE INDEX artwork_observation_age ON artwork_evidence(checked_at) WHERE checked_at IS NOT NULL`,
			`CREATE INDEX companion_file_observation_age ON companion_file_observations(checked_at)`,
			`CREATE INDEX rss_grants_restore_review ON rss_grants(grant_id) WHERE restore_pending=1`,
			`CREATE INDEX intents_restore_review ON intents(txn_id) WHERE held_reason='restored-identity-unverified'`,
			`CREATE INDEX deletion_intents_restore_review ON deletion_intents(podcast_id) WHERE held_reason='restored-identity-unverified'`,
			`CREATE INDEX artwork_intents_restore_review ON artwork_intents(podcast_id) WHERE restored=1`,
			`CREATE INDEX protected_promotions_restore_review ON protected_promotions(episode_id) WHERE restored=1`,
			`CREATE INDEX companion_file_intents_restore_review ON companion_file_intents(podcast_id) WHERE restored=1`,
			`CREATE INDEX companion_file_repairs_restore_review ON companion_file_repairs(txn_id) WHERE restored=1`,
			`PRAGMA user_version=30`,
		} {
			if _, e := tx.ExecContext(ctx, statement); e != nil {
				return e
			}
		}
		return nil
	}
	validate := func(ctx context.Context, q catalogueQuery) error {
		return validateCatalogueStructure(ctx, q, r.id, false, true, catalogueVersion, digest)
	}
	return commitCatalogueTransition(ctx, r, catalogueVersion, nil, change, validate)
}

// commitCatalogueTransition is used only while both writer roots are held,
// before the catalogue is exposed to normal runtime users. Each registered
// transition supplies its preservation proof and exact destination validator.
// A future schema is not admitted simply because this mechanism can test it.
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
	return nil
}
