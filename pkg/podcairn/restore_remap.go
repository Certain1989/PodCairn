package podcairn

import (
	"context"
	"database/sql"
	"os"
	"strings"
)

// A restore remap is explicit and destination-only. A privately provisioned
// transport copy may have the new service UID/GID; the original manifest
// still describes the source's physical identities and permissions.
type restoreRemap struct {
	source, target archivePermissions
	trees          map[string]treeInventory
}

func (r *restoreRemap) close() {
	for _, v := range r.trees {
		v.close()
	}
}

func manifestSourcePermissions(m backupManifest) (archivePermissions, error) {
	c, media := m.Trees["config"].Root, m.Trees["media"].Root
	p := archivePermissions{profile: "private", uid: media.UID, gid: media.GID}
	if media.Mode == sharedDirMode {
		p.profile = "shared"
	}
	if c.Kind != "dir" || media.Kind != "dir" || c.Mode != privateDirMode || media.Mode != p.dirMode() || c.UID != p.uid || c.GID != p.gid || p.uid == ^uint32(0) || p.gid == ^uint32(0) {
		return p, errUnsafePath
	}
	return p, nil
}

func (r *restoreRemap) transport(v inventoryEntry) (inventoryEntry, error) {
	// Foreign ownership is evidence, not permission to adopt the object.
	if v.UID != r.source.uid || v.GID != r.source.gid || v.Mode&07000 != 0 {
		return v, errUnsafePath
	}
	v.UID, v.GID = r.target.uid, r.target.gid
	return v, nil
}

func privateInventoryPath(path string) bool {
	return path == archivePrivate || strings.HasPrefix(path, archivePrivate+"/")
}

// Files newly exposed to the designated reader group must have both an
// authoritative owned name and exact retained qualified bytes. In particular
// a hash match alone cannot authorize an unknown file or pending publication.
func remapPublishedFile(ctx context.Context, q catalogueQuery, folder, name string, v inventoryEntry) (bool, error) {
	if v.Links != 1 || v.Alias != "" || v.Size <= 0 {
		return false, nil
	}
	var eligible bool
	e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM podcasts p JOIN path_claims n ON n.podcast_id=p.podcast_id JOIN episodes e ON e.episode_id=n.episode_id AND e.podcast_id=p.podcast_id WHERE p.folder_name=?1 AND n.exact_name=?2 AND n.reason='owned' AND e.final_sha256=?3 AND e.final_size=?4 AND `+rssArchiveScopeSQL+` AND NOT `+mediaProtectionIncompleteSQL+` AND NOT EXISTS(SELECT 1 FROM protected_originals pr WHERE pr.episode_id=e.episode_id) AND `+rssArchivedSQL+`) OR EXISTS(SELECT 1 FROM podcasts p JOIN path_claims n ON n.podcast_id=p.podcast_id JOIN artwork_evidence a ON a.podcast_id=n.podcast_id AND a.claim_key=n.claim_key WHERE p.folder_name=?1 AND n.exact_name=?2 AND n.reason='sidecar' AND n.exact_name='cover.jpg' AND a.sha256=?3 AND a.size=?4 AND `+rssArchiveScopeSQL+` AND NOT `+mediaProtectionIncompleteSQL+` AND NOT EXISTS(SELECT 1 FROM artwork_intents i WHERE i.podcast_id=p.podcast_id) AND NOT EXISTS(SELECT 1 FROM path_aliases x WHERE x.podcast_id=p.podcast_id AND (x.claim_key=n.claim_key OR x.stem_key=n.stem_key)))`, folder, name, v.SHA256, v.Size).Scan(&eligible)
	return eligible, e
}

func (r *restoreRemap) destinationEntry(ctx context.Context, q catalogueQuery, media bool, v inventoryEntry) (inventoryEntry, error) {
	v, e := r.transport(v)
	if e != nil {
		return v, e
	}
	if r.source == r.target {
		return v, nil
	}
	// Interrupted publication may have a hardlink between the stage and
	// final name. Map all names of that inode to the same private mode;
	// preserve the original intent evidence and require restored review.
	if v.Kind == "file" && v.Links > 1 {
		v.Mode = privateFileMode
		return v, nil
	}
	if v.Kind == "symlink" {
		if media && !privateInventoryPath(v.Path) && r.target.profile == "shared" {
			return v, errUnsafePath // symlink text cannot be made private by chmod
		}
		return v, nil
	}
	if v.Kind == "dir" {
		v.Mode = privateDirMode
	} else if v.Kind == "file" {
		v.Mode = privateFileMode
	} else {
		return v, errUnsafePath
	}
	if !media || privateInventoryPath(v.Path) || r.target.profile == "private" {
		return v, nil
	}
	folder, name, nested := strings.Cut(v.Path, "/")
	if v.Kind == "dir" && !nested {
		var owned bool
		e = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM podcasts p JOIN folder_claims f ON f.podcast_id=p.podcast_id WHERE p.folder_name=? AND f.exact_name=p.folder_name AND f.reason='owned' AND NOT EXISTS(SELECT 1 FROM folder_aliases a WHERE a.claim_key=f.claim_key))`, folder).Scan(&owned)
		if owned {
			v.Mode = sharedDirMode
		}
		return v, e
	}
	if v.Kind == "file" && nested && !strings.Contains(name, "/") {
		var eligible bool
		eligible, e = remapPublishedFile(ctx, q, folder, name, v)
		if eligible {
			v.Mode = sharedFileMode
		}
	}
	return v, e
}

