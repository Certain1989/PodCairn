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
	"strings"
	"sync"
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

// All protected claims (audio and companions) remain private.
func (f deletionFile) validPermissions(v *intentFile, permissions archivePermissions) bool {
	if f.protected {
		return privateRegular(v.file)
	}
	return v.mode == permissions.fileMode(false)
}

type deletionPlan struct {
	id, folder, phase, held           string
	generation                        uint64
	retire                            bool
	expectedOwned, expectedCompanions int
	identity, privateIdentity         intentIdentity
	private                           bool
	index                             *sql.DB
}

func directoryIdentity(d *os.File) (intentIdentity, error) {
	var st unix.Stat_t
	mount, e := mountIdentity(d)
	if e != nil || unix.Fstat(int(d.Fd()), &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR || !serviceOwned(st) || !noExtendedACL(int(d.Fd()), true) {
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
	private.folder = protectedFolder(p.id)
	private.identity = p.privateIdentity
	private.private = true
	if p.privateIdentity.inode != "" {
		return []deletionPlan{public, private}
	}
	return []deletionPlan{public}
}

// A parent namespace proof can be reused while that parent is demonstrably
// unchanged. Removing a child file does not change the root's namespace.
// A root change requires a fresh complete alias scan; the exact child is
// still reopened and checked on every unlink. Never reuse proof of a child
// directory across mutation passes.
type deletionRootProof struct {
	root   *os.File
	folder string
	stat   unix.Stat_t
}

func deletionDirectory(ctx context.Context, r *archiveRoots, p deletionPlan) (*os.File, error) {
	return deletionDirectoryWithProof(ctx, r, p, nil)
}

func deletionDirectoryWithProof(ctx context.Context, r *archiveRoots, p deletionPlan, proof *deletionRootProof) (*os.File, error) {
	parent := deletionRoot(r, p)
	var before, after unix.Stat_t
	if unix.Fstat(int(parent.Fd()), &before) != nil {
		return nil, errInspectionUncertain
	}
	if proof == nil || proof.root != parent || proof.folder != p.folder || !statStable(proof.stat, before) {
		if e := checkFolderName(ctx, parent, p.folder); e != nil {
			return nil, e
		}
	}
	d, e := verificationOpen(parent, p.folder, unix.O_DIRECTORY)
	if e != nil {
		return nil, e
	}
	if p.private && !ownedPrivateDir(d) || !p.private && (!r.permissions.directory(parent) || !r.permissions.directory(d)) {
		d.Close()
		return nil, errUnsafePath
	}
	id, e := directoryIdentity(d)
	root, e2 := mountIdentity(parent)
	if e != nil || e2 != nil || id.mount != strconv.FormatUint(root, 10) || p.identity.inode != "" && id != p.identity {
		d.Close()
		return nil, errUnsafePath
	}
	if unix.Fstat(int(parent.Fd()), &after) != nil || !statStable(before, after) {
		d.Close()
		return nil, errInspectionUncertain
	}
	if proof != nil {
		*proof = deletionRootProof{parent, p.folder, before}
	}
	return d, nil
}

// Prove the complete current namespace directly against the private scratch
// plan, marking exact names as seen once. No second directory index and no
// per-row existence query are needed. Missing pending entries, unknown or
// duplicate names, removed names and nonregular entries still fail closed.
func checkDeletionInventory(ctx context.Context, d *os.File, p deletionPlan, observed *unix.Stat_t) error {
	fresh, e := openArchiveDir(anchorDir(d))
	if e != nil {
		return e
	}
	defer fresh.Close()
	var before, after unix.Stat_t
	if unix.Fstat(int(fresh.Fd()), &before) != nil {
		return errInspectionUncertain
	}
	tx, e := p.index.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if _, e = tx.ExecContext(ctx, `UPDATE planned SET seen=0 WHERE protected=? AND seen!=0`, p.private); e != nil {
		return e
	}
	mark, e := tx.PrepareContext(ctx, `UPDATE planned SET seen=1 WHERE name=? AND protected=? AND phase!='removed' AND seen=0`)
	if e != nil {
		return e
	}
	defer mark.Close()
	for {
		entries, re := fresh.ReadDir(256)
		if re != nil && re != io.EOF {
			return errInspectionUncertain
		}
		for _, entry := range entries {
			if e = ctx.Err(); e != nil {
				return e
			}
			if !entry.Type().IsRegular() || !safeComponent(entry.Name()) {
				return errOccupied
			}
			res, e := mark.ExecContext(ctx, entry.Name(), p.private)
			if e != nil {
				return e
			}
			n, e := res.RowsAffected()
			if e != nil {
				return e
			}
			if n != 1 {
				return errOccupied
			}
		}
		if re == io.EOF {
			break
		}
	}
	var missing bool
	if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM planned WHERE protected=? AND phase='pending' AND seen=0)`, p.private).Scan(&missing); e != nil {
		return e
	}
	if missing {
		return errAcquisitionHeld
	}
	if unix.Fstat(int(fresh.Fd()), &after) != nil || !statStable(before, after) || unix.Fstat(int(d.Fd()), &after) != nil || !statStable(before, after) {
		return errInspectionUncertain
	}
	if e = tx.Commit(); e != nil {
		return e
	}
	if observed != nil {
		*observed = before
	}
	return nil
}

// Removed rows remain durable authorization history. Mutation passes need
// only remaining work: any reappearing removed name is unowned by this view
// and fails the same complete namespace check. Migration and recovery audits
// retain the full journal view.
func readDeletionPlanHeader(ctx context.Context, q *sql.Conn, c *catalogue, p *deletionPlan) error {
	if e := q.QueryRowContext(ctx, `SELECT p.folder_name,d.generation,d.folder_mount,d.folder_device,d.folder_inode,d.phase,coalesce(d.held_reason,'') FROM deletion_intents d JOIN podcasts p ON p.podcast_id=d.podcast_id WHERE d.podcast_id=?`, p.id).Scan(&p.folder, &p.generation, &p.identity.mount, &p.identity.device, &p.identity.inode, &p.phase, &p.held); e != nil {
		return e
	}

	e := q.QueryRowContext(ctx, `SELECT folder_mount,folder_device,folder_inode FROM protected_deletion_dirs WHERE podcast_id=?`, p.id).Scan(&p.privateIdentity.mount, &p.privateIdentity.device, &p.privateIdentity.inode)
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return e
	}

	return nil
}

// The remaining-work view is taken under the podcast lock by the mutation
// worker. Other archives may commit while pages are copied: the approved
// journal and its claims are immutable except by that same scoped worker.
// Full offline/audit views keep the original single consistent read.
func loadDeletionPlanView(ctx context.Context, c *catalogue, id string, remaining bool) (p deletionPlan, result error) {
	p.id = id

	var e error
	p.index, e = newDeletionIndex(ctx)
	if e != nil {
		return p, e
	}
	defer func() {
		if result != nil {
			p.close()
		}
	}()
	t, e := p.index.BeginTx(ctx, nil)
	if e != nil {
		return p, e
	}
	defer t.Rollback()
	query := `SELECT f.claim_key,f.exact_name,coalesce(f.episode_id,''),f.sha256,f.size,f.file_mount,f.file_device,f.file_inode,f.phase,` + deletionProtectedSQL("f.episode_id", "f.exact_name", "f.podcast_id") + ` FROM deletion_files f WHERE f.podcast_id=?`
	if !remaining {
		e = c.read(ctx, func(q *sql.Conn) error {
			if e := readDeletionPlanHeader(ctx, q, c, &p); e != nil {
				return e
			}
			rows, e := q.QueryContext(ctx, query+` ORDER BY f.claim_key`, id)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				f, e := scanDeletionFile(rows)
				if e != nil {
					return e
				}
				if e = insertDeletionFile(ctx, t, f); e != nil {
					return e
				}
			}
			return rows.Err()
		})
	} else {
		e = c.read(ctx, func(q *sql.Conn) error { return readDeletionPlanHeader(ctx, q, c, &p) })
		if e != nil {
			return p, e
		}
		// Use the phase index rather than scanning completed journal rows on
		// every pass. Copy scratch records outside the catalogue admission.
		for _, phase := range []string{"pending", "unlinking"} {
			after := ""
			for {
				var page []deletionFile
				e = c.read(ctx, func(q *sql.Conn) error {
					rows, e := q.QueryContext(ctx, query+` AND f.phase=? AND f.claim_key>? ORDER BY f.claim_key LIMIT 256`, id, phase, after)
					if e != nil {
						return e
					}
					defer rows.Close()
					for rows.Next() {
						f, e := scanDeletionFile(rows)
						if e != nil {
							return e
						}
						page = append(page, f)
					}
					return rows.Err()
				})
				if e != nil {
					return p, e
				}
				for _, f := range page {
					if e = insertDeletionFile(ctx, t, f); e != nil {
						return p, e
					}
					after = f.key
				}
				if len(page) < 256 {
					break
				}
			}
		}
	}
	if e != nil {
		return p, e
	}
	return p, t.Commit()
}

func deletionPlanEligibility(ctx context.Context, q catalogueQuery, c *catalogue, p *deletionPlan) error {
	id, generation, retire := p.id, p.generation, p.retire
	var eligible bool
	var owned int
	e := q.QueryRowContext(ctx, `SELECT p.folder_name,(SELECT count(*) FROM episodes e WHERE e.podcast_id=p.podcast_id AND e.phase='archived'),(p.generation=? AND ((?=0 AND p.paused=1 AND p.retired=1) OR (?=1 AND p.retired=0)) AND p.held_reason IS NULL AND f.reason='owned' AND f.exact_name=p.folder_name AND NOT EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=p.podcast_id) AND NOT EXISTS(SELECT 1 FROM folder_aliases a WHERE a.claim_key=f.claim_key) AND NOT EXISTS(SELECT 1 FROM path_aliases a WHERE a.podcast_id=p.podcast_id) AND NOT EXISTS(SELECT 1 FROM intents i JOIN episodes e ON e.episode_id=i.episode_id WHERE e.podcast_id=p.podcast_id)) FROM podcasts p JOIN folder_claims f ON f.podcast_id=p.podcast_id WHERE p.podcast_id=?`, generation, retire, retire, id).Scan(&p.folder, &owned, &eligible)
	if e != nil {
		return e
	}

	var pending bool
	if e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artwork_intents WHERE podcast_id=?1) OR EXISTS(SELECT 1 FROM protected_promotions i JOIN episodes e ON e.episode_id=i.episode_id WHERE e.podcast_id=?1)`, id).Scan(&pending); e != nil {
		return e
	}
	eligible = eligible && !pending

	var count int
	if e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM companion_file_intents WHERE podcast_id=?1),(SELECT count(*) FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id WHERE a.podcast_id=?1)`, id).Scan(&pending, &count); e != nil {
		return e
	}
	eligible = eligible && !pending && count == p.expectedCompanions

	if e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM companion_file_repairs WHERE podcast_id=?1) OR EXISTS(SELECT 1 FROM companion_removals WHERE podcast_id=?1)`, id).Scan(&pending); e != nil {
		return e
	}
	eligible = eligible && !pending

	if !eligible || owned != p.expectedOwned {
		return errSettings
	}
	return nil
}

