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
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
)

const catalogueUpgradeBackup = "catalogue-v2-to-v3"
const catalogueUpgradeBackupV4 = "catalogue-v3-to-v4"
const catalogueUpgradeBackupV5 = "catalogue-v4-to-v5"
const catalogueUpgradeBackupV6 = "catalogue-v5-to-v6"
const catalogueUpgradeBackupV7 = "catalogue-v6-to-v7"
const catalogueUpgradeBackupV8 = "catalogue-v7-to-v8"
const catalogueUpgradeBackupV9 = "catalogue-v8-to-v9"
const catalogueUpgradeBackupV10 = "catalogue-v9-to-v10"
const catalogueUpgradeBackupV11 = "catalogue-v10-to-v11"
const catalogueUpgradeBackupV12 = "catalogue-v11-to-v12"
const catalogueUpgradeBackupV13 = "catalogue-v12-to-v13"
const catalogueUpgradeBackupV14 = "catalogue-v13-to-v14"
const catalogueUpgradeBackupV15 = "catalogue-v14-to-v15"
const catalogueUpgradeBackupV16 = "catalogue-v15-to-v16"
const catalogueUpgradeBackupV17 = "catalogue-v16-to-v17"
const catalogueUpgradeBackupV18 = "catalogue-v17-to-v18"

var (
	errUpgradeBackup = errors.New("catalogue upgrade backup unavailable or unverified")
	errUpgradeHeld   = errors.New("catalogue upgrade blocked by unresolved transaction or staging evidence")
	errUpgradeSchema = errors.New("catalogue schema upgrade failed")
)

// The offline command is retained for compatibility. Normal startup uses the
// same backed-up migration while holding both existing writer locks.
func UpgradeCatalogue(cfg Config) error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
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
func verifyUpgradeBackup(ctx context.Context, r *archiveRoots) error {
	c := r.catalogue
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
	name := catalogueUpgradeBackup
	if c.version == 3 {
		name = catalogueUpgradeBackupV4
	} else if c.version == 4 {
		name = catalogueUpgradeBackupV5
	} else if c.version == 5 {
		name = catalogueUpgradeBackupV6
	} else if c.version == 6 {
		name = catalogueUpgradeBackupV7
	} else if c.version == 7 {
		name = catalogueUpgradeBackupV8
	} else if c.version == 8 {
		name = catalogueUpgradeBackupV9
	} else if c.version == 9 {
		name = catalogueUpgradeBackupV10
	} else if c.version == 10 {
		name = catalogueUpgradeBackupV11
	} else if c.version == 11 {
		name = catalogueUpgradeBackupV12
	} else if c.version == 12 {
		name = catalogueUpgradeBackupV13
	} else if c.version == 13 {
		name = catalogueUpgradeBackupV14
	} else if c.version == 14 {
		name = catalogueUpgradeBackupV15
	} else if c.version == 15 {
		name = catalogueUpgradeBackupV16
	} else if c.version == 16 {
		name = catalogueUpgradeBackupV17
	} else if c.version == 17 {
		name = catalogueUpgradeBackupV18
	}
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

func upgradeLockedCatalogue(ctx context.Context, r *archiveRoots) error {
	if !supportedCatalogueVersion(r.catalogue.version) {
		return errCatalogue
	}
	// Backup and integrity checks are whole-catalogue operations, not
	// individually timed network acquisitions. Honor the caller cancellation.
	for r.catalogue.version < catalogueVersion {
		from := r.catalogue.version
		migration := catalogueMigrationV3
		if from == 3 {
			migration = catalogueMigrationV4
		} else if from == 4 {
			migration = catalogueMigrationV5
		} else if from == 5 {
			migration = catalogueMigrationV6
		} else if from == 6 {
			migration = catalogueMigrationV7
		} else if from == 7 {
			migration = catalogueMigrationV8
		} else if from == 8 {
			migration = catalogueMigrationV9
		} else if from == 9 {
			migration = catalogueMigrationV10
		} else if from == 10 {
			migration = catalogueMigrationV11
		} else if from == 11 {
			migration = catalogueMigrationV12
		} else if from == 12 {
			migration = catalogueMigrationV13
		} else if from == 13 {
			migration = catalogueMigrationV14
		} else if from == 14 {
			migration = catalogueMigrationV15
		} else if from == 15 {
			migration = catalogueMigrationV16
		} else if from == 16 {
			migration = catalogueMigrationV17
		} else if from == 17 {
			migration = catalogueMigrationV18
		}
		if e := upgradeCatalogueStep(ctx, r, migration); e != nil {
			return e
		}
		slog.Info("catalogue schema upgraded", "from", from, "to", from+1)
	}
	return nil
}

type upgradeJournalRestrictions struct{ index *sql.DB }

func (r upgradeJournalRestrictions) close() {
	if r.index != nil {
		_ = r.index.Close()
	}
}

// Read stable journal keys in bounded pages, release the catalogue reader
// before checking physical evidence or opening another catalogue query.
func upgradeKeys(ctx context.Context, c *catalogue, query string, fn func(string) error) error {
	after := ""
	for {
		var keys []string
		e := c.read(ctx, func(q *sql.Conn) error {
			rows, e := q.QueryContext(ctx, query, after)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var key string
				if e = rows.Scan(&key); e != nil {
					return e
				}
				keys = append(keys, key)
			}
			return rows.Err()
		})
		if e != nil {
			return e
		}
		if len(keys) == 0 {
			return nil
		}
		for _, key := range keys {
			if e = ctx.Err(); e != nil {
				return e
			}
			if e = fn(key); e != nil {
				return e
			}
		}
		after = keys[len(keys)-1]
	}
}

