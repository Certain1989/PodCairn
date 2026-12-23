package podcairn

import (
	"context"
	"database/sql"
	"time"
)

// undatedAbsences lists the episodes that are missing from the feed without a
// record of since when.
func undatedAbsences(ctx context.Context, tx *sql.Tx, podcast string) (map[string]bool, error) {
	rows, e := tx.QueryContext(ctx, `SELECT episode_id FROM episodes e WHERE podcast_id=? AND availability='absent' AND NOT EXISTS(SELECT 1 FROM feed_absences a WHERE a.episode_id=e.episode_id)`, podcast)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	found := map[string]bool{}
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			return nil, e
		}
		found[id] = true
	}
	return found, rows.Err()
}

// recordAbsences runs once a feed is applied. An episode that it shows is no
// longer missing. Only a complete feed proves an absence, and an episode that
// was already missing before stays without a date, because none is known.
func recordAbsences(ctx context.Context, tx *sql.Tx, podcast string, before map[string]bool, complete bool, now time.Time) error {
	if _, e := tx.ExecContext(ctx, `DELETE FROM feed_absences WHERE episode_id IN (SELECT episode_id FROM episodes WHERE podcast_id=? AND availability='present')`, podcast); e != nil || !complete {
		return e
	}
	missing, e := undatedAbsences(ctx, tx, podcast)
	if e != nil {
		return e
	}
	for id := range missing {
		if before[id] {
			continue
		}
		if _, e = tx.ExecContext(ctx, `INSERT INTO feed_absences(episode_id,noticed_at) VALUES(?,?)`, id, now.UnixMilli()); e != nil {
			return e
		}
	}
	return nil
}