// Caller holds the podcast lock. The entire namespace and every claim are
// checked before recording approval; actual bytes are checked immediately
// before each unlink. An unexpected name or unverifiable path stops the plan.
func planDeletion(ctx context.Context, r *archiveRoots, id string, generation uint64, expectedOwned int, retire bool, companionCount ...int) (p deletionPlan, result error) {
	p = deletionPlan{id: id, generation: generation, phase: "files", retire: retire, expectedOwned: expectedOwned}
	if len(companionCount) == 1 {
		p.expectedCompanions = companionCount[0]
	}
	if expectedOwned < 0 || retire && generation >= math.MaxInt64 {
		return p, errSettings
	}
	var e error
	p.index, e = newDeletionIndex(ctx)
	if e != nil {
		return p, e
	}
	defer func() {
		if result != nil {
			p.close()
		}
	}()
	t, e := p.index.BeginTx(ctx, nil)
	if e != nil {
		return p, e
	}
	defer t.Rollback()
	e = r.catalogue.read(ctx, func(q *sql.Conn) error { return deletionPlanEligibility(ctx, q, r.catalogue, &p) })
	if e != nil {
		return p, e
	}
	// The podcast lock pins its claims and companion associations. Copy
	// bounded pages and write the private index outside catalogue admission.
	count := 0
	after := ""
	for {
		var page []deletionFile
		e = r.catalogue.read(ctx, func(q *sql.Conn) error {
			rows, e := q.QueryContext(ctx, `SELECT pc.claim_key,pc.exact_name,coalesce(pc.episode_id,''),pc.reason,coalesce(e.phase,''),coalesce(e.final_sha256,a.sha256,''),coalesce(e.final_size,a.size,-1),`+deletionProtectedSQL("pc.episode_id", "pc.exact_name", "pc.podcast_id")+` FROM path_claims pc LEFT JOIN episodes e ON e.episode_id=pc.episode_id LEFT JOIN artwork_evidence a ON a.podcast_id=pc.podcast_id AND a.claim_key=pc.claim_key WHERE pc.podcast_id=? AND pc.claim_key>? ORDER BY pc.claim_key LIMIT 256`, id, after)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var f deletionFile
				var reason, phase string
				if e = rows.Scan(&f.key, &f.name, &f.episode, &reason, &phase, &f.hash, &f.size, &f.protected); e != nil {
					return e
				}
				switch reason {
				case "owned":
					if f.episode == "" {
						return errAcquisitionHeld
					}
					if phase == "archived" {
						count++
					} else {
						// A name reserved by an interrupted download. Nothing
						// was archived under it, so no file may be there.
						f.hash, f.size = strings.Repeat("0", 64), 1
					}
				case "sidecar":
					if f.episode != "" || f.name != coverFilename || f.size > maxCoverBytes {
						return errAcquisitionHeld
					}
				default:
					return errAcquisitionHeld
				}
				f.phase = "pending"
				page = append(page, f)
			}
			return rows.Err()
		})
		if e != nil {
			return p, e
		}
		for _, f := range page {
			if e = insertDeletionFile(ctx, t, f); e != nil {
				return p, e
			}
			after = f.key
		}
		if len(page) < 256 {
			break
		}
	}
	if count != p.expectedOwned {
		return p, errAcquisitionHeld
	}

	after = ""
	count = 0
	for {
		var page []deletionFile
		e = r.catalogue.read(ctx, func(q *sql.Conn) error {
			rows, e := q.QueryContext(ctx, `SELECT a.asset_id,a.sha256,f.size FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id WHERE a.podcast_id=? AND a.asset_id>? ORDER BY a.asset_id LIMIT 256`, id, after)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var f deletionFile
				var asset string
				if e = rows.Scan(&asset, &f.hash, &f.size); e != nil {
					return e
				}
				f.name = companionFilename(asset)
				f.key = foldName(f.name)
				f.phase = "pending"
				f.protected = true
				page = append(page, f)
				after = asset
			}
			return rows.Err()
		})
		if e != nil {
			return p, e
		}
		for _, f := range page {
			if e = insertDeletionFile(ctx, t, f); e != nil {
				return p, e
			}
			count++
		}
		if len(page) < 256 {
			break
		}
	}
	if count != p.expectedCompanions {
		return p, errAcquisitionHeld
	}

	if e = t.Commit(); e != nil {
		return p, e
	}

	var required bool
	if e = p.index.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM planned WHERE protected=1)`).Scan(&required); e != nil {
		return p, e
	}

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
		var before, after unix.Stat_t
		// Nothing is left to remove for a file that is gone already. The journal
		// says so, and a file that appears later stops the deletion.
		if e = scope.each(ctx, false, func(f deletionFile) error {
			v, e := inspectIntentFile(d, f.name)
			v.close()
			if e == nil && v == nil {
				_, e = p.index.ExecContext(ctx, `UPDATE planned SET mount='absent',device='absent',inode='absent',phase='unlinking' WHERE key=?`, f.key)
			}
			return e
		}); e != nil {
			return p, e
		}
		if e = checkDeletionInventory(ctx, d, scope, &before); e != nil {
			return p, e
		}
		if e = scope.each(ctx, false, func(f deletionFile) error {
			v, e := inspectIntentFile(d, f.name)
			if e == nil && v == nil && f.phase == "unlinking" {
				return nil
			}
			if e != nil || v == nil || v.links != 1 || v.size != f.size || !f.validPermissions(v, r.permissions) {
				v.close()
				return errAcquisitionHeld
			}
			defer v.close()
			_, e = p.index.ExecContext(ctx, `UPDATE planned SET mount=?,device=?,inode=? WHERE key=?`, v.id.mount, v.id.device, v.id.inode, f.key)
			return e
		}); e != nil {
			return p, e
		}
		current, e := deletionDirectory(ctx, r, scope)
		if e != nil {
			return p, e
		}
		defer current.Close()
		if unix.Fstat(int(current.Fd()), &after) != nil || !statStable(before, after) {
			return p, errInspectionUncertain
		}

	}
	return p, nil
}
func commitDeletionPlan(ctx context.Context, c *catalogue, p deletionPlan) error {
	return c.write(ctx, func(tx *sql.Tx) error {
		// Global root reconciliation may have discovered a contradiction
		// while the scoped filesystem preflight ran. Recheck all admission
		// evidence at the atomic approval boundary.
		checked := p
		if e := deletionPlanEligibility(ctx, tx, c, &checked); e != nil {
			return e
		}
		if checked.folder != p.folder {
			return errSettings
		}
		// For a directly confirmed active subscription, retire and invalidate
		// admission in the same transaction as the durable deletion journal.
		// A rejected plan never changes subscription state.
		if p.retire {
			if _, e := tx.ExecContext(ctx, `DELETE FROM accepted_items WHERE podcast_id=?`, p.id); e != nil {
				return e
			}
			if e := exactlyOne(tx.ExecContext(ctx, `UPDATE podcasts SET paused=1,retired=1,generation=generation+1,accepted_source_generation=NULL,accepted_generation=NULL,snapshot_sha256=NULL,validator_requested=NULL,validator_effective=NULL,validator_representation=NULL,validator_auth_generation=NULL,etag=NULL,last_modified=NULL,held_reason='deletion-in-progress' WHERE podcast_id=? AND generation=? AND retired=0 AND held_reason IS NULL`, p.id, p.generation)); e != nil {
				return e
			}
			p.generation++
		} else if e := exactlyOne(tx.ExecContext(ctx, `UPDATE podcasts SET held_reason='deletion-in-progress' WHERE podcast_id=? AND generation=? AND paused=1 AND retired=1 AND held_reason IS NULL`, p.id, p.generation)); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO deletion_intents(podcast_id,generation,folder_mount,folder_device,folder_inode,phase,approved_at) VALUES(?,?,?,?,?,'files',?)`, p.id, p.generation, p.identity.mount, p.identity.device, p.identity.inode, time.Now().UnixMilli()); e != nil {
			return e
		}
		if p.privateIdentity.inode != "" {
			if _, e := tx.ExecContext(ctx, `INSERT INTO protected_deletion_dirs(podcast_id,folder_mount,folder_device,folder_inode) VALUES(?,?,?,?)`, p.id, p.privateIdentity.mount, p.privateIdentity.device, p.privateIdentity.inode); e != nil {
				return e
			}
		}
		return p.each(ctx, true, func(f deletionFile) error {
			if _, e := tx.ExecContext(ctx, `INSERT INTO deletion_files(podcast_id,claim_key,exact_name,episode_id,sha256,size,file_mount,file_device,file_inode,phase) VALUES(?,?,?,?,?,?,?,?,?,?)`, p.id, f.key, f.name, dbText(f.episode), f.hash, f.size, f.identity.mount, f.identity.device, f.identity.inode, f.phase); e != nil {
				return e
			}
			return nil
		})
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