// Build a bounded, disposable expected inventory before writing either
// destination. Use the existing disk-backed inventory rather than an
// unbounded set of paths or another persistent ownership authority.
func (r *restoreRemap) plan(ctx context.Context, q catalogueQuery, m backupManifest) error {
	r.trees = make(map[string]treeInventory, 2)
	for _, name := range []string{"config", "media"} {
		original := m.Trees[name]
		idx, e := newInventoryIndex(ctx)
		if e != nil {
			return e
		}
		v := treeInventory{Mount: original.Mount, Root: original.Root, index: idx}
		r.trees[name] = v
		e = func() error {
			tx, e := idx.BeginTx(ctx, nil)
			if e != nil {
				return e
			}
			defer tx.Rollback()
			if e = original.each(ctx, false, func(entry inventoryEntry) error {
				mapped, e := r.destinationEntry(ctx, q, name == "media", entry)
				if e != nil {
					return e
				}
				return insertInventory(ctx, tx, mapped)
			}); e != nil {
				return e
			}
			return tx.Commit()
		}()
		if e != nil {
			return e
		}
	}
	return nil
}

// Only the pending, exclusively locked restore destination may replace its
// physical binding. The ordinary immutable-update trigger remains intact.
// Exact source logical equality has already been proved by the caller.
func (r *restoreRemap) bindDestination(ctx context.Context, roots *archiveRoots) error {
	marker, e := privateInput(roots.config, restoreMarker, 32)
	if e != nil || string(marker) != roots.id || roots.configLock == nil || roots.mediaLock == nil || !r.target.directory(roots.media) {
		return errUnsafePath
	}
	return roots.catalogue.writeValidated(ctx, func(tx *sql.Tx) error {
		p, e := readArchivePermissionRecord(ctx, tx)
		if e != nil || p != r.source {
			return errUnsafePath
		}
		var id, state, cursor, coverPodcast, coverClaim, companion string
		var started sql.NullInt64
		var verificationFailed bool
		var passComplete, bytes, objects, class, wrapped int64
		if e = tx.QueryRowContext(ctx, `SELECT archive_id,state,verification_started,verification_cursor,verification_failed,verification_pass_complete,verification_bytes,verification_objects,verification_class,verification_wrapped,verification_cover_podcast_cursor,verification_cover_claim_cursor,verification_companion_cursor FROM archive WHERE singleton=1`).Scan(&id, &state, &started, &cursor, &verificationFailed, &passComplete, &bytes, &objects, &class, &wrapped, &coverPodcast, &coverClaim, &companion); e != nil || id != roots.id || state != "active" {
			return errCatalogue
		}
		if _, e = tx.ExecContext(ctx, `DELETE FROM archive WHERE singleton=1`); e != nil {
			return e
		}
		_, e = tx.ExecContext(ctx, `INSERT INTO archive(singleton,archive_id,state,permission_profile,owner_uid,owner_gid,verification_started,verification_cursor,verification_failed,verification_pass_complete,verification_bytes,verification_objects,verification_class,verification_wrapped,verification_cover_podcast_cursor,verification_cover_claim_cursor,verification_companion_cursor) VALUES(1,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, state, r.target.profile, r.target.uid, r.target.gid, started, cursor, verificationFailed, passComplete, bytes, objects, class, wrapped, coverPodcast, coverClaim, companion)
		return e
	}, func(ctx context.Context, q catalogueQuery) error {
		p, e := readArchivePermissions(ctx, q)
		if e != nil || p != r.target {
			return errUnsafePath
		}
		return validateCatalogueQuery(ctx, q, roots.id, false, false)
	})
}

// The command's target is the actual unprivileged process identity. No
// supplied numeric UID/GID can direct a chown or bypass normal admission.
func RestoreArchiveRemapped(cfg Config, dir string, logical bool) error {
	if os.Geteuid() == 0 {
		return errUnsafePath
	}
	return restoreArchiveWithOptions(context.Background(), cfg, dir, archiveRestoreOptions{requireMount: true, logical: logical, remapPermissions: true}, nil)
}
