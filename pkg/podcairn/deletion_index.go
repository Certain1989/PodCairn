package podcairn

import (
	"context"
	"database/sql"
	"errors"
)

// The scratch index is a bounded-memory view of the durable deletion journal
// (or of a proposed plan before approval). It never confers unlink authority.
func newDeletionIndex(ctx context.Context) (*sql.DB, error) {
	return newScratchIndex(ctx, `CREATE TABLE planned(key TEXT PRIMARY KEY,name TEXT UNIQUE NOT NULL,episode TEXT NOT NULL,hash TEXT NOT NULL,size INTEGER NOT NULL,mount TEXT NOT NULL,device TEXT NOT NULL,inode TEXT NOT NULL,phase TEXT NOT NULL,protected INTEGER NOT NULL) WITHOUT ROWID; CREATE INDEX planned_scope ON planned(protected,key);`)
}
func (p deletionPlan) close() {
	if p.index != nil {
		_ = p.index.Close()
	}
}
func insertDeletionFile(ctx context.Context, tx *sql.Tx, f deletionFile) error {
	if !safeComponent(f.name) || f.key != foldName(f.name) || len(f.hash) != 64 || f.size <= 0 || f.size > maxEpisodeBytes {
		return errAcquisitionHeld
	}
	_, e := tx.ExecContext(ctx, `INSERT INTO planned VALUES(?,?,?,?,?,?,?,?,?,?)`, f.key, f.name, f.episode, f.hash, f.size, f.identity.mount, f.identity.device, f.identity.inode, f.phase, f.protected)
	return e
}

const deletionFields = `key,name,episode,hash,size,mount,device,inode,phase,protected`

func scanDeletionFile(s interface{ Scan(...any) error }) (f deletionFile, e error) {
	e = s.Scan(&f.key, &f.name, &f.episode, &f.hash, &f.size, &f.identity.mount, &f.identity.device, &f.identity.inode, &f.phase, &f.protected)
	return
}
func (p deletionPlan) each(ctx context.Context, all bool, fn func(deletionFile) error) error {
	after := ""
	for {
		rows, e := p.index.QueryContext(ctx, `SELECT `+deletionFields+` FROM planned WHERE key>? AND (? OR protected=?) ORDER BY key LIMIT 256`, after, all, p.private)
		if e != nil {
			return e
		}
		var page []deletionFile
		for rows.Next() {
			f, e := scanDeletionFile(rows)
			if e != nil {
				rows.Close()
				return e
			}
			page = append(page, f)
		}
		e = rows.Err()
		ce := rows.Close()
		if e != nil {
			return e
		}
		if ce != nil {
			return ce
		}
		if len(page) == 0 {
			return nil
		}
		for _, f := range page {
			if e = ctx.Err(); e != nil {
				return e
			}
			if e = fn(f); e != nil {
				return e
			}
		}
		after = page[len(page)-1].key
	}
}
func (p deletionPlan) namePhase(ctx context.Context, name string) (string, error) {
	var phase string
	e := p.index.QueryRowContext(ctx, `SELECT phase FROM planned WHERE name=? AND protected=?`, name, p.private).Scan(&phase)
	return phase, e
}
func deletionProtectedSQL(version int, episode, name, podcast string) string {
	expr := "0"
	if version >= 4 {
		expr = `EXISTS(SELECT 1 FROM protected_originals pr WHERE pr.episode_id=` + episode + `)`
	}
	if version >= 8 {
		expr += ` OR (` + episode + ` IS NULL AND EXISTS(SELECT 1 FROM companion_files cf JOIN companion_assets ca ON ca.asset_id=cf.asset_id WHERE ca.podcast_id=` + podcast + ` AND cf.asset_id=substr(` + name + `,11,64) AND ` + name + `='companion-'||cf.asset_id||'.asset'))`
	}
	return expr
}

var errDeletionPassComplete = errors.New("deletion pass complete")