// A bounded batch keeps the same durable unlinking/removed transitions but
// avoids repeating catalogue-wide invariant scans for every tiny file. All
// selected existing files are individually hashed and retained open before
// any unlinking authority is recorded. No pending absent file can enter the
// batch. If a batch is interrupted, the original exact journal remains.
type preparedDeletion struct {
	file deletionFile
	open *intentFile
	stat unix.Stat_t
}

func prepareDeletion(ctx context.Context, d *os.File, f deletionFile, permissions archivePermissions) (preparedDeletion, error) {
	p := preparedDeletion{file: f}
	v, e := inspectIntentFile(d, f.name)
	if e != nil {
		return p, e
	}
	if v == nil {
		if f.phase != "unlinking" {
			return p, errAcquisitionHeld
		}
		return p, nil
	}
	if !v.matches(f.identity) || v.links != 1 || v.size != f.size || !f.validPermissions(v, permissions) || unix.Fstat(int(v.file.Fd()), &p.stat) != nil {
		v.close()
		return p, errAcquisitionHeld
	}
	digest, e := digestIntentFile(ctx, v)
	if e != nil || digest != f.hash {
		v.close()
		if e != nil {
			return p, e
		}
		return p, errAcquisitionHeld
	}
	p.open = v
	return p, nil
}

