package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

var errSnapshotMediaMismatch = errors.New("retained media does not match catalogue snapshot; preserve all evidence")

// A catalogue-only snapshot does not contain media or in-flight physical
// evidence. Only admit an independently retained, exactly matching inventory.
// A newer or incomplete tree is never adopted, cleaned up, or re-downloaded.
// Use a disposable disk-backed path index rather than a history-sized map.
func verifySnapshotMedia(ctx context.Context, c *catalogue, inv treeInventory, p archivePermissions) error {
	expected, e := newScratchIndex(ctx, `CREATE TABLE expected(path TEXT PRIMARY KEY,kind TEXT NOT NULL,mode INTEGER NOT NULL,size INTEGER,sha256 TEXT) WITHOUT ROWID`)
	if e != nil {
		return e
	}
	defer expected.Close()
	tx, e := expected.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	add := func(path, kind string, mode uint32, size int64, hash string) error {
		_, e := tx.ExecContext(ctx, `INSERT INTO expected VALUES(?,?,?,?,?)`, path, kind, mode, size, hash)
		return e
	}
	if e = c.read(ctx, func(q *sql.Conn) error {
		// These physical mutation states cannot be reconstructed from a DB
		// alone, even if the remaining names happen to match the snapshot.
		for _, table := range []string{"intents", "deletion_intents", "artwork_intents", "protected_promotions", "companion_file_intents", "companion_file_repairs", "staging_holds"} {
			var present bool
			if e := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM "+table+")").Scan(&present); e != nil {
				return e
			}
			if present {
				return errSnapshotMediaMismatch
			}
		}
		for _, name := range []string{archivePrivate, archivePrivate + "/" + archiveStaging, archivePrivate + "/" + archiveRecovery} {
			if e := add(name, "dir", privateDirMode, 0, ""); e != nil {
				return e
			}
		}
		// Owned directories can legitimately be absent until first publication.
		rows, e := q.QueryContext(ctx, `SELECT podcast_id,folder_name FROM podcasts`)
		if e != nil {
			return e
		}
		for rows.Next() {
			var id, folder string
			if e = rows.Scan(&id, &folder); e != nil {
				rows.Close()
				return e
			}
			if !validRootBinding(id) || !validPodcastFolder(folder) {
				rows.Close()
				return errSnapshotMediaMismatch
			}
			for _, v := range []struct {
				path string
				mode uint32
			}{{folder, p.dirMode()}, {archivePrivate + "/" + protectedFolder(id), privateDirMode}} {
				if _, ok, e := inv.entry(ctx, v.path); e != nil {
					rows.Close()
					return e
				} else if ok {
					if e = add(v.path, "dir", v.mode, 0, ""); e != nil {
						rows.Close()
						return e
					}
				}
			}
		}
		if e = rows.Err(); e != nil {
			rows.Close()
			return e
		}
		rows.Close()
		// A complete expected set: every archived original, sidecar and
		// file-backed companion must match in both directions. No unknown path
		// is implicitly adopted by a snapshot (including foreign aliases).
		rows, e = q.QueryContext(ctx, `SELECT p.folder_name,p.podcast_id,n.exact_name,e.final_size,e.final_sha256,EXISTS(SELECT 1 FROM protected_originals o WHERE o.episode_id=e.episode_id) FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id LEFT JOIN path_claims n ON n.podcast_id=e.podcast_id AND n.episode_id=e.episode_id AND n.reason='owned' WHERE e.phase='archived'`)
		if e != nil {
			return e
		}
		for rows.Next() {
			var folder, id, name, hash string
			var size int64
			var protected bool
			if e = rows.Scan(&folder, &id, &name, &size, &hash, &protected); e != nil {
				rows.Close()
				return e
			}
			if !visibleComponent(name) || !validPodcastFolder(folder) || !validRootBinding(id) {
				rows.Close()
				return errSnapshotMediaMismatch
			}
			if protected {
				folder = archivePrivate + "/" + protectedFolder(id)
			}
			if e = add(folder+"/"+name, "file", p.fileMode(protected), size, hash); e != nil {
				rows.Close()
				return e
			}
		}
		if e = rows.Err(); e != nil {
			rows.Close()
			return e
		}
		rows.Close()
		rows, e = q.QueryContext(ctx, `SELECT p.folder_name,n.exact_name,a.size,a.sha256,n.reason FROM artwork_evidence a JOIN podcasts p ON p.podcast_id=a.podcast_id JOIN path_claims n ON n.podcast_id=a.podcast_id AND n.claim_key=a.claim_key`)
		if e != nil {
			return e
		}
		for rows.Next() {
			var folder, name, hash, reason string
			var size int64
			if e = rows.Scan(&folder, &name, &size, &hash, &reason); e != nil {
				rows.Close()
				return e
			}
			if !validPodcastFolder(folder) || name != coverFilename || reason != "sidecar" {
				rows.Close()
				return errSnapshotMediaMismatch
			}
			if e = add(folder+"/"+name, "file", p.fileMode(false), size, hash); e != nil {
				rows.Close()
				return e
			}
		}
		if e = rows.Err(); e != nil {
			rows.Close()
			return e
		}
		rows.Close()
		rows, e = q.QueryContext(ctx, `SELECT a.podcast_id,a.asset_id,f.size,a.sha256 FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id`)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var id, asset, hash string
			var size int64
			if e = rows.Scan(&id, &asset, &size, &hash); e != nil {
				return e
			}
			if !validRootBinding(id) || !safeComponent(companionFilename(asset)) {
				return errSnapshotMediaMismatch
			}
			if e = add(archivePrivate+"/"+protectedFolder(id)+"/"+companionFilename(asset), "file", privateFileMode, size, hash); e != nil {
				return e
			}
		}
		return rows.Err()
	}); e != nil {
		return e
	}
	if e = tx.Commit(); e != nil {
		return e
	}
	var n, seen int64
	if e = expected.QueryRowContext(ctx, `SELECT count(*) FROM expected`).Scan(&n); e != nil {
		return e
	}
	if e = inv.each(ctx, false, func(v inventoryEntry) error {
		if v.UID != p.uid || v.GID != p.gid || v.Alias != "" {
			return errSnapshotMediaMismatch
		}
		if v.Path == archivePrivate+"/"+archiveLock || v.Path == archivePrivate+"/"+archiveSentinel {
			if v.Kind != "file" || v.Mode != privateFileMode || v.Links != 1 {
				return errSnapshotMediaMismatch
			}
			return nil
		}
		var kind, hash string
		var mode uint32
		var size int64
		if e := expected.QueryRowContext(ctx, `SELECT kind,mode,size,sha256 FROM expected WHERE path=?`, v.Path).Scan(&kind, &mode, &size, &hash); e != nil {
			return errSnapshotMediaMismatch
		}
		if v.Kind != kind || v.Mode != mode || kind == "file" && (v.Links != 1 || v.Size != size || v.SHA256 != hash) {
			return errSnapshotMediaMismatch
		}
		seen++
		return nil
	}); e != nil {
		return e
	}
	if seen != n {
		return errSnapshotMediaMismatch
	}
	return nil
}

