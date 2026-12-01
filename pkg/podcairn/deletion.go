package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// The operator confirms removal of the exact subscription generation and
// owned episode count. Direct deletion also commits retirement atomically.
// No filesystem mutation is allowed until the exact directory, claim,
// expected digest and inode plan is committed. A restart
// may continue that plan, never infer authority from an absent pathname.
const deletionPassFiles = 100
const deletionPassBytes int64 = 4 << 30

type deletionFile struct {
	key, name, episode, hash, phase string
	size                            int64
	identity                        intentIdentity
	protected                       bool
}
type deletionPlan struct {
	id, folder, phase, held   string
	generation                uint64
	retire                    bool
	identity, privateIdentity intentIdentity
	private                   bool
	files                     []deletionFile
}

func directoryIdentity(d *os.File) (intentIdentity, error) {
	var st unix.Stat_t
	mount, e := mountIdentity(d)
	if e != nil || unix.Fstat(int(d.Fd()), &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Uid != uint32(os.Geteuid()) {
		return intentIdentity{}, errUnsafePath
	}
	return intentIdentity{strconv.FormatUint(mount, 10), strconv.FormatUint(uint64(st.Dev), 10), strconv.FormatUint(uint64(st.Ino), 10)}, nil
}

// A single approval covers both disjoint owned namespaces, each with its
// own recorded parent identity. Never interpret a protected claim as public.
func deletionRoot(r *archiveRoots, p deletionPlan) *os.File {
	if p.private {
		return r.private
	}
	return r.media
}
func deletionScopes(p deletionPlan) []deletionPlan {
	public, private := p, p
	public.files = nil
	private.files = nil
	private.folder = protectedFolder(p.id)
	private.identity = p.privateIdentity
	private.private = true
	for _, f := range p.files {
		if f.protected {
			private.files = append(private.files, f)
		} else {
			public.files = append(public.files, f)
		}
	}
	if p.privateIdentity.inode != "" {
		return []deletionPlan{public, private}
	}
	return []deletionPlan{public}
}
func deletionProtection(ctx context.Context, q catalogueQuery, p *deletionPlan, version int) error {
	if version < 4 {
		return nil
	}
	rows, e := q.QueryContext(ctx, `SELECT pr.episode_id FROM protected_originals pr JOIN episodes e ON e.episode_id=pr.episode_id WHERE e.podcast_id=?`, p.id)
	if e != nil {
		return e
	}
	defer rows.Close()
	ids := map[string]bool{}
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			return e
		}
		ids[id] = true
	}
	if e = rows.Err(); e != nil {
		return e
	}
	for i := range p.files {
		p.files[i].protected = ids[p.files[i].episode]
	}
	if version >= 8 {
		rows.Close()
		rs, e := q.QueryContext(ctx, `SELECT 'companion-'||a.asset_id||'.asset' FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id WHERE a.podcast_id=?`, p.id)
		if e != nil {
			return e
		}
		defer rs.Close()
		names := map[string]bool{}
		for rs.Next() {
			var name string
			if e = rs.Scan(&name); e != nil {
				return e
			}
			names[name] = true
		}
		if e = rs.Err(); e != nil {
			return e
		}
		for i := range p.files {
			if p.files[i].episode == "" && names[p.files[i].name] {
				p.files[i].protected = true
			}
		}
	}
	return nil
}
func deletionDirectory(ctx context.Context, r *archiveRoots, p deletionPlan) (*os.File, error) {
	if e := checkFolderName(ctx, deletionRoot(r, p), p.folder); e != nil {
		return nil, e
	}
	d, e := verificationOpen(deletionRoot(r, p), p.folder, unix.O_DIRECTORY)
	if e != nil {
		return nil, e
	}
	if p.private && !ownedPrivateDir(d) {
		d.Close()
		return nil, errUnsafePath
	}
	id, e := directoryIdentity(d)
	root, e2 := mountIdentity(deletionRoot(r, p))
	if e != nil || e2 != nil || id.mount != strconv.FormatUint(root, 10) || p.identity.inode != "" && id != p.identity {
		d.Close()
		return nil, errUnsafePath
	}
	return d, nil
}
func checkDeletionInventory(ctx context.Context, d *os.File, p deletionPlan) error {
	entries, e := d.ReadDir(maxDirectoryEntries + 1)
	if e != nil && e != io.EOF || len(entries) > maxDirectoryEntries {
		return errBudget
	}
	expected := make(map[string]string, len(p.files))
	for _, f := range p.files {
		if !safeComponent(f.name) {
			return errUnsafePath
		}
		expected[f.name] = f.phase
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		phase, ok := expected[entry.Name()]
		if !ok || phase == "removed" || !entry.Type().IsRegular() {
			return errOccupied
		}
		delete(expected, entry.Name())
	}
	for _, phase := range expected {
		if phase == "pending" {
			return errAcquisitionHeld
		}
	}
	return nil
}
func loadDeletionPlan(ctx context.Context, c *catalogue, id string) (deletionPlan, error) {
	var p deletionPlan
	p.id = id
	if c.version < 3 {
		return p, errSettings
	}
	e := c.read(ctx, func(q *sql.Conn) error {
		if e := q.QueryRowContext(ctx, `SELECT p.folder_name,d.generation,d.folder_mount,d.folder_device,d.folder_inode,d.phase,coalesce(d.held_reason,'') FROM deletion_intents d JOIN podcasts p ON p.podcast_id=d.podcast_id WHERE d.podcast_id=?`, id).Scan(&p.folder, &p.generation, &p.identity.mount, &p.identity.device, &p.identity.inode, &p.phase, &p.held); e != nil {
			return e
		}
		rows, e := q.QueryContext(ctx, `SELECT claim_key,exact_name,coalesce(episode_id,''),sha256,size,file_mount,file_device,file_inode,phase FROM deletion_files WHERE podcast_id=? ORDER BY claim_key LIMIT ?`, id, maxDirectoryEntries+1)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var f deletionFile
			if e = rows.Scan(&f.key, &f.name, &f.episode, &f.hash, &f.size, &f.identity.mount, &f.identity.device, &f.identity.inode, &f.phase); e != nil {
				return e
			}
			p.files = append(p.files, f)
			if len(p.files) > maxDirectoryEntries {
				return errBudget
			}
		}
		if e = rows.Err(); e != nil {
			return e
		}
		rows.Close()
		if e = deletionProtection(ctx, q, &p, c.version); e != nil {
			return e
		}
		if c.version >= 4 {
			e = q.QueryRowContext(ctx, `SELECT folder_mount,folder_device,folder_inode FROM protected_deletion_dirs WHERE podcast_id=?`, id).Scan(&p.privateIdentity.mount, &p.privateIdentity.device, &p.privateIdentity.inode)
			if e != nil && !errors.Is(e, sql.ErrNoRows) {
				return e
			}
		}
		return nil
	})
	return p, e
}

