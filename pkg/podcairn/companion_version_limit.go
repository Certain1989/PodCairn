package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"
)

// A publisher can change a picture, a chapter file, a transcript or show notes
// any number of times. The first version and the newest ones stay, the ones in
// between go when another version arrives. Audio and what belongs to its bytes
// (the correction files of WavPack) are never limited.
const (
	defaultCompanionVersions = 3
	maxCompanionVersions     = 1000
)

func readCompanionVersionPolicy(ctx context.Context, q catalogueQuery) (int, error) {
	newest := defaultCompanionVersions
	e := scanCatalogueRow(ctx, q, `SELECT newest FROM companion_version_policy WHERE singleton=1`, nil, &newest)
	if errors.Is(e, sql.ErrNoRows) {
		e = nil
	}
	return newest, e
}

func saveCompanionVersionPolicy(ctx context.Context, c *catalogue, newest int) error {
	if newest < 0 || newest > maxCompanionVersions {
		return errSettings
	}
	return c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `INSERT INTO companion_version_policy(singleton,newest) VALUES(1,?) ON CONFLICT(singleton) DO UPDATE SET newest=excluded.newest`, newest)
		return e
	})
}

// dropSurplusInline removes surplus versions of a text kept in the catalogue
// itself, in the transaction that stored a new one. Chapters whose pictures
// were kept as files need more than that, see trimCompanionVersions.
func dropSurplusInline(ctx context.Context, tx feedMutationQuery, id string) error {
	newest, e := readCompanionVersionPolicy(ctx, tx)
	if e != nil || newest == 0 {
		return e
	}
	// Look before deleting: a delete reaches so many tables that the whole
	// catalogue is checked after it, even if it removed nothing.
	surplus, e := companionIDs(ctx, tx, surplusInlineOf("?1")+` AND NOT EXISTS(SELECT 1 FROM companion_assets n JOIN companion_assets c ON c.podcast_id=n.podcast_id AND c.parent_id=ranked.asset_id WHERE n.asset_id=?1) AND NOT EXISTS(SELECT 1 FROM companion_blob_repair_previews r WHERE r.asset_id=ranked.asset_id)`, id, newest)
	if e != nil {
		return e
	}
	for _, asset := range surplus {
		if e = exactlyOne(tx.ExecContext(ctx, `DELETE FROM companion_assets WHERE asset_id=?`, asset)); e != nil {
			return e
		}
	}
	return nil
}

// Versions of the same text have the same place in the feed. The row order is
// the order in which they were seen first. The first one comes on top, then the
// others from the newest to the oldest.
func surplusInlineOf(id string) string {
	return `SELECT asset_id FROM (SELECT asset_id,row_number() OVER (ORDER BY seen=first DESC,generation DESC,seen DESC) AS place FROM (SELECT a.asset_id,a.generation,a.rowid AS seen,min(a.rowid) OVER () AS first FROM companion_assets n JOIN companion_assets a ON a.podcast_id=n.podcast_id AND a.episode_id IS n.episode_id AND a.kind=n.kind AND a.state='retained' AND a.storage_kind='inline' AND a.mime=n.mime AND a.language=n.language AND ` + companionRoleSQL("a") + `=` + companionRoleSQL("n") + ` WHERE n.asset_id=` + id + ` AND n.storage_kind='inline')) ranked WHERE place>1+?2`
}

// A file can be a version of several declarations of an episode, such as two
// addresses with the same picture. It is surplus only if it is for all of them.
const surplusFilesSQL = `WITH related AS MATERIALIZED (SELECT DISTINCT o.declaration_id FROM companion_version_links v JOIN companion_version_links o ON o.asset_id=v.asset_id WHERE v.declaration_id=?1),
versions AS (SELECT l.declaration_id,l.asset_id,l.rowid AS seen,min(l.rowid) OVER (PARTITION BY l.declaration_id) AS first,d.current_id IS l.asset_id AS current,
  (SELECT max(v.last_generation) FROM companion_versions v WHERE v.declaration_id=l.declaration_id AND v.asset_id=l.asset_id) AS generation
 FROM related r JOIN companion_declarations d ON d.declaration_id=r.declaration_id JOIN companion_version_links l ON l.declaration_id=r.declaration_id),
ranked AS (SELECT asset_id,row_number() OVER (PARTITION BY declaration_id ORDER BY seen=first DESC,current DESC,generation DESC,seen DESC) AS place FROM versions)
SELECT asset_id FROM ranked WHERE asset_id IN (SELECT asset_id FROM companion_version_links WHERE declaration_id=?1) GROUP BY asset_id HAVING min(place)>1+?2`

// A version that something still refers to stays, whatever its age.
const unusedVersionSQL = `a.kind IN ('artwork','chapter-art','chapters','transcript') AND a.state='retained'
 AND NOT EXISTS(SELECT 1 FROM companion_declarations d WHERE d.current_id=a.asset_id)
 AND NOT EXISTS(SELECT 1 FROM artwork_roles r WHERE r.podcast_id=a.podcast_id AND r.fallback_asset_id=a.asset_id)`