// Catalogue-only migration never grants physical authority. Keep all old
// journal rows and record proposed restrictions in an independent scratch
// index until the transaction proves byte-equivalent logical preservation.
func upgradeJournalAllowance(ctx context.Context, r *archiveRoots, restricted *upgradeJournalRestrictions) (bool, error) {
	db, e := newScratchIndex(ctx, `CREATE TABLE allowed(name TEXT PRIMARY KEY) WITHOUT ROWID; CREATE TABLE unknown(name TEXT PRIMARY KEY) WITHOUT ROWID; CREATE TABLE ih(id TEXT PRIMARY KEY,episode TEXT NOT NULL,kind TEXT NOT NULL,phase TEXT NOT NULL) WITHOUT ROWID; CREATE TABLE dh(id TEXT PRIMARY KEY,generation INTEGER NOT NULL,phase TEXT NOT NULL) WITHOUT ROWID;`)
	if e != nil {
		return false, e
	}
	restricted.index = db
	var before, after unix.Stat_t
	if unix.Fstat(int(r.staging.Fd()), &before) != nil {
		return false, nil
	}
	e = upgradeKeys(ctx, r.catalogue, `SELECT txn_id FROM intents WHERE txn_id>? ORDER BY txn_id LIMIT 256`, func(id string) error {
		v, e := loadAcquisitionIntent(ctx, r.catalogue, id)
		if e != nil {
			return e
		}
		if v.stage != v.id+".mp3" || !validRootBinding(v.id) {
			return errUpgradeHeld
		}
		if v.stageID.inode != "" {
			if _, e = db.ExecContext(ctx, `INSERT INTO allowed VALUES(?)`, v.stage); e != nil {
				return e
			}
		}
		if v.rawID.inode != "" {
			if _, e = db.ExecContext(ctx, `INSERT INTO allowed VALUES(?)`, v.id+".raw"); e != nil {
				return e
			}
		}
		if v.hold == "restored-identity-unverified" {
			return nil
		}
		if !replayableJournalHold(v.kind, v.hold) {
			return errUpgradeHeld
		}
		var proved bool
		switch v.kind {
		case "acquire":
			proved = proveUpgradeAcquisition(ctx, r, v)
		case "repair":
			proved = proveUpgradeRepair(ctx, r, v.id)
		default:
			return errUpgradeHeld
		}
		if !proved && v.hold == "" {
			_, e = db.ExecContext(ctx, `INSERT INTO ih VALUES(?,?,?,?)`, v.id, v.episode, v.kind, v.phase)
			return e
		}
		return nil
	})
	if errors.Is(e, errUpgradeHeld) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	if r.catalogue.version >= 3 {
		e = upgradeKeys(ctx, r.catalogue, `SELECT podcast_id FROM deletion_intents WHERE podcast_id>? ORDER BY podcast_id LIMIT 256`, func(id string) error {
			p, e := loadDeletionPlan(ctx, r.catalogue, id)
			if e != nil {
				return e
			}
			defer p.close()
			if p.held == "restored-identity-unverified" {
				return nil
			}
			if p.held != "" && p.held != "identity-or-namespace-unverified" {
				return errUpgradeHeld
			}
			if proveDeletionTopology(ctx, r, p, true) != nil && p.held == "" {
				_, e = db.ExecContext(ctx, `INSERT INTO dh VALUES(?,?,?)`, p.id, p.generation, p.phase)
				return e
			}
			return nil
		})
		if errors.Is(e, errUpgradeHeld) {
			return false, nil
		}
		if e != nil {
			return false, e
		}
	}
	d, e := openChildDir(r.private, archiveStaging)
	if e != nil {
		return false, nil
	}
	defer d.Close()
	if unix.Fstat(int(d.Fd()), &after) != nil || !statStable(before, after) {
		return false, nil
	}
	snap, e := snapshotDirectory(ctx, d)
	if e != nil {
		return false, e
	}
	defer snap.close()
	e = snap.each(ctx, func(entry directoryRecord) error {
		name := inventoryName(entry.Name())
		var allowed bool
		e := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM allowed WHERE name=?)`, name).Scan(&allowed)
		if e != nil {
			return e
		}
		if !allowed || !entry.Type().IsRegular() {
			_, e = db.ExecContext(ctx, `INSERT INTO unknown VALUES(?) ON CONFLICT DO NOTHING`, name)
			return e
		}
		return nil
	})
	if e != nil {
		return false, e
	}
	if !snap.stable(d) || !snap.stable(r.staging) || unix.Fstat(int(d.Fd()), &after) != nil || !statStable(before, after) {
		return false, nil
	}
	recovery, e := openChildDir(r.private, archiveRecovery)
	if e != nil {
		return false, nil
	}
	defer recovery.Close()
	return unix.Fstat(int(r.recovery.Fd()), &before) == nil && unix.Fstat(int(recovery.Fd()), &after) == nil && statStable(before, after) && ctx.Err() == nil, nil
}
func (r upgradeJournalRestrictions) apply(ctx context.Context, tx *sql.Tx) error {
	if r.index == nil {
		return nil
	}
	rows, e := r.index.QueryContext(ctx, `SELECT name FROM unknown ORDER BY name`)
	if e != nil {
		return e
	}
	for rows.Next() {
		var name string
		if e = rows.Scan(&name); e != nil {
			rows.Close()
			return e
		}
		if _, e = tx.ExecContext(ctx, `INSERT INTO staging_holds VALUES(?,'unknown-scratch') ON CONFLICT DO NOTHING`, name); e != nil {
			rows.Close()
			return e
		}
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return e
	}
	rows, e = r.index.QueryContext(ctx, `SELECT id,episode,kind,phase FROM ih ORDER BY id`)
	if e != nil {
		return e
	}
	for rows.Next() {
		var id, episode, kind, phase string
		if e = rows.Scan(&id, &episode, &kind, &phase); e != nil {
			rows.Close()
			return e
		}
		if e = exactlyOne(tx.ExecContext(ctx, `UPDATE intents SET held_reason='reconciliation-incomplete' WHERE txn_id=? AND kind=? AND phase=? AND held_reason IS NULL`, id, kind, phase)); e != nil {
			rows.Close()
			return e
		}
		if kind == "acquire" {
			if e = exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET phase=CASE WHEN phase='archived' THEN phase ELSE 'held' END,error_code=coalesce(error_code,'reconciliation-incomplete') WHERE episode_id=?`, episode)); e != nil {
				rows.Close()
				return e
			}
		}
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return e
	}
	rows, e = r.index.QueryContext(ctx, `SELECT id,generation,phase FROM dh ORDER BY id`)
	if e != nil {
		return e
	}
	defer rows.Close()
	for rows.Next() {
		var id, phase string
		var generation uint64
		if e = rows.Scan(&id, &generation, &phase); e != nil {
			return e
		}
		if e = exactlyOne(tx.ExecContext(ctx, `UPDATE deletion_intents SET held_reason='identity-or-namespace-unverified' WHERE podcast_id=? AND generation=? AND phase=? AND held_reason IS NULL`, id, generation, phase)); e != nil {
			return e
		}
	}
	return rows.Err()
}

