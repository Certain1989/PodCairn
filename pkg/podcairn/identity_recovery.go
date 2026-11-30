package podcairn

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"time"
)

func independentlyCorroborated(m matchedEpisode, ep EpisodeEntry, source int64) bool {
	first, e := time.Parse(time.RFC3339Nano, m.firstPublished)
	return e == nil && !first.IsZero() && first.Equal(ep.PubDate) && m.firstTitle != "" && m.firstTitle == ep.Title && corroborateCatalogue(m, ep, source) && validNewLocator(ep.EnclosureURL)
}

// The current singleton and immutable first identity are stronger evidence
// than a past operational contradiction. Retain all archive claims and
// baseline provenance. Keep any unrelated observations, including an
// unallocated GUID that cannot be associated with this episode.
func clearMatchedObservation(ctx context.Context, tx *sql.Tx, podcast string, m matchedEpisode, ep EpisodeEntry, source int64, skip bool) error {
	var blocked bool
	if e := tx.QueryRowContext(ctx, `SELECT locator_history_unknown OR EXISTS(SELECT 1 FROM intents WHERE episode_id=?) FROM episodes WHERE episode_id=?`, m.id, m.id).Scan(&blocked); e != nil {
		return e
	}
	if blocked {
		_, e := tx.ExecContext(ctx, `UPDATE episodes SET availability='present' WHERE episode_id=?`, m.id)
		return e
	}
	deleted, e := tx.ExecContext(ctx, `DELETE FROM observations WHERE podcast_id=? AND episode_id=? AND ((kind='conflict' AND reason IN ('identity-conflict','identity-uncertain')) OR (kind='unresolved' AND reason='retained-historic-locator')) AND (identity_guid IS NULL OR EXISTS(SELECT 1 FROM episodes e WHERE e.episode_id=observations.episode_id AND e.guid=observations.identity_guid))`, podcast, m.id)
	if e != nil {
		return e
	}
	n, e := deleted.RowsAffected()
	if e != nil {
		return e
	}
	if m.errorCode != "identity-conflict" && m.errorCode != "identity-uncertain" {
		if n > 0 && m.phase == "archived" {
			_, e = tx.ExecContext(ctx, `UPDATE episodes SET verification_status='unknown' WHERE episode_id=?`, m.id)
			return e
		}
		return nil
	}
	if m.phase == "archived" {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET availability='present',error_code=NULL,verification_status='unknown' WHERE episode_id=? AND phase='archived' AND error_code=?`, m.id, m.errorCode))
	}
	phase := "pending"
	if skip {
		phase = "skipped"
	}
	return exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET availability='present',phase=?,error_code=NULL,current_locator=?,locator_source_generation=?,title=?,description=?,published=?,advisory_length=coalesce(advisory_length,?) WHERE episode_id=? AND phase IN ('held','skipped','pending') AND error_code=? AND final_sha256 IS NULL AND raw_sha256 IS NULL AND locator_history_unknown=0`, phase, ep.EnclosureURL, source, ep.Title, ep.Description, dbTime(ep.PubDate), dbPositive(ep.EnclosureLength), m.id, m.errorCode))
}

// No allocated identity exists yet. Require every retained independent
// observation to agree on first title and date; a previous GUID collision
// between different episodes cannot be resolved just by the disappearance
// of one variant. This also allows corrected enclosure-only conflicts.
func corroborateUnallocated(ctx context.Context, tx *sql.Tx, podcast string, ep EpisodeEntry, source int64) (bool, error) {
	var guid any = ep.GUID
	if ep.IdentityKind == "locator" {
		guid = nil
	}
	rows, e := tx.QueryContext(ctx, `SELECT source_generation,private_data,reason FROM observations WHERE podcast_id=? AND episode_id IS NULL AND kind IN ('conflict','unresolved') AND identity_guid IS ? AND (identity_guid IS NOT NULL OR identity_locator=?) LIMIT 65`, podcast, guid, ep.EnclosureURL)
	if e != nil {
		return false, e
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var gen int64
		var raw []byte
		var reason string
		if e = rows.Scan(&gen, &raw, &reason); e != nil {
			return false, e
		}
		count++
		if count > 64 || len(raw) > maxPrivateObservation || reason == "historical-ambiguity-overflow" {
			return false, nil
		}
		var item RSSItem
		if json.Unmarshal(raw, &item) != nil {
			return false, errCatalogue
		}
		old, e := observe(item)
		if e != nil || old.Title == "" || old.Title != ep.Title || old.PubDate.IsZero() || !old.PubDate.Equal(ep.PubDate) || old.EnclosureLength > 0 && ep.EnclosureLength > 0 && old.EnclosureLength != ep.EnclosureLength {
			return false, nil
		}
		if ep.IdentityKind == "locator" && (gen != source || old.EnclosureURL != ep.EnclosureURL) {
			return false, nil
		}
	}
	if e = rows.Err(); e != nil {
		return false, e
	}
	return count > 0 && validNewLocator(ep.EnclosureURL), nil
}