// Unfinished work on a podcast's files comes first.
const companionFilesBusySQL = `(p.held_reason IS NOT NULL OR EXISTS(SELECT 1 FROM companion_file_intents i WHERE i.podcast_id=p.podcast_id) OR EXISTS(SELECT 1 FROM companion_file_repairs f WHERE f.podcast_id=p.podcast_id) OR EXISTS(SELECT 1 FROM companion_blob_repair_previews f WHERE f.podcast_id=p.podcast_id) OR EXISTS(SELECT 1 FROM companion_removals v WHERE v.podcast_id=p.podcast_id) OR EXISTS(SELECT 1 FROM deletion_intents x WHERE x.podcast_id=p.podcast_id))`

func companionIDs(ctx context.Context, q catalogueQuery, query string, args ...any) (ids []string, e error) {
	rows, e := q.QueryContext(ctx, query, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			return nil, e
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// trimCompanionVersions removes the surplus versions of the file that has just
// been stored for a declaration. The caller holds the podcast lock. Each file
// goes the way of a removed recording: its name is recorded, its bytes are
// compared with the archived digest, and only then it is deleted.
func trimCompanionVersions(ctx context.Context, r *archiveRoots, podcast, declaration string, fault acquisitionFault) error {
	var files, texts []string
	e := r.catalogue.read(ctx, func(q *sql.Conn) error {
		newest, e := readCompanionVersionPolicy(ctx, q)
		if e != nil || newest == 0 {
			return e
		}
		var busy bool
		if e = q.QueryRowContext(ctx, `SELECT `+companionFilesBusySQL+` FROM podcasts p WHERE p.podcast_id=?`, podcast).Scan(&busy); e != nil || busy {
			return e
		}
		// The versions of a chapter list in the feed have no file, but their
		// pictures do.
		if texts, e = companionIDs(ctx, q, `SELECT a.asset_id FROM companion_declarations d JOIN companion_assets p ON p.asset_id=d.parent_id AND p.storage_kind='inline' JOIN companion_assets a ON a.podcast_id=d.podcast_id AND a.asset_id IN (`+surplusInlineOf("p.asset_id")+`) WHERE d.declaration_id=?1`, declaration, newest); e != nil {
			return e
		}
		files, e = companionIDs(ctx, q, `SELECT a.asset_id FROM companion_assets a WHERE a.podcast_id=?3 AND a.asset_id IN (`+surplusFilesSQL+`) AND `+unusedVersionSQL, declaration, newest, podcast)
		return e
	})
	if e != nil {
		return e
	}
	// One that can't be removed keeps none of the others.
	var first error
	for i, id := range append(files, texts...) {
		e = removeCompanionVersion(ctx, r, podcast, id, i < len(files), fault)
		if ctx.Err() != nil || r.catalogue.recoveryRequired() {
			return e
		}
		if first == nil {
			first = e
		}
	}
	return first
}

// removeCompanionVersion removes one version, for chapters together with the
// pictures that were kept for this version alone.
func removeCompanionVersion(ctx context.Context, r *archiveRoots, podcast, id string, file bool, fault acquisitionFault) error {
	var names []string
	e := r.catalogue.read(ctx, func(q *sql.Conn) error {
		var e error
		names, e = companionIDs(ctx, q, `SELECT asset_id FROM companion_assets WHERE podcast_id=? AND parent_id=? AND state='retained'`, podcast, id)
		return e
	})
	if e != nil {
		return e
	}
	if file {
		names = append(names, id)
	}
	// Refuse unexpected bytes before anything is promised.
	for _, name := range names {
		f, dir, e := openRemovableRecording(ctx, r, podcast, name)
		if e != nil {
			return e
		}
		f.close()
		dir.Close()
	}
	if len(names) > 0 {
		if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
			for _, name := range names {
				if e := exactlyOne(tx.ExecContext(ctx, `INSERT INTO companion_removals(asset_id,podcast_id,phase,requested_at) VALUES(?,?,'unlinking',?)`, name, podcast, time.Now().UnixMilli())); e != nil {
					return e
				}
			}
			return nil
		}); e != nil {
			return e
		}
	}
	for _, name := range names {
		if e = finishRecordingRemoval(ctx, r, podcast, name, fault); e != nil {
			return e
		}
	}
	if file {
		return nil
	}
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `DELETE FROM companion_assets WHERE asset_id=? AND podcast_id=? AND storage_kind='inline'`, id, podcast))
	})
}

// limitCompanionVersions is trimCompanionVersions after a successful download,
// which stays successful when a surplus version cannot be removed.
func limitCompanionVersions(ctx context.Context, r *archiveRoots, podcast, declaration string) error {
	e := trimCompanionVersions(ctx, r, podcast, declaration, nil)
	if e == nil || ctx.Err() != nil || r.catalogue.recoveryRequired() {
		return e
	}
	slog.Warn("older versions of an extra were not removed", "reason", failureReason(e), "podcast", publicID(podcast))
	return nil
}