// Caller holds the podcast lock. The entire namespace and every claim are
// checked before recording approval; actual bytes are checked immediately
// before each unlink. An unexpected name or unverifiable path stops the plan.
func planDeletion(ctx context.Context, r *archiveRoots, id string, generation uint64, expectedOwned int, retire bool, companionCount ...int) (deletionPlan, error) {
	p := deletionPlan{id: id, generation: generation, phase: "files", retire: retire}
	if r.catalogue.version < 3 || expectedOwned < 0 || expectedOwned > maxDirectoryEntries || retire && generation >= math.MaxInt64 {
		return p, errSettings
	}
	e := r.catalogue.read(ctx, func(q *sql.Conn) error {
		var eligible bool
		var owned int
		e := q.QueryRowContext(ctx, `SELECT p.folder_name,(SELECT count(*) FROM episodes e WHERE e.podcast_id=p.podcast_id AND e.phase='archived'),(p.generation=? AND ((?=0 AND p.paused=1 AND json_extract(p.filters,'$.retired')=1) OR (?=1 AND coalesce(json_extract(p.filters,'$.retired'),0)=0)) AND p.held_reason IS NULL AND f.reason='owned' AND f.exact_name=p.folder_name AND NOT EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=p.podcast_id) AND NOT EXISTS(SELECT 1 FROM folder_aliases a WHERE a.claim_key=f.claim_key) AND NOT EXISTS(SELECT 1 FROM path_aliases a WHERE a.podcast_id=p.podcast_id) AND NOT EXISTS(SELECT 1 FROM intents i JOIN episodes e ON e.episode_id=i.episode_id WHERE e.podcast_id=p.podcast_id) AND ((SELECT user_version FROM pragma_user_version)>=4 OR NOT EXISTS(SELECT 1 FROM staging_holds))) FROM podcasts p JOIN folder_claims f ON f.podcast_id=p.podcast_id WHERE p.podcast_id=?`, generation, retire, retire, id).Scan(&p.folder, &owned, &eligible)
		if e != nil {
			return e
		}
		if r.catalogue.version >= 4 {
			var pending bool
			if e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artwork_intents WHERE podcast_id=?1) OR EXISTS(SELECT 1 FROM protected_promotions i JOIN episodes e ON e.episode_id=i.episode_id WHERE e.podcast_id=?1)`, id).Scan(&pending); e != nil {
				return e
			}
			eligible = eligible && !pending
		}
		if r.catalogue.version >= 8 {
			var pending bool
			var count int
			if e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM companion_file_intents WHERE podcast_id=?1),(SELECT count(*) FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id WHERE a.podcast_id=?1)`, id).Scan(&pending, &count); e != nil {
				return e
			}
			expected := 0
			if len(companionCount) == 1 {
				expected = companionCount[0]
			}
			eligible = eligible && !pending && count == expected
		}
		if r.catalogue.version >= 9 {
			var pending bool
			if e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM companion_file_repairs WHERE podcast_id=?)`, id).Scan(&pending); e != nil {
				return e
			}
			eligible = eligible && !pending
		}
		if !eligible || owned != expectedOwned {
			return errSettings
		}
		rows, e := q.QueryContext(ctx, `SELECT pc.claim_key,pc.exact_name,coalesce(pc.episode_id,''),pc.reason,coalesce(e.phase,''),coalesce(e.final_sha256,a.sha256,''),coalesce(e.final_size,a.size,-1) FROM path_claims pc LEFT JOIN episodes e ON e.episode_id=pc.episode_id LEFT JOIN artwork_evidence a ON a.podcast_id=pc.podcast_id AND a.claim_key=pc.claim_key WHERE pc.podcast_id=? ORDER BY pc.claim_key LIMIT ?`, id, maxDirectoryEntries+1)
		if e != nil {
			return e
		}
		defer rows.Close()
		count := 0
		for rows.Next() {
			var f deletionFile
			var reason, phase string
			if e = rows.Scan(&f.key, &f.name, &f.episode, &reason, &phase, &f.hash, &f.size); e != nil {
				return e
			}
			if !safeComponent(f.name) || f.key != foldName(f.name) || len(f.hash) != 64 || f.size <= 0 || f.size > maxEpisodeBytes {
				return errAcquisitionHeld
			}
			switch reason {
			case "owned":
				if f.episode == "" || phase != "archived" {
					return errAcquisitionHeld
				}
				count++
			case "sidecar":
				if f.episode != "" || f.name != coverFilename || f.size > maxCoverBytes {
					return errAcquisitionHeld
				}
			default:
				return errAcquisitionHeld
			}
			f.phase = "pending"
			p.files = append(p.files, f)
			if len(p.files) > maxDirectoryEntries {
				return errBudget
			}
		}
		if e = rows.Err(); e != nil {
			return e
		}
		if count != owned {
			return errAcquisitionHeld
		}
		rows.Close()
		if r.catalogue.version >= 8 {
			rs, e := q.QueryContext(ctx, `SELECT a.asset_id,a.sha256,f.size FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id WHERE a.podcast_id=? ORDER BY a.asset_id LIMIT ?`, id, maxDirectoryEntries+1)
			if e != nil {
				return e
			}
			defer rs.Close()
			for rs.Next() {
				var f deletionFile
				var asset string
				if e = rs.Scan(&asset, &f.hash, &f.size); e != nil {
					return e
				}
				f.name = companionFilename(asset)
				f.key = foldName(f.name)
				f.phase = "pending"
				f.protected = true
				p.files = append(p.files, f)
				if len(p.files) > maxDirectoryEntries {
					return errBudget
				}
			}
			if e = rs.Err(); e != nil {
				return e
			}
			rs.Close()
		}
		return deletionProtection(ctx, q, &p, r.catalogue.version)
	})
	if e != nil {
		return p, e
	}
	if r.catalogue.version >= 4 {
		required := false
		for _, f := range p.files {
			required = required || f.protected
		}
		if required || r.catalogue.version >= 8 {
			d, e := protectedDirectory(ctx, r, p.id, false)
			if e != nil {
				if required || !errors.Is(e, unix.ENOENT) {
					return p, e
				}
			} else {
				p.privateIdentity, e = directoryIdentity(d)
				d.Close()
				if e != nil {
					return p, e
				}
			}
		}
	}
	// Validate both entire directories before committing any unlink authority.
	for _, scope := range deletionScopes(p) {
		d, e := deletionDirectory(ctx, r, scope)
		if e != nil {
			return p, e
		}
		defer d.Close()
		if !scope.private {
			p.identity, e = directoryIdentity(d)
			if e != nil {
				return p, e
			}
		}
		if e = checkDeletionInventory(ctx, d, scope); e != nil {
			return p, e
		}
		for i := range p.files {
			f := &p.files[i]
			if f.protected != scope.private {
				continue
			}
			if ctx.Err() != nil {
				return p, ctx.Err()
			}
			v, e := inspectIntentFile(d, f.name)
			if e != nil || v == nil || v.links != 1 || v.size != f.size || v.mode != 0640 {
				v.close()
				return p, errAcquisitionHeld
			}
			f.identity = v.id
			v.close()
		}
	}
	return p, nil
}
func commitDeletionPlan(ctx context.Context, c *catalogue, p deletionPlan) error {
	return c.write(ctx, func(tx *sql.Tx) error {
		// For a directly confirmed active subscription, retire and invalidate
		// admission in the same transaction as the durable deletion journal.
		// A rejected plan never changes subscription state.
		if p.retire {
			if _, e := tx.ExecContext(ctx, `DELETE FROM accepted_items WHERE podcast_id=?`, p.id); e != nil {
				return e
			}
			if e := exactlyOne(tx.ExecContext(ctx, `UPDATE podcasts SET paused=1,filters=json_set(filters,'$.retired',json('true')),generation=generation+1,accepted_source_generation=NULL,accepted_generation=NULL,snapshot_sha256=NULL,validator_requested=NULL,validator_effective=NULL,validator_representation=NULL,validator_auth_generation=NULL,etag=NULL,last_modified=NULL,held_reason='deletion-in-progress' WHERE podcast_id=? AND generation=? AND coalesce(json_extract(filters,'$.retired'),0)=0 AND held_reason IS NULL`, p.id, p.generation)); e != nil {
				return e
			}
			p.generation++
		} else if e := exactlyOne(tx.ExecContext(ctx, `UPDATE podcasts SET held_reason='deletion-in-progress' WHERE podcast_id=? AND generation=? AND paused=1 AND json_extract(filters,'$.retired')=1 AND held_reason IS NULL`, p.id, p.generation)); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO deletion_intents(podcast_id,generation,folder_mount,folder_device,folder_inode,phase,approved_at) VALUES(?,?,?,?,?,'files',?)`, p.id, p.generation, p.identity.mount, p.identity.device, p.identity.inode, time.Now().UTC().Format(time.RFC3339Nano)); e != nil {
			return e
		}
		if p.privateIdentity.inode != "" {
			if _, e := tx.ExecContext(ctx, `INSERT INTO protected_deletion_dirs VALUES(?,?,?,?)`, p.id, p.privateIdentity.mount, p.privateIdentity.device, p.privateIdentity.inode); e != nil {
				return e
			}
		}
		for _, f := range p.files {
			if _, e := tx.ExecContext(ctx, `INSERT INTO deletion_files(podcast_id,claim_key,exact_name,episode_id,sha256,size,file_mount,file_device,file_inode,phase) VALUES(?,?,?,?,?,?,?,?,?,'pending')`, p.id, f.key, f.name, dbText(f.episode), f.hash, f.size, f.identity.mount, f.identity.device, f.identity.inode); e != nil {
				return e
			}
		}
		return nil
	})
}
func holdDeletion(ctx context.Context, c *catalogue, id string, err error) error {
	if ctx.Err() != nil || errors.Is(err, errCatalogueUncertain) || errors.Is(err, errWriterBusy) || errors.Is(err, errBudget) {
		return err
	}
	e := c.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE deletion_intents SET held_reason='identity-or-namespace-unverified' WHERE podcast_id=? AND held_reason IS NULL`, id))
	})
	if e != nil {
		return e
	}
	return errAcquisitionHeld
}
func deletionPhase(ctx context.Context, c *catalogue, p deletionPlan, f deletionFile, from, to string) error {
	return c.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE deletion_files SET phase=? WHERE podcast_id=? AND claim_key=? AND phase=? AND EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=? AND d.phase='files' AND d.held_reason IS NULL)`, to, p.id, f.key, from, p.id))
	})
}
func unlinkDeletionFile(ctx context.Context, r *archiveRoots, d *os.File, p deletionPlan, f deletionFile, fault acquisitionFault) error {
	v, e := inspectIntentFile(d, f.name)
	if e != nil {
		return e
	}
	if v == nil {
		if f.phase != "unlinking" {
			return errAcquisitionHeld
		}
		if d.Sync() != nil {
			return errAcquisitionHeld
		}
		return deletionPhase(ctx, r.catalogue, p, f, "unlinking", "removed")
	}
	defer v.close()
	if !v.matches(f.identity) || v.links != 1 || v.size != f.size || v.mode != 0640 {
		return errAcquisitionHeld
	}
	var before, after unix.Stat_t
	if unix.Fstat(int(v.file.Fd()), &before) != nil {
		return errAcquisitionHeld
	}
	digest, e := digestIntentFile(ctx, v)
	if e != nil {
		return e
	}
	if digest != f.hash {
		return errAcquisitionHeld
	}
	if f.phase == "pending" {
		if e = deletionPhase(ctx, r.catalogue, p, f, "pending", "unlinking"); e != nil {
			return e
		}
	}
	if e = tripAcquisition(fault, "deletion-unlinking"); e != nil {
		return e
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// Reopen from the anchored media root and check the pathname still names
	// the same validated folder and exact verified inode. No recursive unlink.
	current, e := deletionDirectory(ctx, r, p)
	if e != nil {
		return e
	}
	defer current.Close()
	now, e := inspectIntentFile(current, f.name)
	if e != nil || !now.matches(f.identity) || now.links != 1 || unix.Fstat(int(now.file.Fd()), &after) != nil || !statStable(before, after) {
		now.close()
		return errAcquisitionHeld
	}
	now.close()
	if e = unix.Unlinkat(int(current.Fd()), f.name, 0); e != nil {
		return e
	}
	if e = tripAcquisition(fault, "deletion-unlinked"); e != nil {
		return e
	}
	if current.Sync() != nil {
		return errAcquisitionHeld
	}
	if e = tripAcquisition(fault, "deletion-dir-synced"); e != nil {
		return e
	}
	return deletionPhase(ctx, r.catalogue, p, f, "unlinking", "removed")
}

// The catalogue phase durably authorizes removal of the verified empty
// directory. Only in this phase may recovery accept its definite absence.
// Keep the claim until the parent directory has been synchronized.
func finalizeDeletion(ctx context.Context, r *archiveRoots, p deletionPlan, fault acquisitionFault) error {
	if p.phase == "files" {
		for _, scope := range deletionScopes(p) {
			d, e := deletionDirectory(ctx, r, scope)
			if e != nil {
				return e
			}
			if !emptyDir(d) {
				d.Close()
				return errOccupied
			}
			e = d.Sync()
			d.Close()
			if e != nil {
				return errAcquisitionHeld
			}
		}
		var e error
		if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return exactlyOne(tx.ExecContext(ctx, `UPDATE deletion_intents SET phase='catalogue' WHERE podcast_id=? AND phase='files' AND held_reason IS NULL AND NOT EXISTS(SELECT 1 FROM deletion_files WHERE podcast_id=? AND phase!='removed')`, p.id, p.id))
		}); e != nil {
			return e
		}
		p.phase = "catalogue"
		if e = tripAcquisition(fault, "deletion-folder-ready"); e != nil {
			return e
		}
	}
	if p.phase != "catalogue" || ctx.Err() != nil {
		return errAcquisitionHeld
	}
	// On restart, the original mount/device must still be known even if
	// rmdir already succeeded. An alias or replacement is never removed.
	for _, scope := range deletionScopes(p) {
		if e := removeDeletionDirectory(ctx, r, scope, fault); e != nil {
			return e
		}
	}
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if r.catalogue.version >= 8 {
			if _, e := tx.ExecContext(ctx, `DELETE FROM companion_files WHERE asset_id IN(SELECT asset_id FROM companion_assets WHERE podcast_id=?)`, p.id); e != nil {
				return e
			}
		}
		for _, q := range []string{
			`DELETE FROM repair_history WHERE episode_id IN (SELECT episode_id FROM episodes WHERE podcast_id=?)`,
			`DELETE FROM artwork_evidence WHERE podcast_id=?`, `DELETE FROM path_claims WHERE podcast_id=?`,
			`DELETE FROM accepted_items WHERE podcast_id=?`, `DELETE FROM observations WHERE podcast_id=?`,
			`DELETE FROM private_locators WHERE podcast_id=?`, `DELETE FROM episodes WHERE podcast_id=?`,
			`DELETE FROM deletion_files WHERE podcast_id=?`,
		} {
			if _, e := tx.ExecContext(ctx, q, p.id); e != nil {
				return e
			}
		}
		// The approved directory is absent and its parent synchronized.
		if e := exactlyOne(tx.ExecContext(ctx, `DELETE FROM folder_claims WHERE podcast_id=? AND reason='owned' AND exact_name=? AND NOT EXISTS(SELECT 1 FROM folder_aliases a WHERE a.claim_key=folder_claims.claim_key) AND EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=folder_claims.podcast_id AND d.phase='catalogue' AND d.held_reason IS NULL)`, p.id, p.folder)); e != nil {
			return e
		}
		if e := exactlyOne(tx.ExecContext(ctx, `DELETE FROM deletion_intents WHERE podcast_id=? AND phase='catalogue'`, p.id)); e != nil {
			return e
		}
		if r.catalogue.version >= 4 {
			if e := deleteRSSScope(ctx, tx, p.id); e != nil {
				return e
			}
		}
		return exactlyOne(tx.ExecContext(ctx, `DELETE FROM podcasts WHERE podcast_id=? AND generation=? AND held_reason='deletion-in-progress'`, p.id, p.generation))
	})
}