// A fixed 16-bit bucket is a conservative summary of unallocated identities
// whose complete contradiction evidence could not fit. Collisions may hold
// another unallocated identity, never authorize one. Allocated episode IDs
// and unrelated buckets remain usable. This is not a cache or a TTL.
func identityBucket(guid, locator string, guidless bool) int {
	key := "guid\x00" + guid
	if guidless {
		key = "locator\x00" + locator
	}
	h := sha256.Sum256([]byte(key))
	return int(binary.BigEndian.Uint16(h[:2]))
}
func rememberUnallocatedOverflow(ctx context.Context, tx *sql.Tx, podcast string, item RSSItem) error {
	if item.GUID == "" && item.Enclosure.URL == "" {
		return nil
	}
	if _, e := tx.ExecContext(ctx, `INSERT INTO identity_overflow VALUES(?,?) ON CONFLICT DO NOTHING`, podcast, identityBucket(item.GUID, item.Enclosure.URL, item.GUID == "")); e != nil {
		return e
	}
	// The full historic GUID role may no longer be present in observations.
	// Never use incomplete context for descriptive metadata.
	return restrictMediaContext(ctx, tx, podcast, "locator-capacity")
}
func unallocatedOverflow(ctx context.Context, tx *sql.Tx, podcast, guid, locator string, guidless bool) (bool, error) {
	var blocked bool
	e := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM identity_overflow WHERE podcast_id=? AND bucket=?)`, podcast, identityBucket(guid, locator, guidless)).Scan(&blocked)
	return blocked, e
}

// A conditional 304 or byte-identical fresh feed is still current evidence.
// A previous journal may have prevented identity clearance at snapshot commit.
// Do not manufacture a new generation or observation on such a quiet poll.
func reconcileQuietIdentity(ctx context.Context, c *catalogue, podcast string, scope feedScope, groups map[string][]catalogueObservation) error {
	if c.version < 4 {
		return nil
	}
	var pending bool
	if e := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM episodes e WHERE e.podcast_id=? AND e.locator_history_unknown=0 AND (e.error_code IN ('identity-conflict','identity-uncertain') OR EXISTS(SELECT 1 FROM observations o WHERE o.podcast_id=e.podcast_id AND o.episode_id=e.episode_id AND o.kind='conflict')) AND NOT EXISTS(SELECT 1 FROM intents i WHERE i.episode_id=e.episode_id))`, podcast).Scan(&pending)
	}); e != nil || !pending {
		return e
	}
	return c.write(ctx, func(tx *sql.Tx) error {
		p, e := loadFeedControl(ctx, tx, podcast)
		if e != nil {
			return e
		}
		if !p.current(scope) || !p.accepted(scope) {
			return errAcquisitionHeld
		}
		if groups == nil {
			rows, e := tx.QueryContext(ctx, `SELECT raw_item FROM accepted_items WHERE podcast_id=? ORDER BY item_ordinal LIMIT ?`, podcast, maxFeedItems+1)
			if e != nil {
				return e
			}
			defer rows.Close()
			feed := &RSSFeed{}
			total := 0
			for rows.Next() {
				var raw []byte
				if e = rows.Scan(&raw); e != nil {
					return e
				}
				total += len(raw)
				if len(raw) > maxPrivateObservation || total > 4*maxFeedSize || len(feed.Channel.Items) >= maxFeedItems {
					return errBudget
				}
				var item RSSItem
				if json.Unmarshal(raw, &item) != nil {
					return errCatalogue
				}
				feed.Channel.Items = append(feed.Channel.Items, item)
			}
			if e = rows.Err(); e != nil {
				return e
			}
			if e = rows.Close(); e != nil {
				return e
			}
			groups, _, _, e = validatedFeedObservations(feed)
			if e != nil {
				return e
			}
		}
		f, e := decodeCatalogueFilters(p.filters)
		if e != nil {
			return e
		}
		filters := CompileSkipPatterns(f.SkipPatterns)
		for _, variants := range groups {
			if len(variants) != 1 {
				continue
			}
			ep := variants[0].ep
			found, e := lookupFeedIdentity(ctx, tx, podcast, ep)
			if e != nil {
				return e
			}
			if len(found) != 1 || !independentlyCorroborated(found[0], ep, p.source) {
				continue
			}
			m := found[0]
			var conflict bool
			if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM observations WHERE podcast_id=? AND episode_id=? AND kind='conflict')`, podcast, m.id).Scan(&conflict); e != nil {
				return e
			}
			if !conflict && m.errorCode != "identity-conflict" && m.errorCode != "identity-uncertain" {
				continue
			}
			skip := MatchesSkipPattern(filters, ep.Title, ep.Description) || (f.DownloadAfter != nil && !ep.PubDate.IsZero() && ep.PubDate.Before(*f.DownloadAfter))
			if e = clearMatchedObservation(ctx, tx, podcast, m, ep, p.source, skip); e != nil {
				return e
			}
		}
		return nil
	})
}