func deletionBatchPhase(ctx context.Context, c *catalogue, p deletionPlan, batch []preparedDeletion, to string) error {
	return c.write(ctx, func(tx *sql.Tx) error {
		for _, v := range batch {
			from := "unlinking"
			if to == "unlinking" {
				from = v.file.phase
			}
			// Exact journal evidence is immutable; check each expected phase,
			// including an already-unlinking entry on an interrupted batch.
			if e := exactlyOne(tx.ExecContext(ctx, `UPDATE deletion_files SET phase=? WHERE podcast_id=? AND claim_key=? AND phase=? AND EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=? AND d.generation=? AND d.phase='files' AND d.held_reason IS NULL)`, to, p.id, v.file.key, from, p.id, p.generation)); e != nil {
				return e
			}
		}
		return nil
	})
}

func unlinkPreparedDeletion(ctx context.Context, r *archiveRoots, p deletionPlan, v preparedDeletion, proof *deletionRootProof, expected *unix.Stat_t, fault acquisitionFault) error {
	if e := ctx.Err(); e != nil {
		return e
	}
	if v.open != nil {
		if e := tripAcquisition(fault, "deletion-unlinking"); e != nil {
			return e
		}
	}
	// Reopen the exact folder and file immediately before mutation. The
	// retained descriptor prevents inode reuse. The complete stat evidence
	// binds the earlier digest to these still-current bytes; changed bytes,
	// ownership or aliases are never accepted as a prepared file.
	current, e := deletionDirectoryWithProof(ctx, r, p, proof)
	if e != nil {
		return e
	}
	defer current.Close()
	var dirStat unix.Stat_t
	if unix.Fstat(int(current.Fd()), &dirStat) != nil || !statStable(*expected, dirStat) {
		return errInspectionUncertain
	}
	now, e := inspectIntentFile(current, v.file.name)
	if e != nil {
		return e
	}
	defer now.close()
	if v.open == nil {
		if now != nil {
			return errAcquisitionHeld
		}
	} else {
		var after unix.Stat_t
		if !now.matches(v.file.identity) || now.links != 1 || unix.Fstat(int(now.file.Fd()), &after) != nil || !statStable(v.stat, after) {
			return errAcquisitionHeld
		}
		if e = ctx.Err(); e != nil {
			return e
		}
		if unix.Fstat(int(current.Fd()), &dirStat) != nil || !statStable(*expected, dirStat) {
			return errInspectionUncertain
		}
		if e = unix.Unlinkat(int(current.Fd()), v.file.name, 0); e != nil {
			return e
		}
		// Only our own unlink may advance the directory proof. Check the
		// observed namespace again before the next mutation in this batch.
		if unix.Fstat(int(current.Fd()), expected) != nil {
			return errInspectionUncertain
		}
		if e = tripAcquisition(fault, "deletion-unlinked"); e != nil {
			return e
		}
	}
	if current.Sync() != nil {
		return errAcquisitionHeld
	}
	if unix.Fstat(int(current.Fd()), &dirStat) != nil || !statStable(*expected, dirStat) {
		return errInspectionUncertain
	}
	if v.open != nil {
		return tripAcquisition(fault, "deletion-dir-synced")
	}
	return nil
}