func removeDeletionDirectory(ctx context.Context, r *archiveRoots, p deletionPlan, fault acquisitionFault) error {
	root, e := directoryIdentity(deletionRoot(r, p))
	if e != nil || root.mount != p.identity.mount || root.device != p.identity.device {
		return errUnsafePath
	}
	present, e := folderNamePresent(ctx, deletionRoot(r, p), p.folder)
	if e != nil {
		return e
	}
	if present {
		d, e := deletionDirectory(ctx, r, p)
		if e != nil {
			return e
		}
		defer d.Close()
		if !emptyDir(d) {
			return errOccupied
		}
		if d.Sync() != nil {
			return errAcquisitionHeld
		}
		if e = ctx.Err(); e != nil {
			return e
		}
		// Recheck the name against the open verified inode immediately before
		// rmdir. AT_REMOVEDIR cannot remove files or nonempty directories.
		var st unix.Stat_t
		if e = unix.Fstatat(int(deletionRoot(r, p).Fd()), p.folder, &st, unix.AT_SYMLINK_NOFOLLOW); e != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR || strconv.FormatUint(uint64(st.Dev), 10) != p.identity.device || strconv.FormatUint(uint64(st.Ino), 10) != p.identity.inode {
			return errUnsafePath
		}
		if e = unix.Unlinkat(int(deletionRoot(r, p).Fd()), p.folder, unix.AT_REMOVEDIR); e != nil {
			return e
		}
		if e = tripAcquisition(fault, "deletion-folder-removed"); e != nil {
			return e
		}
	}
	if deletionRoot(r, p).Sync() != nil {
		return errAcquisitionHeld
	}
	if e = tripAcquisition(fault, "deletion-root-synced"); e != nil {
		return e
	}
	// A directory scan checks portable aliases; an exact no-follow lookup
	// distinguishes definite absence from other failures.
	present, e = folderNamePresent(ctx, deletionRoot(r, p), p.folder)
	if e != nil {
		return e
	}
	var st unix.Stat_t
	if present || !errors.Is(unix.Fstatat(int(deletionRoot(r, p).Fd()), p.folder, &st, unix.AT_SYMLINK_NOFOLLOW), unix.ENOENT) {
		return errOccupied
	}
	return nil
}

