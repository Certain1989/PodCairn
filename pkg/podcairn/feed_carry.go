package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
)

// One new episode must not cost as much as the whole podcast. Most of the
// work of accepting a feed is recording what each item declares: pictures,
// chapters, transcripts, notes. For an item that is identical to the one in the
// accepted snapshot the result is known: the same rows, carried over to the
// next generation. carriedItems finds these items, carry moves their rows with
// a few statements for all of them together.
//
// This holds only for rows that this program wrote itself, because another
// version may read more from the same item. The first change of a feed after a
// start therefore records every item again.
type carriedItems struct {
	items    map[string]bool // digests of the accepted items
	episodes map[string]bool // whose declarations are complete at that generation
	ids      []string        // to carry over
}

func acceptedItemDigest(item RSSItem) (string, error) {
	raw, e := json.Marshal(item)
	return catalogueDigest(raw), e
}

// loadCarriedItems reads the accepted snapshot in pages, outside of the
// transaction. The scope ties it to the generation that the caller replaces.
func loadCarriedItems(ctx context.Context, c *catalogue, podcast string, scope feedScope) (*carriedItems, error) {
	if known, ok := c.recordedFeeds.Load(podcast); !ok || known != scope.source {
		return nil, nil
	}
	v := &carriedItems{items: make(map[string]bool), episodes: make(map[string]bool)}
	for last, more := int64(-1), true; more; {
		if e := c.read(ctx, func(q *sql.Conn) error {
			p, e := loadFeedControl(ctx, q, podcast)
			if e != nil {
				return e
			}
			if !p.accepted(scope) {
				v = nil
				return nil
			}
			rows, e := q.QueryContext(ctx, `SELECT item_ordinal,raw_item FROM accepted_items WHERE podcast_id=? AND item_ordinal>? ORDER BY item_ordinal LIMIT 500`, podcast, last)
			if e != nil {
				return e
			}
			defer rows.Close()
			more = false
			for rows.Next() {
				var raw sql.RawBytes
				if e = rows.Scan(&last, &raw); e != nil {
					return e
				}
				v.items[catalogueDigest(raw)] = true
				more = true
			}
			return rows.Err()
		}); e != nil {
			return nil, e
		}
		if v == nil {
			return nil, nil
		}
	}
	return v, nil
}

// admit narrows the episodes to those whose declarations were recorded with the
// accepted snapshot and depend on nothing but their item. Unresolved evidence
// and additional recordings are always recorded again.
func (v *carriedItems) admit(ctx context.Context, tx *sql.Tx, podcast string, p feedControl) error {
	if v == nil {
		return nil
	}
	ids, e := companionIDs(ctx, tx, `SELECT r.episode_key FROM artwork_roles r WHERE r.podcast_id=?1 AND r.episode_key!='' AND r.role='itunes' AND r.source_generation=?2 AND r.last_generation=?3
 AND NOT EXISTS(SELECT 1 FROM companion_overflow o WHERE o.podcast_id=?1 AND o.episode_id=r.episode_key)
 AND NOT EXISTS(SELECT 1 FROM observations o WHERE o.podcast_id=?1 AND o.episode_id=r.episode_key)
 AND NOT EXISTS(SELECT 1 FROM supplement_roles s WHERE s.podcast_id=?1 AND s.episode_key=r.episode_key AND s.role IN ('alternate','replacement'))`, podcast, p.source, p.generation)
	for _, id := range ids {
		v.episodes[id] = true
	}
	return e
}

// take reports whether the declarations of this episode are carried over.
func (v *carriedItems) take(m matchedEpisode, item RSSItem) (bool, error) {
	if v == nil || m.errorCode != "" || !v.episodes[m.id] || item.CompanionOverflow {
		return false, nil
	}
	digest, e := acceptedItemDigest(item)
	if e != nil || !v.items[digest] {
		return false, e
	}
	v.ids = append(v.ids, m.id)
	return true, nil
}

