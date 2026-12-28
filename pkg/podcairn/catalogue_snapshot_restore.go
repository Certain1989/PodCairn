package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

var errSnapshotMediaMismatch = errors.New("retained media does not match catalogue snapshot; preserve all evidence")
var errSnapshotMediaMissing = fmt.Errorf("archived files are missing or changed: %w", errSnapshotMediaMismatch)

// File work in progress. A restore settles it; see settleRestoredWork.
var snapshotUnfinishedTables = []string{"intents", "deletion_intents", "artwork_intents", "protected_promotions", "companion_file_intents", "companion_file_repairs", "companion_removals", "staging_holds"}

func snapshotUnfinished(ctx context.Context, q catalogueQuery) (bool, error) {
	for _, table := range snapshotUnfinishedTables {
		var present bool
		if e := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM "+table+")").Scan(&present); e != nil || present {
			return present, e
		}
	}
	return false, nil
}

// A catalogue backup contains no media, and the archive usually went on after
// it. Compare every file with the backup: files written since then are counted
// and left alone, missing and changed ones are reported to the caller, and
// anything that a corrected copy would solve is refused. The index is on disk,
// so a long history doesn't fill the memory.
func compareSnapshotMedia(ctx context.Context, c *catalogue, inv treeInventory, p archivePermissions) (result *snapshotMedia, e error) {
	expected, e := newScratchIndex(ctx, `CREATE TABLE expected(path TEXT PRIMARY KEY,kind TEXT NOT NULL,mode INTEGER NOT NULL,size INTEGER,sha256 TEXT,owner TEXT NOT NULL,id TEXT NOT NULL,moved TEXT NOT NULL,state TEXT NOT NULL DEFAULT 'missing',observed TEXT,elsewhere INTEGER NOT NULL DEFAULT 0) WITHOUT ROWID; CREATE INDEX expected_state ON expected(state,owner,id); CREATE INDEX expected_moved ON expected(moved)`)
	if e != nil {
		return nil, e
	}
	result = &snapshotMedia{index: expected}
	defer func() {
		if e != nil {
			expected.Close()
		}
	}()
	tx, e := expected.BeginTx(ctx, nil)
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	add := func(path, kind string, mode uint32, size int64, hash, owner, id, moved string) error {
		_, e := tx.ExecContext(ctx, `INSERT INTO expected(path,kind,mode,size,sha256,owner,id,moved) VALUES(?,?,?,?,?,?,?,?)`, path, kind, mode, size, hash, owner, id, moved)
		return e
	}
	if e = c.read(ctx, func(q *sql.Conn) error {
		for _, name := range []string{archivePrivate, archivePrivate + "/" + archiveStaging, archivePrivate + "/" + archiveRecovery} {
			if e := add(name, "dir", privateDirMode, 0, "", "archive", "", ""); e != nil {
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
					if e = add(v.path, "dir", v.mode, 0, "", "folder", id, ""); e != nil {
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
		rows, e = q.QueryContext(ctx, `SELECT p.folder_name,p.podcast_id,n.exact_name,e.episode_id,coalesce(i.prepared_size,e.final_size),coalesce(i.prepared_sha256,e.final_sha256),EXISTS(SELECT 1 FROM protected_originals o WHERE o.episode_id=e.episode_id),CASE e.phase WHEN 'archived' THEN 'episode' ELSE 'prepared' END FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id LEFT JOIN intents i ON i.episode_id=e.episode_id AND i.kind='acquire' AND i.phase='prepared' AND e.phase='prepared' LEFT JOIN path_claims n ON n.podcast_id=e.podcast_id AND n.episode_id=e.episode_id AND n.reason='owned' WHERE e.phase='archived' OR i.phase='prepared'`)
		if e != nil {
			return e
		}
		for rows.Next() {
			var folder, id, name, episode, hash, owner, moved string
			var size int64
			var protected bool
			if e = rows.Scan(&folder, &id, &name, &episode, &size, &hash, &protected, &owner); e != nil {
				rows.Close()
				return e
			}
			if !visibleComponent(name) || !validPodcastFolder(folder) || !validRootBinding(id) {
				rows.Close()
				return errSnapshotMediaMismatch
			}
			if protected {
				// A private original may have been moved to its public folder since.
				moved = folder + "/" + name
				folder = archivePrivate + "/" + protectedFolder(id)
			}
			if e = add(folder+"/"+name, "file", p.fileMode(protected), size, hash, owner, episode, moved); e != nil {
				rows.Close()
				return e
			}
		}
		if e = rows.Err(); e != nil {
			rows.Close()
			return e
		}
		rows.Close()
		rows, e = q.QueryContext(ctx, `SELECT p.podcast_id,p.folder_name,n.exact_name,a.size,a.sha256,n.reason FROM artwork_evidence a JOIN podcasts p ON p.podcast_id=a.podcast_id JOIN path_claims n ON n.podcast_id=a.podcast_id AND n.claim_key=a.claim_key`)
		if e != nil {
			return e
		}
		for rows.Next() {
			var id, folder, name, hash, reason string
			var size int64
			if e = rows.Scan(&id, &folder, &name, &size, &hash, &reason); e != nil {
				rows.Close()
				return e
			}
			if !validPodcastFolder(folder) || name != coverFilename || reason != "sidecar" {
				rows.Close()
				return errSnapshotMediaMismatch
			}
			if e = add(folder+"/"+name, "file", p.fileMode(false), size, hash, "cover", id, ""); e != nil {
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
			if e = add(archivePrivate+"/"+protectedFolder(id)+"/"+companionFilename(asset), "file", privateFileMode, size, hash, "extra", asset, ""); e != nil {
				return e
			}
		}
		return rows.Err()
	}); e != nil {
		return nil, e
	}
	if e = tx.Commit(); e != nil {
		return nil, e
	}
	staged, e := inv.stagedNames(ctx)
	if e != nil {
		return nil, e
	}
	if e = inv.each(ctx, false, func(v inventoryEntry) error {
		if v.Path == archivePrivate+"/"+archiveLock || v.Path == archivePrivate+"/"+archiveSentinel {
			if v.Kind != "file" || v.Mode != privateFileMode || v.Links != 1 || v.UID != p.uid || v.GID != p.gid {
				return errSnapshotMediaMismatch
			}
			return nil
		}
		var kind, hash, owner string
		var mode uint32
		var size int64
		e := expected.QueryRowContext(ctx, `SELECT kind,mode,size,sha256,owner FROM expected WHERE path=?`, v.Path).Scan(&kind, &mode, &size, &hash, &owner)
		if errors.Is(e, sql.ErrNoRows) {
			// Written after the backup. It stays where it is; the start lists it
			// as unknown and no new file takes its name. Whether it is a private
			// original that was moved is known when all files were seen.
			moved, e := expected.ExecContext(ctx, `UPDATE expected SET elsewhere=1 WHERE moved=? AND kind=? AND size=? AND sha256=? AND ?`, v.Path, v.Kind, v.Size, v.SHA256, v.Links == 1 && v.Mode == p.fileMode(false) && v.UID == p.uid && v.GID == p.gid && v.Alias == "")
			if e != nil {
				return e
			}
			if n, _ := moved.RowsAffected(); n == 0 && v.Kind == "file" {
				result.newer++
			}
			return nil
		}
		if e != nil {
			return e
		}
		// Wrong owners, permissions, types or second names are mistakes of the
		// copy, not changes since the backup. They can be corrected.
		second := ""
		if kind == "file" && v.Links == 2 {
			// A kill while a file is put in place leaves its private name behind.
			second = staged[[2]string{v.Device, v.Inode}]
			if !publicationName(owner, filepath.Base(second)) {
				second = ""
			}
		}
		if v.UID != p.uid || v.GID != p.gid || v.Alias != "" && v.Alias != second || v.Kind != kind || v.Mode != mode || kind == "file" && v.Links != 1 && second == "" {
			return errSnapshotMediaMismatch
		}
		state := "same"
		if kind == "file" && (v.Size != size || v.SHA256 != hash) {
			state = "changed"
		}
		if second != "" && state == "same" { // of other bytes both names stay
			result.leftovers = append(result.leftovers, snapshotLeftover{filepath.Base(second), v.Device, v.Inode})
		}
		_, e = expected.ExecContext(ctx, `UPDATE expected SET state=?,observed=nullif(?,'') WHERE path=?`, state, v.SHA256, v.Path)
		return e
	}); e != nil {
		return nil, e
	}
	// The private original is gone, and a file with its bytes has the one name
	// in the podcast's folder that is reserved for it: only a completed move
	// leaves that. If it is still there, the other file is just a newer one.
	var newer int
	if e = expected.QueryRowContext(ctx, `SELECT count(*) FROM expected WHERE elsewhere=1 AND state!='missing'`).Scan(&newer); e != nil {
		return nil, e
	}
	result.newer += newer
	if _, e = expected.ExecContext(ctx, `UPDATE expected SET state='moved' WHERE elsewhere=1 AND state='missing'`); e != nil {
		return nil, e
	}
	var folders int
	if e = expected.QueryRowContext(ctx, `SELECT coalesce(sum(state='missing' AND kind='file' AND owner!='prepared'),0),coalesce(sum(state='changed' AND owner!='prepared'),0),coalesce(sum(state='missing' AND kind='dir'),0) FROM expected`).Scan(&result.missing, &result.changed, &folders); e != nil {
		return nil, e
	}
	if folders != 0 {
		return nil, errSnapshotMediaMismatch
	}
	return result, nil
}

// snapshotMedia tells how the media folder differs from a backup.
type snapshotMedia struct {
	index                   *sql.DB
	newer, missing, changed int
	leftovers               []snapshotLeftover
}

type snapshotLeftover struct{ name, device, inode string }

// publicationName reports whether a file of this kind is prepared under such a
// private name and gets its own as a second one. Extras are moved instead.
func publicationName(owner, name string) bool {
	switch owner {
	case "episode", "prepared":
		id, ok := strings.CutSuffix(name, ".mp3") // whatever its format
		return ok && validRootBinding(id)
	case "cover":
		id, ok := strings.CutPrefix(name, "cover-")
		return ok && validRootBinding(id)
	}
	return false
}

// stagedNames finds the private names of files that have a second one. It runs
// before the comparison because the index serves one question at a time.
func (inv treeInventory) stagedNames(ctx context.Context) (map[[2]string]string, error) {
	names := map[[2]string]string{}
	e := inv.each(ctx, false, func(v inventoryEntry) error {
		if v.Kind == "file" && v.Links == 2 && filepath.Dir(v.Path) == archivePrivate+"/"+archiveStaging {
			names[[2]string{v.Device, v.Inode}] = v.Path
		}
		return nil
	})
	return names, e
}

// removeRestoredLeftovers removes only the second name of an archived file
// whose bytes were just compared. The file itself stays.
func removeRestoredLeftovers(r *archiveRoots, m *snapshotMedia) error {
	for _, v := range m.leftovers {
		var st unix.Stat_t
		if unix.Fstatat(int(r.staging.Fd()), v.name, &st, unix.AT_SYMLINK_NOFOLLOW) != nil {
			return errSnapshotMediaMismatch
		}
		if now := inventoryStat(v.name, "file", st); now.Device != v.device || now.Inode != v.inode || st.Nlink != 2 {
			return errSnapshotMediaMismatch
		}
		if e := unix.Unlinkat(int(r.staging.Fd()), v.name, 0); e != nil {
			return e
		}
	}
	return r.staging.Sync()
}

func (m *snapshotMedia) each(ctx context.Context, owner string, fn func(id, state, observed string) error) error {
	after := ""
	for {
		var id, state, observed string
		e := m.index.QueryRowContext(ctx, `SELECT id,state,coalesce(observed,'') FROM expected WHERE state!='same' AND owner=? AND id>? ORDER BY id LIMIT 1`, owner, after).Scan(&id, &state, &observed)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		after = id
		if e = fn(id, state, observed); e != nil {
			return e
		}
	}
}

// settleRestoredWork drops the records of file work that was under way during
// the backup. It ended or was interrupted long ago, and only this database
// restore knows nothing about its outcome. No file is touched: leftovers are
// listed as unknown, and an episode without an archived file is fetched again.
func settleRestoredWork(ctx context.Context, r *archiveRoots, m *snapshotMedia) error {
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{
			`UPDATE episodes SET phase='pending',error_code=NULL WHERE final_sha256 IS NULL AND episode_id IN (SELECT episode_id FROM intents WHERE kind='acquire' AND phase='acquiring')`,
			// A checked download that was about to get its name counts as
			// archived. If its file isn't there, it is missing like any other
			// and can be downloaded again. Its name can't be given up.
			`UPDATE episodes SET phase='archived',format=i.prepared_format,final_size=i.prepared_size,final_sha256=i.prepared_sha256,hash_origin='acquired_final',archived_at=i.now,verification_status='verified',error_code=NULL,acquisition_failed_at=NULL,acquisition_failures=0,acquisition_failure_state='none' FROM (SELECT *,CAST(strftime('%s','now') AS INTEGER)*1000 AS now FROM intents WHERE kind='acquire' AND phase='prepared') i WHERE i.episode_id=episodes.episode_id AND episodes.phase='prepared'`,
			`DELETE FROM intents WHERE kind='acquire'`,
			`DELETE FROM repair_alternate_sources`,
			`DELETE FROM intents WHERE kind='repair'`,
			`DELETE FROM artwork_intents`,
			`DELETE FROM path_claims WHERE reason='sidecar' AND NOT EXISTS(SELECT 1 FROM artwork_evidence a WHERE a.podcast_id=path_claims.podcast_id AND a.claim_key=path_claims.claim_key)`,
			`DELETE FROM protected_promotions`,
			`DELETE FROM companion_file_intents`,
			`DELETE FROM companion_file_repairs`,
			`DELETE FROM companion_removals`,
			`DELETE FROM staging_holds`,
		} {
			if _, e := tx.ExecContext(ctx, q); e != nil {
				return fmt.Errorf("%s: %w", q, e)
			}
		}
		if e := settleRestoredDeletions(ctx, tx); e != nil {
			return e
		}
		now := time.Now().UnixMilli()
		status := func(state string) string {
			if state == "changed" {
				return "mismatch"
			}
			return "missing"
		}
		for _, owner := range []string{"episode", "prepared"} {
			if e := m.each(ctx, owner, func(id, state, _ string) error {
				if state == "moved" {
					_, e := tx.ExecContext(ctx, `DELETE FROM protected_originals WHERE episode_id=?`, id)
					return e
				}
				_, e := tx.ExecContext(ctx, `UPDATE episodes SET verification_status=?,checked_at=?,final_stamp=NULL WHERE episode_id=? AND phase='archived'`, status(state), now, id)
				return e // a deleted podcast has none any more
			}); e != nil {
				return e
			}
		}
		if e := m.each(ctx, "cover", func(id, state, _ string) error {
			_, e := tx.ExecContext(ctx, `UPDATE artwork_evidence SET verification_status=?,checked_at=? WHERE podcast_id=?`, status(state), now, id)
			return e
		}); e != nil {
			return e
		}
		return m.each(ctx, "extra", func(id, state, observed string) error {
			if state != "changed" {
				observed = ""
			}
			_, e := tx.ExecContext(ctx, `INSERT INTO companion_file_observations(asset_id,observed_sha256,status,checked_at) SELECT asset_id,nullif(?2,''),?3,?4 FROM companion_files WHERE asset_id=?1 ON CONFLICT(asset_id) DO UPDATE SET observed_sha256=excluded.observed_sha256,status=excluded.status,checked_at=excluded.checked_at`, id, observed, status(state), now)
			return e
		})
	})
}

// settleRestoredDeletions ends confirmed deletions that were under way. The
// podcast goes, as it was asked for. Files that are still there stay and are
// listed as unknown, because their old identities prove nothing any more.
func settleRestoredDeletions(ctx context.Context, tx *sql.Tx) error {
	for {
		p := deletionPlan{}
		e := tx.QueryRowContext(ctx, `SELECT d.podcast_id,p.folder_name,d.generation FROM deletion_intents d JOIN podcasts p ON p.podcast_id=d.podcast_id WHERE d.held_reason IS NOT 'restored-identity-unverified' ORDER BY d.podcast_id LIMIT 1`).Scan(&p.id, &p.folder, &p.generation)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		for _, q := range []string{
			`UPDATE deletion_intents SET held_reason=NULL WHERE podcast_id=? AND held_reason IS NOT NULL`,
			`UPDATE deletion_files SET phase='unlinking' WHERE podcast_id=? AND phase='pending'`,
			`UPDATE deletion_files SET phase='removed' WHERE podcast_id=? AND phase='unlinking'`,
			`UPDATE deletion_intents SET phase='catalogue' WHERE podcast_id=? AND phase='files'`,
			`DELETE FROM folder_aliases WHERE claim_key IN (SELECT claim_key FROM folder_claims WHERE podcast_id=?)`,
		} {
			if _, e = tx.ExecContext(ctx, q, p.id); e != nil {
				return e
			}
		}
		if e = forgetDeletedPodcast(ctx, tx, p, nil); e != nil {
			return e
		}
	}
}

// createRestoredFolders gives a podcast whose complete folder is gone an empty
// one, so that it can be used or deleted like any other.
func createRestoredFolders(ctx context.Context, r *archiveRoots) error {
	var folders []string
	if e := r.catalogue.read(ctx, func(q *sql.Conn) error {
		rows, e := q.QueryContext(ctx, `SELECT folder_name FROM podcasts`)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var v string
			if e = rows.Scan(&v); e != nil {
				return e
			}
			folders = append(folders, v)
		}
		return rows.Err()
	}); e != nil {
		return e
	}
	for _, v := range folders {
		if pathExistsAt(r.media, v) {
			continue
		}
		if e := unix.Mkdirat(int(r.media.Fd()), v, r.permissions.dirMode()); e != nil {
			return e
		}
		if e := unix.Fchmodat(int(r.media.Fd()), v, r.permissions.dirMode(), 0); e != nil {
			return e
		}
	}
	return r.media.Sync()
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

// RestoreCatalogueSnapshot restores to stopped archive roots: either to the
// original config root, whose binding, lock and settings are kept, or to a new
// config root that holds nothing but the snapshot itself. Files written after
// the snapshot stay as they are. Missing and changed ones are accepted only on
// request. Never replace a live database.
func RestoreCatalogueSnapshot(cfg Config, path string, acceptMissing bool) error {
	var options []snapshotRestoreOption
	if acceptMissing {
		options = append(options, acceptMissingMedia)
	}
	return restoreCatalogueSnapshot(context.Background(), cfg, path, true, nil, options...)
}

// errPlacedSnapshot reports a backup folder next to other files, but without an
// archive: a move that cannot start yet.
var errPlacedSnapshot = errors.New("backup folder is not alone in the config directory")

// placedSnapshot names the one snapshot directory an operator put into an
// otherwise empty config root to move an archive here.
func placedSnapshot(config *os.File) (string, error) {
	d, e := openArchiveDir(anchorDir(config))
	if e != nil {
		return "", e
	}
	defer d.Close()
	entries, e := d.ReadDir(16)
	if e != nil && e != io.EOF {
		return "", e
	}
	name, others := "", 0
	for _, v := range entries {
		// A new ext4 filesystem mounted as config has the first; the second
		// lies next to the snapshots and is easily copied along.
		if v.Name() == "lost+found" || v.Name() == snapshotOwnerFile {
			continue
		}
		if snapshotCandidateName(v.Name()) && name == "" {
			name = v.Name()
		} else {
			others++
		}
	}
	if name != "" && others != 0 && !pathExistsAt(config, catalogueName) && !pathExistsAt(config, settingsName) {
		return "", errPlacedSnapshot
	}
	if name == "" || others != 0 {
		return "", nil
	}
	return name, nil
}

type snapshotRestoreOption int

const acceptMissingMedia snapshotRestoreOption = 1

func restoreCatalogueSnapshot(ctx context.Context, cfg Config, path string, requireMount bool, fault acquisitionFault, options ...snapshotRestoreOption) error {
	r, e := openDistinctRoots(cfg.ConfigDir, cfg.MediaDir, requireMount)
	if e != nil {
		return e
	}
	defer r.Close()
	placed, e := placedSnapshot(r.config)
	if e != nil {
		return e
	}
	vacant, e := openArchiveDir(anchorDir(r.config))
	if e != nil {
		return e
	}
	fresh := placed != "" && path == filepath.Join(cfg.ConfigDir, placed) || emptyDir(vacant)
	vacant.Close()
	// Until the snapshot, the configuration and all media are accepted, a new
	// config root stays untouched, so that a refused move can be corrected and
	// repeated. The retained media lock excludes another writer meanwhile.
	if !fresh {
		if r.configLock, e = takeStableArchiveLock(r.config, false); e != nil {
			return e
		}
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
	var d *os.File
	if fresh && placed != "" {
		d, e = openChildDir(r.config, placed)
		if e == nil && !ownedPrivateDir(d) {
			d.Close()
			e = errUnsafePath
		}
	} else {
		d, e = externalRoot(path, r.config, r.media)
	}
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
	if fresh {
		if r.settings, e = openSettingsStore(ctx, d, r.id, true); e != nil {
			return e
		}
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
	if e = checkUpgradeCopies(ctx, r, source.version); e != nil {
		return e
	}
	slog.Info("comparing all archived files with the backup before restoring it; a large archive takes a while")
	inv, e := inventoryTree(ctx, r.media)
	if e != nil {
		return e
	}
	defer inv.close()
	media, e := compareSnapshotMedia(ctx, source, inv, r.permissions)
	if e != nil {
		return e
	}
	defer media.index.Close()
	slog.Info("compared the archived files with the backup", "written_since", media.newer, "missing", media.missing, "changed", media.changed)
	if media.missing+media.changed != 0 && !slices.Contains(options, acceptMissingMedia) {
		return errSnapshotMediaMissing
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
	if fresh {
		if r.configLock, e = takeStableArchiveLock(r.config, true); e != nil {
			return e
		}
	}
	if e = privateOutput(r.config, restoreMarker, func(w io.Writer) error { _, e := io.WriteString(w, r.id); return e }); e != nil {
		return e
	}
	if e = tripAcquisition(fault, "snapshot-restore-marked"); e != nil {
		return e
	}
	if fresh {
		e = r.settings.copyTo(r.config)
		if e = errors.Join(e, r.settings.Close()); e != nil {
			return e
		}
		r.settings = nil
		if _, e = readArchiveConfig(ctx, r, cfg); e != nil {
			return e
		}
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
	if e = settleRestoredWork(ctx, r, media); e != nil {
		return e
	}
	if e = sealRestoredCatalogue(ctx, r.catalogue, true); e != nil {
		return e
	}
	if e = tripAcquisition(fault, "snapshot-restore-sealed"); e != nil {
		return e
	}
	if e = upgradeLockedCatalogue(ctx, r); e != nil {
		return e
	}
	// Confirm that the retained tree did not change during recovery: the same
	// names, file identities, sizes and times as when every byte was checked.
	if e = snapshotMediaUnchanged(ctx, r, inv); e != nil {
		return e
	}
	if e = restampVerifiedMedia(ctx, r, inv); e != nil {
		return e
	}
	if len(media.leftovers) != 0 {
		if e = removeRestoredLeftovers(r, media); e != nil {
			return e
		}
	}
	if e = createRestoredFolders(ctx, r); e != nil {
		return e
	}
	if e = r.catalogue.fullIntegrity(ctx); e != nil {
		return e
	}
	if e = tripAcquisition(fault, "snapshot-restore-validated"); e != nil {
		return e
	}
	if e = verifyRestoreDestination(ctx, r, cfg, requireMount); e != nil {
		return e
	}
	if e = unix.Unlinkat(int(r.config.Fd()), restoreMarker, 0); e != nil {
		return e
	}
	return r.config.Sync()
}

func snapshotMediaUnchanged(ctx context.Context, r *archiveRoots, inv treeInventory) error {
	none, e := newScratchIndex(ctx, expectedMediaIndexDDL)
	if e != nil {
		return e
	}
	defer none.Close()
	final, e := inventoryTreeWithExpected(ctx, r.media, none)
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
	return inv.each(ctx, false, func(v inventoryEntry) error {
		w, ok, e := final.entry(ctx, v.Path)
		v.SHA256, w.SHA256 = "", ""
		if e != nil || !ok || v != w {
			return errSnapshotMediaMismatch
		}
		return nil
	})
}

// restampVerifiedMedia records the state of the copied files whose bytes were
// just compared with the catalogue. The first feed request after a move then
// does not read the whole archive again.
func restampVerifiedMedia(ctx context.Context, r *archiveRoots, inv treeInventory) error {
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, `UPDATE episodes SET final_stamp=NULL WHERE final_stamp IS NOT NULL`); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, `UPDATE companion_audio SET stamp=NULL WHERE stamp IS NOT NULL`); e != nil {
			return e
		}
		after := ""
		for {
			var id, folder, name string
			e := tx.QueryRowContext(ctx, `SELECT e.episode_id,p.folder_name,n.exact_name FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id JOIN path_claims n ON n.podcast_id=e.podcast_id AND n.episode_id=e.episode_id AND n.reason='owned' WHERE e.episode_id>? AND e.phase='archived' AND e.verification_status NOT IN ('missing','mismatch') AND NOT EXISTS(SELECT 1 FROM protected_originals o WHERE o.episode_id=e.episode_id) ORDER BY e.episode_id LIMIT 1`, after).Scan(&id, &folder, &name)
			if errors.Is(e, sql.ErrNoRows) {
				return nil
			}
			if e != nil {
				return e
			}
			after = id
			checked, ok, e := inv.entry(ctx, folder+"/"+name)
			if e != nil || !ok {
				return errSnapshotMediaMismatch
			}
			if checked.Links != 1 {
				continue // its second name goes later, so it is checked again
			}
			dir, e := r.openMediaDirectory(folder)
			if e != nil {
				return e
			}
			var st unix.Stat_t
			e = unix.Fstatat(int(dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW)
			dir.Close()
			current := inventoryStat(checked.Path, "file", st)
			current.SHA256 = checked.SHA256
			if e != nil || current != checked {
				return errSnapshotMediaMismatch
			}
			if _, e = tx.ExecContext(ctx, `UPDATE episodes SET final_stamp=nullif(?,'') WHERE episode_id=?`, fileStamp(st), id); e != nil {
				return e
			}
		}
	})
}