// A held plan is not a new approval. Revalidate the original root, folder,
// complete namespace and every remaining inode before lifting only the
// operational hold. Every individual unlink still requires its original
// digest and phase proof immediately before the syscall.
func revalidateDeletion(ctx context.Context, r *archiveRoots, p deletionPlan) error {
	if r.catalogue.version < 4 || p.held != "identity-or-namespace-unverified" {
		return errAcquisitionHeld
	}
	if e := proveDeletionTopology(ctx, r, p, false); e != nil {
		return e
	}
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, `DELETE FROM folder_aliases WHERE claim_key IN (SELECT claim_key FROM folder_claims WHERE podcast_id=? AND reason='owned' AND exact_name=?)`, p.id, p.folder); e != nil {
			return e
		}
		return exactlyOne(tx.ExecContext(ctx, `UPDATE deletion_intents SET held_reason=NULL WHERE podcast_id=? AND generation=? AND phase=? AND held_reason='identity-or-namespace-unverified'`, p.id, p.generation, p.phase))
	})
}

// Read-only proof, also usable on the released schema before migration.
func proveDeletionTopology(ctx context.Context, r *archiveRoots, p deletionPlan, allDigests bool) error {
	for _, scope := range deletionScopes(p) {
		if e := proveDeletionScope(ctx, r, scope, allDigests); e != nil {
			return e
		}
	}
	return nil
}
func proveDeletionScope(ctx context.Context, r *archiveRoots, p deletionPlan, allDigests bool) error {
	root, e := directoryIdentity(deletionRoot(r, p))
	if e != nil || root.mount != p.identity.mount || root.device != p.identity.device {
		return errUnsafePath
	}
	present, e := folderNamePresent(ctx, deletionRoot(r, p), p.folder)
	if e != nil {
		return e
	}
	if !present {
		var st unix.Stat_t
		if p.phase != "catalogue" || !errors.Is(unix.Fstatat(int(deletionRoot(r, p).Fd()), p.folder, &st, unix.AT_SYMLINK_NOFOLLOW), unix.ENOENT) {
			return errAcquisitionHeld
		}
	} else {
		d, e := deletionDirectory(ctx, r, p)
		if e != nil {
			return e
		}
		defer d.Close()
		var before, after unix.Stat_t
		if unix.Fstat(int(d.Fd()), &before) != nil {
			return errInspectionUncertain
		}
		if e = checkDeletionInventory(ctx, d, p); e != nil {
			return e
		}
		checkedDigest := false
		for _, f := range p.files {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			v, e := inspectIntentFile(d, f.name)
			if e != nil {
				v.close()
				return e
			}
			valid := v == nil && f.phase != "pending" || v != nil && f.phase != "removed" && v.matches(f.identity) && v.links == 1 && v.size == f.size && v.mode == 0640
			if valid && v != nil && (allDigests || !checkedDigest) {
				hash, he := digestIntentFile(ctx, v)
				valid = he == nil && hash == f.hash
				checkedDigest = true
			}
			v.close()
			if !valid {
				return errAcquisitionHeld
			}
		}
		if unix.Fstat(int(d.Fd()), &after) != nil || !statStable(before, after) {
			return errInspectionUncertain
		}
		current, e := deletionDirectory(ctx, r, p)
		if e != nil {
			return e
		}
		defer current.Close()
		if unix.Fstat(int(current.Fd()), &after) != nil || !statStable(before, after) {
			return errInspectionUncertain
		}
	}
	return nil
}

