package podcairn

import (
	"context"
	"database/sql"
)

// A lost context cannot be reconstructed by fetching a new token. Keep a
// single durable restriction, independent of the legacy unknown-history ban.
// This mode permits operations whose output is proven independent of arbitrary
// historic metadata; it never restores descriptive authority by assumption.
func contextRestricted(ctx context.Context, q catalogueQuery, podcast string) (bool, error) {
	var version int
	if e := q.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); e != nil {
		return false, e
	}
	if version < 4 {
		return false, nil
	}
	var restricted bool
	e := q.QueryRowContext(ctx, `SELECT p.metadata_history_unknown OR p.index_history_unknown OR EXISTS(SELECT 1 FROM episodes e WHERE e.podcast_id=p.podcast_id AND e.locator_history_unknown=1) OR EXISTS(SELECT 1 FROM media_context_restrictions r WHERE r.podcast_id=p.podcast_id) FROM podcasts p WHERE p.podcast_id=?`, podcast).Scan(&restricted)
	return restricted, e
}

func restrictMediaContext(ctx context.Context, tx *sql.Tx, podcast string, reason string) error {
	var version int
	if e := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); e != nil {
		return e
	}
	if version < 4 {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE podcasts SET metadata_history_unknown=1 WHERE podcast_id=?`, podcast))
	}
	_, e := tx.ExecContext(ctx, `INSERT INTO media_context_restrictions(podcast_id,reason) VALUES(?,?) ON CONFLICT(podcast_id) DO NOTHING`, podcast, reason)
	return e
}