func proveUpgradeAcquisition(ctx context.Context, r *archiveRoots, v acquisitionIntent) bool {
	if v.phase == "acquiring" && proveEmptyAcquisition(ctx, r, v) {
		return true
	}
	if v.phase != "acquiring" && v.phase != "prepared" && v.phase != "published_cleanup" {
		return false
	}
	if checkFolderName(ctx, r.media, v.folder) != nil {
		return false
	}
	d, e := openChildDir(r.media, v.folder)
	if e != nil {
		return false
	}
	defer d.Close()
	var before, after unix.Stat_t
	if unix.Fstat(int(d.Fd()), &before) != nil {
		return false
	}
	s, e := inspectIntentFile(r.staging, v.stage)
	defer s.close()
	if e != nil {
		return false
	}
	raw, e := inspectIntentFile(r.staging, v.id+".raw")
	defer raw.close()
	if e != nil {
		return false
	}
	var f *intentFile
	if v.final != "" {
		f, e = inspectIntentFile(d, v.final)
		defer f.close()
		if e != nil || checkFinalNames(ctx, d, v.final, f != nil) != nil {
			return false
		}
	}
	if v.phase == "acquiring" {
		if f != nil || s != nil && (!s.matches(v.stageID) || s.links != 1 || s.mode != 0600 && s.mode != 0640 || s.size > maxEpisodeBytes) || raw != nil && (!raw.matches(v.rawID) || raw.links != 1 || raw.mode != 0600 || raw.size > maxEpisodeBytes+1) {
			return false
		}
	} else {
		if raw != nil || v.rawID.inode != "" || v.final == "" || v.phase == "published_cleanup" && f == nil {
			return false
		}
		links := uint64(1)
		if s != nil && f != nil {
			links = 2
		}
		if s != nil && !validRepairFile(ctx, s, v.stageID, v.hash, v.size, links) || f != nil && !validRepairFile(ctx, f, v.stageID, v.hash, v.size, links) {
			return false
		}
	}
	current, e := openChildDir(r.media, v.folder)
	if e != nil {
		return false
	}
	defer current.Close()
	return ctx.Err() == nil && checkFolderName(ctx, r.media, v.folder) == nil && unix.Fstat(int(current.Fd()), &after) == nil && statStable(before, after)
}