// Process a bounded amount of previously approved work, on the serialized
// coordinator. Unknown/changed files cause a durable hold, not another unlink.
func processDeletion(ctx context.Context, r *archiveRoots, id string, fault acquisitionFault) (bool, error) {
	unlock, ok := tryLockPodcast(id)
	if !ok {
		return false, errWriterBusy
	}
	defer unlock()
	p, e := loadDeletionPlan(ctx, r.catalogue, id)
	if e != nil {
		return false, e
	}
	if p.phase != "files" && p.phase != "catalogue" {
		return false, errAcquisitionHeld
	}
	if p.held != "" {
		if e = revalidateDeletion(ctx, r, p); e != nil {
			return false, e
		}
		p.held = ""
	}
	if p.phase == "catalogue" {
		if e = finalizeDeletion(ctx, r, p, fault); e != nil {
			if fault != nil {
				return false, e
			}
			return false, holdDeletion(ctx, r.catalogue, id, e)
		}
		return true, nil
	}
	n := 0
	var bytes int64
	scopes := deletionScopes(p)
	// Validate both owned namespaces before making progress in either.
	for _, scope := range scopes {
		d, err := deletionDirectory(ctx, r, scope)
		if err != nil {
			return false, holdDeletion(ctx, r.catalogue, id, err)
		}
		err = checkDeletionInventory(ctx, d, scope)
		d.Close()
		if err != nil {
			return false, holdDeletion(ctx, r.catalogue, id, err)
		}
	}
	for _, scope := range scopes {
		d, e := deletionDirectory(ctx, r, scope)
		if e != nil {
			return false, holdDeletion(ctx, r.catalogue, id, e)
		}
		defer d.Close()
		if e = checkDeletionInventory(ctx, d, scope); e != nil {
			return false, holdDeletion(ctx, r.catalogue, id, e)
		}
		for _, f := range scope.files {
			if f.phase == "removed" {
				continue
			}
			if n >= deletionPassFiles || bytes+f.size > deletionPassBytes {
				return false, nil
			}
			if e = unlinkDeletionFile(ctx, r, d, scope, f, fault); e != nil {
				if fault != nil {
					return false, e
				}
				return false, holdDeletion(ctx, r.catalogue, id, e)
			}
			n++
			bytes += f.size
		}
	}
	if e = finalizeDeletion(ctx, r, p, fault); e != nil {
		if fault != nil {
			return false, e
		}
		return false, holdDeletion(ctx, r.catalogue, id, e)
	}
	return true, nil
}
func beginDeletion(ctx context.Context, r *archiveRoots, id string, generation uint64, owned int) error {
	return beginConfirmedDeletion(ctx, r, id, generation, owned, false)
}
func beginConfirmedDeletion(ctx context.Context, r *archiveRoots, id string, generation uint64, owned int, retire bool, companionCount ...int) error {
	unlock, ok := tryLockPodcast(id)
	if !ok {
		return errWriterBusy
	}
	defer unlock()
	p, e := planDeletion(ctx, r, id, generation, owned, retire, companionCount...)
	if e != nil {
		return e
	}
	return commitDeletionPlan(ctx, r.catalogue, p)
}
func nextDeletion(ctx context.Context, c *catalogue) (string, error) {
	if c.version < 3 {
		return "", sql.ErrNoRows
	}
	var id string
	e := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT podcast_id FROM deletion_intents WHERE held_reason IS NULL ORDER BY approved_at,podcast_id LIMIT 1`).Scan(&id)
	})
	return id, e
}
func (s *legacyScheduler) deletionPass() {
	if s.app.Roots == nil || s.app.Roots.catalogue.recoveryRequired() {
		return
	}
	id, e := nextDeletion(s.ctx, s.app.Roots.catalogue)
	if e != nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Minute)
	defer cancel()
	done, e := processDeletion(ctx, s.app.Roots, id, nil)
	if e != nil {
		slog.Warn("deletion incomplete", "reason", failureReason(e), "podcast", publicID(id))
		return
	}
	if done {
		s.app.Heartbeat.Forget(id)
		slog.Info("confirmed subscription deletion completed", "podcast", publicID(id))
	}
}

// Reinspect at most one held approval per ordinary poll, round-robin. The
// fast continuation tick still handles only unheld work, so a persistent
// contradiction cannot starve other approved deletions or spin the writer.
func (s *legacyScheduler) retryHeldDeletion(ctx context.Context) {
	r := s.app.Roots
	if r.catalogue.version < 4 || r.catalogue.recoveryRequired() {
		return
	}
	var id string
	e := r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT podcast_id FROM deletion_intents WHERE held_reason='identity-or-namespace-unverified' ORDER BY podcast_id<=?,podcast_id LIMIT 1`, s.deletionRecoveryCursor).Scan(&id)
	})
	if e != nil {
		return
	}
	s.deletionRecoveryCursor = id
	done, e := processDeletion(ctx, r, id, nil)
	if e != nil {
		slog.Warn("deletion recheck incomplete", "reason", failureReason(e), "podcast", publicID(id))
	} else if done {
		s.app.Heartbeat.Forget(id)
	}
}