func processDeletionBatch(ctx context.Context, r *archiveRoots, d *os.File, p deletionPlan, files []deletionFile, proof *deletionRootProof, before unix.Stat_t, fault acquisitionFault) error {
	if len(files) == 0 {
		return nil
	}
	var after unix.Stat_t
	if unix.Fstat(int(d.Fd()), &after) != nil || !statStable(before, after) {
		return errInspectionUncertain
	}
	batch := make([]preparedDeletion, 0, len(files))
	defer func() {
		for _, v := range batch {
			v.open.close()
		}
	}()
	for _, f := range files {
		v, e := prepareDeletion(ctx, d, f, r.permissions)
		if e != nil {
			return e
		}
		batch = append(batch, v)
	}
	if unix.Fstat(int(d.Fd()), &after) != nil || !statStable(before, after) {
		return errInspectionUncertain
	}
	if e := deletionBatchPhase(ctx, r.catalogue, p, batch, "unlinking"); e != nil {
		return e
	}
	if unix.Fstat(int(d.Fd()), &after) != nil || !statStable(before, after) {
		return errInspectionUncertain
	}
	for _, v := range batch {
		if e := unlinkPreparedDeletion(ctx, r, p, v, proof, &before, fault); e != nil {
			return e
		}
	}
	return deletionBatchPhase(ctx, r.catalogue, p, batch, "removed")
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
	if e := r.catalogue.write(ctx, func(tx *sql.Tx) error { return forgetDeletedPodcast(ctx, tx, p, fault) }); e != nil {
		return e
	}
	r.forgetPodcast(p.id)
	return nil
}

