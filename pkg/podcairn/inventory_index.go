package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"
)

// A disposable index, not archive authority. SQLite's empty filename creates
// an automatically deleted temporary database. Keep both its page cache and
// transient sorting memory bounded independently of accumulated history.
func newScratchIndex(ctx context.Context, ddl string) (*sql.DB, error) {
	db, e := sql.Open("sqlite", "")
	if e != nil {
		return nil, e
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	_, e = db.ExecContext(ctx, `PRAGMA temp_store=FILE; PRAGMA journal_mode=OFF; PRAGMA synchronous=OFF; PRAGMA cache_size=1; CREATE TABLE force_disk(data BLOB); INSERT INTO force_disk VALUES(zeroblob(65536)); DROP TABLE force_disk; PRAGMA cache_size=-4096;`+ddl)
	if e != nil {
		db.Close()
		return nil, e
	}
	return db, nil
}
func newInventoryIndex(ctx context.Context) (*sql.DB, error) {
	return newScratchIndex(ctx, `CREATE TABLE inventory(path TEXT PRIMARY KEY,kind TEXT NOT NULL,device TEXT NOT NULL,inode TEXT NOT NULL,links INTEGER NOT NULL,alias TEXT NOT NULL,record BLOB NOT NULL) WITHOUT ROWID; CREATE INDEX file_identity ON inventory(device,inode,path) WHERE kind='file';`)
}

const maxInventoryRecord = 128 << 10

func insertInventory(ctx context.Context, tx *sql.Tx, v inventoryEntry) error {
	if v.Path == "" || len(v.Path) > 4096 || v.Size < 0 || len(v.Target) > 4096 || !utf8.ValidString(v.Path) || !utf8.ValidString(v.Target) || len(v.Alias) > 4096 || strings.ContainsRune(v.Path, 0) {
		return errCatalogue
	}
	raw, e := json.Marshal(v)
	if e != nil || len(raw) > maxInventoryRecord {
		return errCatalogue
	}
	_, e = tx.ExecContext(ctx, `INSERT INTO inventory VALUES(?,?,?,?,?,?,?)`, v.Path, v.Kind, v.Device, v.Inode, v.Links, v.Alias, raw)
	return e
}
func finishInventory(ctx context.Context, tx *sql.Tx) error {
	var bad bool
	e := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM inventory WHERE kind='file' GROUP BY device,inode HAVING count(*)!=min(links) OR min(links)!=max(links))`).Scan(&bad)
	if e != nil {
		return e
	}
	if bad {
		return errAcquisitionHeld
	}
	_, e = tx.ExecContext(ctx, `UPDATE inventory AS v SET alias=coalesce((SELECT CASE WHEN min(w.path)=v.path THEN '' ELSE min(w.path) END FROM inventory w WHERE w.kind='file' AND w.device=v.device AND w.inode=v.inode),'') WHERE v.kind='file'`)
	return e
}
func (v treeInventory) close() {
	if v.index != nil {
		_ = v.index.Close()
	}
}
func (v treeInventory) without(path string) treeInventory {
	if v.exclude[0] == "" || v.exclude[0] == path {
		v.exclude[0] = path
	} else if v.exclude[1] == "" || v.exclude[1] == path {
		v.exclude[1] = path
	} else {
		// More than two omissions are not supported. Fail every subsequent inventory operation.
		v.index = nil
	}
	return v
}
func scanInventoryRow(s interface{ Scan(...any) error }) (inventoryEntry, error) {
	var v inventoryEntry
	var raw []byte
	var alias string
	e := s.Scan(&raw, &alias)
	if e != nil {
		return v, e
	}
	if json.Unmarshal(raw, &v) != nil {
		return v, errCatalogue
	}
	v.Alias = alias
	return v, nil
}

// otherName is another path of the same file, if the tree has one.
func (v treeInventory) otherName(ctx context.Context, file inventoryEntry) (path string) {
	if file.Kind == "file" {
		_ = v.index.QueryRowContext(ctx, `SELECT path FROM inventory WHERE kind='file' AND device=? AND inode=? AND path!=? ORDER BY path LIMIT 1`, file.Device, file.Inode, file.Path).Scan(&path)
	}
	return path
}

func (v treeInventory) entry(ctx context.Context, path string) (inventoryEntry, bool, error) {
	if path == v.exclude[0] || path == v.exclude[1] {
		return inventoryEntry{}, false, nil
	}
	if v.index == nil {
		return inventoryEntry{}, false, errCatalogue
	}
	x, e := scanInventoryRow(v.index.QueryRowContext(ctx, `SELECT record,alias FROM inventory WHERE path=?`, path))
	if errors.Is(e, sql.ErrNoRows) {
		return x, false, nil
	}
	return x, e == nil, e
}
func (v treeInventory) count(ctx context.Context) (int64, error) {
	var n int64
	if v.index == nil {
		return n, errCatalogue
	}
	e := v.index.QueryRowContext(ctx, `SELECT count(*) FROM inventory WHERE path NOT IN (?,?)`, v.exclude[0], v.exclude[1]).Scan(&n)
	return n, e
}
func (v treeInventory) each(ctx context.Context, reverse bool, fn func(inventoryEntry) error) error {
	if v.index == nil {
		return errCatalogue
	}
	order := "ASC"
	if reverse {
		order = "DESC"
	}
	rows, e := v.index.QueryContext(ctx, `SELECT record,alias FROM inventory WHERE path NOT IN (?,?) ORDER BY path `+order, v.exclude[0], v.exclude[1])
	if e != nil {
		return e
	}
	defer rows.Close()
	for rows.Next() {
		if e = ctx.Err(); e != nil {
			return e
		}
		x, e := scanInventoryRow(rows)
		if e != nil {
			return e
		}
		if e = fn(x); e != nil {
			return e
		}
	}
	return rows.Err()
}
