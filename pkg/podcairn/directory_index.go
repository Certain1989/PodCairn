package podcairn

import (
	"context"
	"database/sql"
	"golang.org/x/sys/unix"
	"io"
	"os"
)

// Snapshot the entire namespace without keeping a directory-sized Go map.
// Raw basenames are BLOBs; normalized names are comparison evidence only.
type directoryIndex struct {
	db   *sql.DB
	stat unix.Stat_t
}
type directoryRecord struct {
	name string
	mode os.FileMode
}

func (v directoryRecord) Name() string      { return v.name }
func (v directoryRecord) IsDir() bool       { return v.mode.IsDir() }
func (v directoryRecord) Type() os.FileMode { return v.mode }
func snapshotDirectory(ctx context.Context, d *os.File) (out *directoryIndex, result error) {
	db, e := newScratchIndex(ctx, `CREATE TABLE names(raw BLOB PRIMARY KEY,name TEXT NOT NULL,comparison TEXT NOT NULL,stem TEXT NOT NULL,mode INTEGER NOT NULL) WITHOUT ROWID; CREATE INDEX names_exact ON names(name); CREATE INDEX names_compare ON names(comparison); CREATE INDEX names_stem ON names(stem);`)
	if e != nil {
		return nil, e
	}
	defer func() {
		if result != nil {
			db.Close()
		}
	}()
	fresh, e := openArchiveDir(anchorDir(d))
	if e != nil {
		return nil, e
	}
	defer fresh.Close()
	v := &directoryIndex{db: db}
	if unix.Fstat(int(fresh.Fd()), &v.stat) != nil {
		return nil, errInspectionUncertain
	}
	tx, e := db.BeginTx(ctx, nil)
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	insert, e := tx.PrepareContext(ctx, `INSERT INTO names VALUES(?,?,?,?,?)`)
	if e != nil {
		return nil, e
	}
	defer insert.Close()
	for {
		entries, re := fresh.ReadDir(256)
		if re != nil && re != io.EOF {
			return nil, errInspectionUncertain
		}
		for _, entry := range entries {
			if e = ctx.Err(); e != nil {
				return nil, e
			}
			name := entry.Name()
			evidence := inventoryName(name)
			if _, e = insert.ExecContext(ctx, []byte(name), evidence, inventoryComparisonKey(evidence), inventoryStemKey(name), uint32(entry.Type())); e != nil {
				return nil, e
			}
		}
		if re == io.EOF {
			break
		}
	}
	if !v.stable(fresh) || !v.stable(d) {
		return nil, errInspectionUncertain
	}
	if e = tx.Commit(); e != nil {
		return nil, e
	}
	return v, nil
}
func (v *directoryIndex) close() { _ = v.db.Close() }
func (v *directoryIndex) stable(d *os.File) bool {
	var st unix.Stat_t
	return unix.Fstat(int(d.Fd()), &st) == nil && statStable(v.stat, st)
}
func (v *directoryIndex) stemCount(ctx context.Context, stem string) (int64, error) {
	var n int64
	e := v.db.QueryRowContext(ctx, `SELECT count(*) FROM names WHERE stem=?`, stem).Scan(&n)
	return n, e
}
func (v *directoryIndex) each(ctx context.Context, fn func(directoryRecord) error) error {
	rows, e := v.db.QueryContext(ctx, `SELECT raw,mode FROM names ORDER BY raw`)
	if e != nil {
		return e
	}
	defer rows.Close()
	for rows.Next() {
		if e = ctx.Err(); e != nil {
			return e
		}
		var name []byte
		var mode uint32
		if e = rows.Scan(&name, &mode); e != nil {
			return e
		}
		if e = fn(directoryRecord{string(name), os.FileMode(mode)}); e != nil {
			return e
		}
	}
	return rows.Err()
}

// Read catalogue keys in bounded pages, close the cursor before modifying
// the same transaction, and prune only names absent from the complete snapshot.
func pruneDirectoryRecords(ctx context.Context, tx *sql.Tx, snap *directoryIndex, query string, args []any, fold bool, remove func(string) error) error {
	key := "name"
	if fold {
		key = "comparison"
	}
	contains, e := snap.db.PrepareContext(ctx, `SELECT EXISTS(SELECT 1 FROM names WHERE `+key+`=?)`)
	if e != nil {
		return e
	}
	defer contains.Close()
	page, e := tx.PrepareContext(ctx, query)
	if e != nil {
		return e
	}
	defer page.Close()
	after := ""
	for {
		params := append(append([]any(nil), args...), after)
		rows, e := page.QueryContext(ctx, params...)
		if e != nil {
			return e
		}
		var keys []string
		for rows.Next() {
			var key string
			if e = rows.Scan(&key); e != nil {
				rows.Close()
				return e
			}
			keys = append(keys, key)
		}
		e = rows.Err()
		ce := rows.Close()
		if e != nil {
			return e
		}
		if ce != nil {
			return ce
		}
		if len(keys) == 0 {
			return nil
		}
		for _, key := range keys {
			var present bool
			if e := contains.QueryRowContext(ctx, key).Scan(&present); e != nil {
				return e
			}
			if !present {
				if e = remove(key); e != nil {
					return e
				}
			}
		}
		after = keys[len(keys)-1]
	}
}