// forgetPodcast lets go of what is only in memory about a deleted podcast.
func (r *archiveRoots) forgetPodcast(id string) {
	r.results.retire(id)
	for _, m := range []*sync.Map{&r.conflictsRead, &r.olderPagesRead, &r.heldRetried, &r.locatorsSearched, &r.catalogue.recordedFeeds, &r.catalogue.fullReads, &r.catalogue.factsRead} {
		m.Delete(id)
	}
}

// forgetDeletedPodcast removes the records of a podcast whose files are gone.
func forgetDeletedPodcast(ctx context.Context, tx *sql.Tx, p deletionPlan, fault acquisitionFault) error {

	if _, e := tx.ExecContext(ctx, `DELETE FROM companion_files WHERE asset_id IN(SELECT asset_id FROM companion_assets WHERE podcast_id=?)`, p.id); e != nil {
		return e
	}

	// Remove the declarations that episode deletion would cascade anyway
	// in one scoped statement. Repeated parent deletion otherwise searches
	// the entire remaining podcast declaration range for every episode.
	// All original-file removal and directory authorization remain above;
	// this and the parent deletion share the same checked transaction.
	if _, e := tx.ExecContext(ctx, `DELETE FROM companion_declarations WHERE podcast_id=? AND episode_id IS NOT NULL`, p.id); e != nil {
		return e
	}
	if e := tripAcquisition(fault, "deletion-declarations-removed"); e != nil {
		return e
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

	if e := deleteRSSScope(ctx, tx, p.id); e != nil {
		return e
	}

	return exactlyOne(tx.ExecContext(ctx, `DELETE FROM podcasts WHERE podcast_id=? AND generation=? AND held_reason='deletion-in-progress'`, p.id, p.generation))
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
	if p.held != "identity-or-namespace-unverified" {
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
		if e = checkDeletionInventory(ctx, d, p, nil); e != nil {
			return e
		}
		checkedDigest := false
		if e = p.each(ctx, false, func(f deletionFile) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			v, e := inspectIntentFile(d, f.name)
			if e != nil {
				v.close()
				return e
			}
			valid := v == nil && f.phase != "pending" || v != nil && f.phase != "removed" && v.matches(f.identity) && v.links == 1 && v.size == f.size && f.validPermissions(v, r.permissions)
			if valid && v != nil && (allDigests || !checkedDigest) {
				hash, he := digestIntentFile(ctx, v)
				valid = he == nil && hash == f.hash
				checkedDigest = true
			}
			v.close()
			if !valid {
				return errAcquisitionHeld
			}
			return nil
		}); e != nil {
			return e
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

// Process a bounded amount of previously approved work under the scoped
// podcast lock. Unknown/changed files cause a durable hold, not another unlink.
func processDeletion(ctx context.Context, r *archiveRoots, id string, fault acquisitionFault) (bool, error) {
	unlock, ok := tryLockPodcast(id)
	if !ok {
		return false, errWriterBusy
	}
	defer unlock()
	p, e := loadDeletionPlanView(ctx, r.catalogue, id, true)
	if e != nil {
		return false, e
	}
	defer p.close()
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
	// Validate any secondary namespace first, then the primary immediately
	// before work on that same anchor. Both are proved before any mutation;
	// avoid a duplicate scan of the primary with no intervening work.
	for i := len(scopes) - 1; i > 0; i-- {
		scope := scopes[i]
		d, err := deletionDirectory(ctx, r, scope)
		if err != nil {
			return false, holdDeletion(ctx, r.catalogue, id, err)
		}
		err = checkDeletionInventory(ctx, d, scope, nil)
		d.Close()
		if err != nil {
			return false, holdDeletion(ctx, r.catalogue, id, err)
		}
	}
	for _, scope := range scopes {
		// Reopen and prove the secondary again if earlier work occurred.
		var proof deletionRootProof
		d, e := deletionDirectoryWithProof(ctx, r, scope, &proof)
		if e != nil {
			return false, holdDeletion(ctx, r.catalogue, id, e)
		}
		defer d.Close()
		var inventory unix.Stat_t
		if e = checkDeletionInventory(ctx, d, scope, &inventory); e != nil {
			return false, holdDeletion(ctx, r.catalogue, id, e)
		}
		var files []deletionFile
		e = scope.each(ctx, false, func(f deletionFile) error {
			if f.phase == "removed" {
				return nil
			}
			if n >= deletionPassFiles || bytes+f.size > deletionPassBytes {
				return errDeletionPassComplete
			}
			files = append(files, f)
			n++
			bytes += f.size
			return nil
		})
		more := errors.Is(e, errDeletionPassComplete)
		if e == nil || more {
			e = processDeletionBatch(ctx, r, d, scope, files, &proof, inventory, fault)
		}
		if e != nil {
			if fault != nil {
				return false, e
			}
			return false, holdDeletion(ctx, r.catalogue, id, e)
		}
		if more {
			return false, nil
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

const deletionWait = 5 * time.Minute

func beginConfirmedDeletion(ctx context.Context, r *archiveRoots, id string, generation uint64, owned int, retire bool, companionCount ...int) error {
	// The confirmed work has its own worker, so it can wait for apps that load
	// the feed and for the end of a download.
	wait, cancel := context.WithTimeout(ctx, deletionWait)
	defer cancel()
	unlock, ok := waitPodcast(wait, id, podcastExclusive)
	if !ok {
		return errWriterBusy
	}
	defer unlock()
	p, e := planDeletion(ctx, r, id, generation, owned, retire, companionCount...)
	if e != nil {
		return e
	}
	defer p.close()
	return commitDeletionPlan(ctx, r.catalogue, p)
}

func nextDeletionAfter(ctx context.Context, c *catalogue, after string) (string, error) {

	var id string
	e := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT podcast_id FROM deletion_intents WHERE held_reason IS NULL ORDER BY podcast_id<=?,podcast_id LIMIT 1`, after).Scan(&id)
	})
	return id, e
}

// A single in-process deletion worker uses the existing per-podcast lock,
// catalogue admission and durable authorization. No scheduler state is
// mutated here; the coordinator consumes the result and owns job/cursor state.
// Direct offline/test coordinator calls remain synchronous.
type deletionWorkResult struct {
	id                   string
	job                  *schedulerJob
	held, approved, done bool
	err                  error
}

func (s *archiveScheduler) executeDeletion(ctx context.Context, id string, job *schedulerJob, held bool) deletionWorkResult {
	result := deletionWorkResult{id: id, job: job, held: held}
	if job != nil {
		result.err = beginConfirmedDeletion(ctx, s.app.Roots, id, job.generation, job.deleteOwned, job.deleteRetire, job.deleteCompanionFiles)
		if result.err != nil {
			return result
		}
	}
	result.approved = true
	result.done, result.err = processDeletion(ctx, s.app.Roots, id, nil)
	return result
}

func (s *archiveScheduler) dispatchDeletion(id string, job *schedulerJob, held bool) {
	if s.deletionResults == nil {
		s.applyDeletionResult(s.executeDeletion(s.turnContext(), id, job, held))
		return
	}
	// Only the coordinator admits work and it does not pop another deletion
	// while this slot is occupied. No unbounded queue or goroutine fan-out.
	s.deletionActive = true
	results := s.deletionResults
	go func() {
		result := deletionWorkResult{id: id, job: job, held: held, err: errCatalogueUncertain}
		defer func() {
			results <- result
			select {
			case s.wake <- struct{}{}:
			default:
			}
		}()
		defer s.app.Roots.catalogue.stopOnFault("deletion")
		checking("deletion")
		result = s.executeDeletion(context.WithValue(s.ctx, catalogueQueuedContext{}, true), id, job, held)
	}()
}

func (s *archiveScheduler) applyDeletionResult(result deletionWorkResult) {
	if result.job != nil {
		if !result.approved {
			slog.Warn("deletion refused", "reason", failureReason(result.err), "podcast", publicID(result.id))
			s.finish(*result.job, deletionRefusal(result.err))
			return
		}
		delete(s.mediaReady, result.id)
		if result.err != nil {
			slog.Warn("podcast not deleted completely yet", "reason", failureReason(result.err), "podcast", publicID(result.id))
			s.finish(*result.job, deletionStopped)
			return
		}
		if result.done {
			s.forgetNativePodcast(result.id)
			s.finish(*result.job, "complete")
		} else {
			s.finish(*result.job, deletionContinues)
		}
		return
	}
	if result.err != nil {
		message := "podcast not deleted completely yet"
		if result.held {
			message = "a stopped deletion could not be checked again"
		}
		slog.Warn(message, "reason", failureReason(result.err), "podcast", publicID(result.id))
		return
	}
	if result.done {
		s.forgetNativePodcast(result.id)
		slog.Info("podcast deleted", "podcast", publicID(result.id))
	}
}

// Only a small, already approved journal can take the ordinary coordinator
// path. Larger plans (including the final cleanup of a formerly large plan)
// use the separate worker. These are scheduling choices, never admission or
// archive-size ceilings. Confirmation preflight and held proof use the worker.
func deletionFitsInline(ctx context.Context, c *catalogue, id string) bool {
	var count int
	var size int64
	e := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(size),0) FROM (SELECT size FROM deletion_files WHERE podcast_id=? LIMIT ?)`, id, deletionPassFiles+1).Scan(&count, &size)
	})
	const inlineDigestBytes = 4 << 20
	return e == nil && count <= deletionPassFiles && size <= inlineDigestBytes
}

func (s *archiveScheduler) deletionPass() {
	if s.deletionActive {
		s.deletionDue = true
		return
	}
	s.deletionDue = false
	if s.app.Roots == nil || s.app.Roots.catalogue.recoveryRequired() {
		return
	}
	id, e := nextDeletionAfter(s.turnContext(), s.app.Roots.catalogue, s.deletionCursor)
	if e != nil {
		return
	}
	s.deletionCursor = id
	if deletionFitsInline(s.turnContext(), s.app.Roots.catalogue, id) {
		s.applyDeletionResult(s.executeDeletion(s.turnContext(), id, nil, false))
		return
	}
	s.dispatchDeletion(id, nil, false)
}

// Reinspect at most one held approval per ordinary poll, round-robin. The
// fast continuation tick still handles only unheld work, so a persistent
// contradiction cannot starve other approved deletions or spin the writer.
func (s *archiveScheduler) retryHeldDeletion(ctx context.Context) {
	r := s.app.Roots
	if s.deletionActive {
		s.deletionHeldDue = true
		return
	}
	s.deletionHeldDue = false
	if r.catalogue.recoveryRequired() {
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
	s.dispatchDeletion(id, nil, true)
}

func deletionProgress(held bool, removed, total int) string {
	if held {
		return fmt.Sprintf("The deletion stopped after %d of %d files, because something did not match. Leave the remaining files as they are.", removed, total)
	}
	return fmt.Sprintf("Being deleted: %d of %d files removed so far", removed, total) // the page script knows the beginning
}

// A compact durable status; do not expose private filenames or raw errors.
func deletionStatus(ctx context.Context, c *catalogue, id string) string {

	var held bool
	var total, removed int
	e := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT d.held_reason IS NOT NULL,(SELECT count(*) FROM deletion_files f WHERE f.podcast_id=d.podcast_id),(SELECT count(*) FROM deletion_files f WHERE f.podcast_id=d.podcast_id AND f.phase='removed') FROM deletion_intents d WHERE d.podcast_id=?`, id).Scan(&held, &total, &removed)
	})
	if e != nil {
		return "The state of the deletion could not be read. Try again shortly."
	}
	if held {
		return deletionProgress(true, removed, total)
	}
	return deletionProgress(false, removed, total)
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
		return "The state of the deletion could not be read. Try again shortly.", e
	}
	if !journal {
		return "It is not certain what became of this deletion. Look at the podcast.", nil
	}
	if held {
		return deletionProgress(true, removed, total), nil
	}
	return deletionProgress(false, removed, total), nil
}

func deletionRefusal(err error) string {
	switch {
	case errors.Is(err, errSettings):
		return "Nothing was deleted, because the podcast changed in the meantime. Reload the page and try again."
	case errors.Is(err, errOccupied):
		return "Nothing was deleted, because the podcast’s folder contains files that PodCairn doesn’t know. Problems lists them."
	case errors.Is(err, errUnsafePath):
		return "Nothing was deleted, because the media folder has the wrong owner or permissions, or is not the one PodCairn knows."
	case errors.Is(err, errAcquisitionHeld):
		return "Nothing was deleted, because a file does not match its record or other work is unfinished. Look at Problems."
	case errors.Is(err, errWriterBusy):
		return "Nothing was deleted, because the podcast is busy. Try again when the current work is finished."
	case errors.Is(err, errBudget):
		return "Nothing was deleted, because a limit was reached or the disk is full."
	case errors.Is(err, errCatalogueUncertain):
		return "It is not certain what became of this deletion. PodCairn has to be restarted; the log names the reason."
	default:
		return "The deletion did not start. Look at the podcast."
	}
}