// The images of notes and people belong to the show, whichever episode names
// them. A picture of a chapter file belongs to one version of it: those of the
// current version are declared again, those of older ones are not.
const carriedDeclarationsSQL = `SELECT d.declaration_id FROM companion_declarations d WHERE d.podcast_id=?1 AND d.source_generation=?2 AND d.generation=?3 AND d.parent_id IS NULL
 AND (d.episode_id IN (SELECT value FROM json_each(?5)) OR d.declaration_id IN (SELECT s.declaration_id FROM supplement_roles s WHERE s.podcast_id=?1 AND s.episode_key IN (SELECT value FROM json_each(?5))))`

func (v *carriedItems) carry(ctx context.Context, tx *sql.Tx, podcast string, p feedControl) error {
	if v == nil || len(v.ids) == 0 {
		return nil
	}
	ids, e := json.Marshal(v.ids)
	if e != nil {
		return e
	}
	declared, e := companionIDs(ctx, tx, carriedDeclarationsSQL, podcast, p.source, p.generation, p.generation+1, string(ids))
	if e != nil {
		return e
	}
	list, e := json.Marshal(declared)
	if e != nil {
		return e
	}
	const (
		// Texts in the feed itself, which have no declaration.
		texts = `SELECT t.asset_id FROM companion_assets t WHERE t.podcast_id=?1 AND t.episode_id IN (SELECT value FROM json_each(?5)) AND t.source_generation=?2 AND t.generation=?4 AND t.parent_id IS NULL AND t.recognition_key IS NOT NULL`
		files = `SELECT d.current_id FROM companion_declarations d WHERE d.podcast_id=?1 AND d.kind='chapters' AND d.current_id IS NOT NULL AND d.declaration_id IN (SELECT value FROM json_each(?6))`
	)
	for _, query := range []string{
		`UPDATE companion_assets SET generation=?4 WHERE podcast_id=?1 AND episode_id IN (SELECT value FROM json_each(?5)) AND source_generation=?2 AND generation=?3 AND recognition_key IS NOT NULL AND length(?6)>0`,
		`UPDATE companion_assets SET source_generation=?2,generation=?4 WHERE podcast_id=?1 AND parent_id IN (` + texts + `) AND length(?6)>0 AND ?3>=0`,
		`UPDATE companion_declarations SET generation=?4 WHERE podcast_id=?1 AND source_generation=?2 AND generation=?3 AND parent_id IN (` + texts + `) AND length(?6)>0`,
		`UPDATE companion_declarations SET generation=?4 WHERE podcast_id=?1 AND source_generation=?2 AND parent_id IN (` + files + `) AND length(?5)>0 AND ?3>=0`,
		`UPDATE companion_assets SET generation=?4 WHERE podcast_id=?1 AND source_generation=?2 AND state='pending' AND parent_id IN (` + files + `) AND length(?5)>0 AND ?3>=0`,
		`UPDATE companion_declarations SET generation=?4 WHERE declaration_id IN (SELECT value FROM json_each(?6)) AND podcast_id=?1 AND ?2>=0 AND ?3>=0 AND length(?5)>0`,
		`UPDATE companion_assets SET source_generation=?2,generation=?4 WHERE asset_id IN (SELECT value FROM json_each(?6)) AND podcast_id=?1 AND state='pending' AND ?3>=0 AND length(?5)>0`,
		// As recordArtworkRole: what an app gets today is the fallback for a
		// later version of the picture that turns out to be unusable.
		`WITH shown AS MATERIALIZED (SELECT r.rowid AS row,CASE WHEN r.declaration_id IS NOT NULL THEN a.asset_id END AS asset,` + artworkPresentationGenerationSQL + ` AS generation FROM json_each(?5) u CROSS JOIN (SELECT 'itunes' AS role UNION ALL SELECT 'media') k` + currentArtworkJoin("?1", "u.value") + ` WHERE +r.source_generation=?2 AND +r.last_generation=?3)
 UPDATE artwork_roles SET last_generation=?4,fallback_asset_id=coalesce(shown.asset,fallback_asset_id),fallback_generation=CASE WHEN shown.asset IS NULL THEN fallback_generation ELSE shown.generation END FROM shown WHERE artwork_roles.rowid=shown.row AND length(?6)>0`,
	} {
		if _, e = tx.ExecContext(ctx, query, podcast, p.source, p.generation, p.generation+1, string(ids), string(list)); e != nil {
			return e
		}
	}
	return nil
}