// A compact durable status; do not expose private filenames or raw errors.
func deletionStatus(ctx context.Context, c *catalogue, id string) string {
	if c.version < 3 {
		return ""
	}
	var held bool
	var total, removed int
	e := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT d.held_reason IS NOT NULL,(SELECT count(*) FROM deletion_files f WHERE f.podcast_id=d.podcast_id),(SELECT count(*) FROM deletion_files f WHERE f.podcast_id=d.podcast_id AND f.phase='removed') FROM deletion_intents d WHERE d.podcast_id=?`, id).Scan(&held, &total, &removed)
	})
	if e != nil {
		return "Deletion status unavailable"
	}
	if held {
		return fmt.Sprintf("Deletion held — %d of %d files removed; preserve remaining files and journal", removed, total)
	}
	return fmt.Sprintf("Deletion in progress — %d of %d files removed", removed, total)
}

// Read durable progress after the first bounded pass. Only a known approved
// deletion job may call this; missing catalogue row after that approval means
// finalization succeeded, while missing journal with a remaining row is unknown.
func deletionJobState(ctx context.Context, c *catalogue, id string) (string, error) {
	var journal, held bool
	var total, removed int
	e := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT d.podcast_id IS NOT NULL,d.held_reason IS NOT NULL,(SELECT count(*) FROM deletion_files WHERE podcast_id=p.podcast_id),(SELECT count(*) FROM deletion_files WHERE podcast_id=p.podcast_id AND phase='removed') FROM podcasts p LEFT JOIN deletion_intents d ON d.podcast_id=p.podcast_id WHERE p.podcast_id=?`, id).Scan(&journal, &held, &total, &removed)
	})
	if errors.Is(e, sql.ErrNoRows) {
		return "complete", nil
	}
	if e != nil {
		return "Deletion status unavailable", e
	}
	if !journal {
		return "Deletion status unknown — no active journal; inspect archive state", nil
	}
	if held {
		return fmt.Sprintf("Deletion held — %d of %d files removed; preserve remaining files and journal", removed, total), nil
	}
	return fmt.Sprintf("Deletion in progress — %d of %d files removed", removed, total), nil
}

func deletionRefusal(err error) string {
	switch {
	case errors.Is(err, errSettings):
		return "Deletion not confirmed: subscription generation, ownership count or eligibility changed; review current archive state."
	case errors.Is(err, errOccupied):
		return "Deletion not confirmed: unexpected or ambiguous files exist; preserve and reconcile them."
	case errors.Is(err, errUnsafePath):
		return "Deletion not confirmed: archive path or mount identity is unsafe."
	case errors.Is(err, errAcquisitionHeld):
		return "Deletion not confirmed: ownership, file evidence or a transaction requires reconciliation."
	case errors.Is(err, errWriterBusy):
		return "Deletion not confirmed: archive busy; review state before retrying."
	case errors.Is(err, errBudget):
		return "Deletion not confirmed: resource limit reached."
	case errors.Is(err, errCatalogueUncertain):
		return "Deletion status uncertain: catalogue recovery required."
	default:
		return "Deletion not confirmed; inspect archive state."
	}
}