func snapshotRestoreVacant(d *os.File) bool {
	if restorePending(d) || metadataWritePending(d) || pathExistsAt(d, "config.json") || pathExistsAt(d, settingsRecoveryPending) {
		return false
	}
	for _, name := range []string{catalogueName, catalogueName + "-journal", catalogueName + "-wal", catalogueName + "-shm"} {
		if pathExistsAt(d, name) {
			return false
		}
	}
	return true
}

// Restore only to stopped, independently retained archive roots with their
// original binding, locks, permissions and settings. This is not an implicit
// rebind or an alternative to full backup/restore. Never replace a live DB.
func RestoreCatalogueSnapshot(cfg Config, path string) error {
	return restoreCatalogueSnapshot(context.Background(), cfg, path, true, nil)
}
func restoreCatalogueSnapshot(ctx context.Context, cfg Config, path string, requireMount bool, fault acquisitionFault) error {
	r, e := openDistinctRoots(cfg.ConfigDir, cfg.MediaDir, requireMount)
	if e != nil {
		return e
	}
	defer r.Close()
	r.configLock, e = takeStableArchiveLock(r.config, false)
	if e != nil {
		return e
	}
	if !snapshotRestoreVacant(r.config) {
		return errOccupied
	}
	if e = r.openPrivateDirs(ctx); e != nil {
		return e
	}
	r.id, e = readArchiveID(r.private)
	if e != nil {
		return e
	}
	d, e := externalRoot(path, r.config, r.media)
	if e != nil {
		return e
	}
	defer d.Close()
	source, e := openCatalogueMode(ctx, d, r.id, false, true)
	if e != nil {
		return e
	}
	defer source.Close()
	if e = source.read(ctx, func(q *sql.Conn) error { var e error; r.permissions, e = readArchivePermissions(ctx, q); return e }); e != nil {
		return e
	}
	if !r.permissions.directory(r.media) {
		return errUnsafePath
	}
	m, e := readCatalogueSnapshot(ctx, d, r.id, r.permissions)
	if e != nil {
		return e
	}
	effective, e := readArchiveConfig(ctx, r, cfg)
	if e != nil {
		return e
	}
	if _, e = managementTLSConfig(effective); e != nil {
		return e
	}
	// The expected snapshot directory must be a completed copy, not a held
	// publication or pruning stage. Its manifest also binds the database.
	if filepath.Base(path) != m.name() {
		return errCatalogueSnapshot
	}
	inv, e := inventoryTree(ctx, r.media)
	if e != nil {
		return e
	}
	defer inv.close()
	if e = verifySnapshotMedia(ctx, source, inv, r.permissions); e != nil {
		return e
	}
	need, e := checkedArchiveBytes(m.Size, m.Size, snapshotGrowth)
	if e != nil {
		return e
	}
	release, e := reserveSharedDisk(r.config, need)
	if e != nil {
		return e
	}
	defer release()
	if !snapshotRestoreVacant(r.config) {
		return errOccupied
	}
	if e = privateOutput(r.config, restoreMarker, func(w io.Writer) error { _, e := io.WriteString(w, r.id); return e }); e != nil {
		return e
	}
	if e = tripAcquisition(fault, "snapshot-restore-marked"); e != nil {
		return e
	}
	var st unix.Stat_t
	if unix.Fstat(int(source.file.Fd()), &st) != nil || st.Size != m.Size || source.checkFile() != nil {
		return errCatalogueSnapshot
	}
	if e = privateOutput(r.config, catalogueName, func(w io.Writer) error {
		hash, e := hashInventoryFile(ctx, d, catalogueName, st, w)
		if e != nil || hash != m.SHA256 {
			return errCatalogueSnapshot
		}
		return nil
	}); e != nil {
		return e
	}
	if e = tripAcquisition(fault, "snapshot-restore-copied"); e != nil {
		return e
	}
	actual, e := snapshotDBEvidence(ctx, r.config, r.id, r.permissions)
	if e != nil || actual.SHA256 != m.SHA256 || actual.Size != m.Size || actual.SchemaSHA256 != m.SchemaSHA256 {
		return errCatalogueSnapshot
	}
	if again, e := readCatalogueSnapshot(ctx, d, r.id, r.permissions); e != nil || again != m {
		return errCatalogueSnapshot
	}
	r.catalogue, e = openCatalogue(ctx, r.config, r.id, false)
	if e != nil {
		return e
	}
	release() // the checked catalogue transaction reserves its own journal space
	if e = sealRestoredCatalogue(ctx, r.catalogue, true); e != nil {
		return e
	}
	if e = tripAcquisition(fault, "snapshot-restore-sealed"); e != nil {
		return e
	}
	if e = upgradeLockedCatalogue(ctx, r); e != nil {
		return e
	}
	if e = r.catalogue.fullIntegrity(ctx); e != nil {
		return e
	}
	// Confirm that the retained tree did not change during recovery. Compare
	// exact identities as well as bytes, not only portable copy evidence.
	final, e := inventoryTree(ctx, r.media)
	if e != nil {
		return e
	}
	defer final.close()
	if inv.Root != final.Root || inv.Mount != final.Mount {
		return errSnapshotMediaMismatch
	}
	a, e := inv.count(ctx)
	if e != nil {
		return e
	}
	b, e := final.count(ctx)
	if e != nil || a != b {
		return errSnapshotMediaMismatch
	}
	if e = inv.each(ctx, false, func(v inventoryEntry) error {
		w, ok, e := final.entry(ctx, v.Path)
		if e != nil || !ok || v != w {
			return errSnapshotMediaMismatch
		}
		return nil
	}); e != nil {
		return e
	}
	if e = tripAcquisition(fault, "snapshot-restore-validated"); e != nil {
		return e
	}
	// The paths must still name the same qualified mount objects, and the
	// stable lock files and media sentinel must remain the held objects.
	current, e := openDistinctRoots(cfg.ConfigDir, cfg.MediaDir, requireMount)
	if e != nil {
		return e
	}
	defer current.Close()
	for _, pair := range [][2]*os.File{{r.config, current.config}, {r.media, current.media}} {
		a, e := directoryIdentity(pair[0])
		b, e2 := directoryIdentity(pair[1])
		if e != nil || e2 != nil || a != b {
			return errUnsafePath
		}
	}
	if !archiveReady(ctx, r) {
		return errCatalogueSnapshot
	}
	if e = unix.Unlinkat(int(r.config.Fd()), restoreMarker, 0); e != nil {
		return e
	}
	return r.config.Sync()
}