func proveUpgradeRepair(ctx context.Context, r *archiveRoots, id string) bool {
	v, e := loadRepair(ctx, r.catalogue, id)
	if e != nil || !validRepairAuthority(v.authority) || !validRepairMode(v.mode) || v.stage != id+".mp3" {
		return false
	}
	if v.phase == "repair_preview" && !v.rawRemoval {
		if v.approved != "" || v.fingerprint != "" {
			return false
		}
		raw, e := inspectRepairScratch(ctx, r, id+".raw", v.rawID, true)
		if e != nil || v.hash != "" && raw.hash != "" {
			return false
		}
		s, e := inspectRepairScratch(ctx, r, v.stage, v.stageID, false)
		return e == nil && s.size <= v.reserved && (v.hash == "" && v.token == "" && v.expires == "" || validRepairCandidate(v) && v.token != "" && s.hash == v.hash && s.size == v.size && s.mode == 0640)
	}
	if v.phase == "repair_cancel_cleanup" || v.phase == "repair_preview" && v.rawRemoval {
		var stage, raw repairScratchProof
		e := r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT coalesce(cancel_stage_sha256,''),coalesce(cancel_stage_size,0),coalesce(cancel_stage_mode,0),coalesce(cancel_stage_stamp,''),coalesce(cancel_raw_sha256,''),coalesce(cancel_raw_size,0),coalesce(cancel_raw_stamp,'') FROM intents WHERE txn_id=?`, id).Scan(&stage.hash, &stage.size, &stage.mode, &stage.stamp, &raw.hash, &raw.size, &raw.stamp)
		})
		if e != nil || v.approved != "" || v.fingerprint != "" {
			return false
		}
		raw.mode = 0600
		_, e = checkRepairScratch(ctx, r, repairScratch{v.stage, v.stageID, stage, false})
		if e != nil {
			return false
		}
		_, e = checkRepairScratch(ctx, r, repairScratch{id + ".raw", v.rawID, raw, true})
		return e == nil
	}
	if !repairRawAbsent(r, v) || !validRepairCandidate(v) || v.approved != v.hash || v.fingerprint != v.token || v.token == "" {
		return false
	}
	d, _, e := repairTargetDir(ctx, r, v.folder, v.parent)
	if e != nil {
		return false
	}
	defer d.Close()
	state, stage, final, e := inspectRepairTopology(ctx, r, d, v)
	defer stage.close()
	defer final.close()
	if e != nil {
		return false
	}
	switch v.phase {
	case "repair_approved":
		return state == "pre" || state == "post"
	case "repair_exchanged":
		return repairDamaged(v.mode) && state == "post"
	case "published_cleanup":
		return state == "post" || state == "cleaned"
	default:
		return false
	}
}

// The SQL argument is an internal seam for testing transaction rollback; the
// only production caller uses the embedded, exact v2-to-v3 migration.
func upgradeCatalogueStep(ctx context.Context, r *archiveRoots, migration string) error {
	from := r.catalogue.version
	if from < 2 || from >= catalogueVersion || r.catalogue.readOnly {
		return errCatalogue
	}
	// Preserve every journal row through the verified backup and schema
	// transaction. Preflight again after the backup; exclusive root writer
	// locks exclude another application writer throughout this operation.
	var restricted upgradeJournalRestrictions
	defer func() { restricted.close() }()
	check := func() error {
		restricted.close()
		restricted = upgradeJournalRestrictions{}
		// v5 adds only observations; existing v4 journals retain their exact
		// authority and topology for ordinary recovery after migration.
		if from >= 4 {
			return nil
		}
		allowed, e := upgradeJournalAllowance(ctx, r, &restricted)
		if e != nil {
			return errUpgradeSchema
		}
		if !allowed {
			return errUpgradeHeld
		}
		return nil
	}
	if e := check(); e != nil {
		return e
	}
	if e := verifyUpgradeBackup(ctx, r); e != nil {
		return e
	}
	if e := check(); e != nil {
		return e
	}
	// v10 and v13 rebuild companion tables and v14 adds an index; reserve the additional database growth
	// separately from the normal transaction rollback-journal reservation.
	if from == 9 || from == 12 || from == 13 {
		st, e := r.catalogue.file.Stat()
		if e != nil || st.Size() < 0 {
			return errUpgradeBackup
		}
		need, e := checkedArchiveBytes(st.Size(), st.Size(), 64<<20)
		if e != nil {
			return errUpgradeBackup
		}
		release, e := reserveSharedDisk(r.config, need)
		if e != nil {
			return e
		}
		defer release()
	}
	e := r.catalogue.write(ctx, func(tx *sql.Tx) error {
		before := sha256.New()
		n, e := exportLogicalRows(ctx, tx, before, catalogueLogicalTables(from), from)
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
		m, e := exportLogicalRows(ctx, tx, after, catalogueLogicalTables(from), from)
		if e != nil || n != m || !bytes.Equal(before.Sum(nil), after.Sum(nil)) {
			return errUpgradeSchema
		}
		if from == 17 {
			var bad bool
			if e := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM rss_grants WHERE credential_type!='basic' OR restore_pending!=0)`).Scan(&bad); e != nil || bad {
				return errUpgradeSchema
			}
		}
		// First prove preservation of every old row above. Then restrict only
		// previously unheld journals whose current physical proof failed.
		// Their original phase, identities, digest and approval are untouched.
		// Only after proving old rows were preserved, reconcile bounded
		// namespace reservations; no physical operation is authorized.
		if e = restricted.apply(ctx, tx); e != nil {
			return e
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
