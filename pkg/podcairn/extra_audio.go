package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
)

// handleExtraAudio chooses whether the other audio versions an episode names,
// such as further languages or cuts, are archived too. Each one is a complete
// further recording, so the choice is off unless the operator turns it on.
func (app *App) handleExtraAudio(w http.ResponseWriter, r *http.Request) {
	app.applySettings(w, r, func(id string) (bool, error) {
		expected, e := expectedSettings(r, id)
		if e != nil {
			return false, e
		}
		want := field(r, "other_versions")
		if want != "yes" && want != "no" {
			return false, errSettings
		}
		return false, setExtraAudio(r.Context(), app.Roots.catalogue, expected, want == "yes")
	})
}

// setExtraAudio needs no podcast lock: it neither changes the accepted
// snapshot nor touches a version that is retained or being retained.
func setExtraAudio(ctx context.Context, c *catalogue, expected bulkTarget, on bool) error {
	return c.write(ctx, func(tx *sql.Tx) error {
		m, e := managementMeta(ctx, tx, expected.ID)
		if e != nil {
			return e
		}
		if !matchesSettings(&m, expected) {
			return errStaleSettings
		}
		if m.Deleting {
			return errSettings
		}
		if e = exactlyOne(tx.ExecContext(ctx, `UPDATE podcasts SET extra_audio=? WHERE podcast_id=?`, on, expected.ID)); e != nil {
			return e
		}
		if on {
			return declareKnownVersions(ctx, tx, expected.ID, alternateRole)
		}
		// Nothing was archived for these yet; the feed still names them.
		const waiting = `SELECT r.declaration_id FROM supplement_roles r JOIN companion_declarations d ON d.declaration_id=r.declaration_id WHERE r.podcast_id=?1 AND r.role='alternate' AND d.current_id IS NULL AND NOT EXISTS(SELECT 1 FROM companion_file_intents i WHERE i.declaration_id=d.declaration_id)`
		var ids string
		if e = tx.QueryRowContext(ctx, `SELECT json_group_array(declaration_id) FROM (`+waiting+`)`, expected.ID).Scan(&ids); e != nil {
			return e
		}
		for _, query := range []string{
			`UPDATE supplement_roles SET declaration_id=NULL WHERE podcast_id=?1 AND declaration_id IN (SELECT value FROM json_each(?2))`,
			`DELETE FROM companion_assets WHERE podcast_id=?1 AND state='pending' AND asset_id IN (SELECT value FROM json_each(?2))`,
			`DELETE FROM companion_declarations WHERE podcast_id=?1 AND current_id IS NULL AND declaration_id IN (SELECT value FROM json_each(?2))`,
		} {
			if _, e = tx.ExecContext(ctx, query, expected.ID, ids); e != nil {
				return e
			}
		}
		return nil
	})
}

// declareKnownVersions queues what the accepted feed already named. If the
// feed's source changed since, its next accepted check does this instead.
func declareKnownVersions(ctx context.Context, tx *sql.Tx, podcast, role string) error {
	var source, generation int64
	var current bool
	if e := tx.QueryRowContext(ctx, `SELECT source_generation,generation,accepted_source_generation IS source_generation AND accepted_generation IS generation FROM podcasts WHERE podcast_id=?`, podcast).Scan(&source, &generation, &current); e != nil || !current {
		return e
	}
	type known struct {
		episode string
		row     supplementRow
	}
	var rows []known
	found, e := tx.QueryContext(ctx, `SELECT episode_key,position,locator,attributes FROM supplement_roles WHERE podcast_id=? AND role=? AND declaration_id IS NULL ORDER BY episode_key,position`, podcast, role)
	if e != nil {
		return e
	}
	defer found.Close()
	for found.Next() {
		var v known
		if e = found.Scan(&v.episode, &v.row.position, &v.row.locator, &v.row.attributes); e != nil {
			return e
		}
		rows = append(rows, v)
	}
	if e = found.Err(); e != nil {
		return e
	}
	batch := newCompanionBatch()
	for _, v := range rows {
		s := supplement{role: role, locator: v.row.locator}
		if json.Unmarshal([]byte(v.row.attributes), &s.attributes) != nil {
			return errCatalogue
		}
		id, e := declareSupplement(ctx, tx, batch, podcast, v.episode, source, generation, s)
		if e != nil {
			return e
		}
		if e = exactlyOne(tx.ExecContext(ctx, `UPDATE supplement_roles SET declaration_id=? WHERE podcast_id=? AND episode_key=? AND role=? AND position=?`, id, podcast, v.episode, role, v.row.position)); e != nil {
			return e
		}
	}
	return batch.retain(ctx, tx, podcast)
}
