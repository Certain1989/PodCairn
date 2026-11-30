package podcairn

import (
	"context"
	"database/sql"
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
	if e := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM intents WHERE episode_id=?) FROM episodes WHERE episode_id=?`, m.id, m.id).Scan(&blocked); e != nil {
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
	return exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET availability='present',phase=?,error_code=NULL,current_locator=?,locator_source_generation=?,title=?,description=?,published=?,advisory_length=coalesce(advisory_length,?) WHERE episode_id=? AND phase IN ('held','skipped','pending') AND error_code=? AND final_sha256 IS NULL AND raw_sha256 IS NULL`, phase, ep.EnclosureURL, source, ep.Title, ep.Description, dbTime(ep.PubDate), dbPositive(ep.EnclosureLength), m.id, m.errorCode))
}

// Use only internal constant aliases. V2/V3 do not have the proof table.
func locatorEligibilitySQL(version int, episode, podcast string) string {
	if version < 4 {
		return episode + ".locator_history_unknown=0"
	}
	return "(" + episode + ".locator_history_unknown=0 OR EXISTS(SELECT 1 FROM locator_revalidations l WHERE l.episode_id=" + episode + ".episode_id AND l.source_generation=" + podcast + ".source_generation AND l.generation=" + podcast + ".generation AND l.locator=" + episode + ".current_locator))"
}

// Called only for a unique independently corroborated current item, in the
// transaction accepting that snapshot (or rechecking its exact quiet scope).
func recordLocatorRevalidation(ctx context.Context, tx *sql.Tx, m matchedEpisode, ep EpisodeEntry, source, generation int64) error {
	if _, e := tx.ExecContext(ctx, `INSERT INTO locator_revalidations SELECT e.episode_id,?,?,? FROM episodes e WHERE e.episode_id=? AND e.locator_history_unknown=1 AND NOT EXISTS(SELECT 1 FROM intents i WHERE i.episode_id=e.episode_id) ON CONFLICT(episode_id) DO UPDATE SET source_generation=excluded.source_generation,generation=excluded.generation,locator=excluded.locator WHERE source_generation!=excluded.source_generation OR generation!=excluded.generation OR locator!=excluded.locator`, source, generation, ep.EnclosureURL, m.id); e != nil {
		return e
	}
	return nil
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

// The compact tier retains one fixed-size record per distinct unresolved
// identity, not per attempt. Its separate finite cardinality prevents raw
// observation overflow from consuming unbounded storage. If even this tier
// fills, reject that snapshot transaction without losing accepted history.
// A later snapshot that resolves evidence or requires no new reservations can
// succeed. Resource exhaustion is not a permanent history-unknown flag.
const maxCompactIdentities = maxObservationsPerPodcast

func compactIdentity(guid, locator string, guidless bool) string {
	key := "guid\x00" + guid
	if guidless {
		key = "locator\x00" + locator
	}
	return catalogueDigest([]byte(key))
}

func compactEvidence(ep EpisodeEntry) (string, bool) {
	// Length is independently compared: an absent length is not a contradiction.
	raw, _ := json.Marshal([]string{ep.Title, ep.PubDate.UTC().Format(time.RFC3339Nano)})
	return catalogueDigest(raw), ep.Title != "" && !ep.PubDate.IsZero()
}

func rememberUnallocatedOverflow(ctx context.Context, tx *sql.Tx, podcast string, source int64, item RSSItem, budget *observationBudget) error {
	return rememberCompactIdentity(ctx, tx, podcast, source, item, budget, maxCompactIdentities)
}

func rememberCompactIdentity(ctx context.Context, tx *sql.Tx, podcast string, source int64, item RSSItem, budget *observationBudget, limit int) error {
	if item.GUID == "" && item.Enclosure.URL == "" {
		return nil
	}
	ep, e := observe(item)
	if e != nil {
		return e
	}
	key := compactIdentity(item.GUID, item.Enclosure.URL, item.GUID == "")
	evidence, sufficient := compactEvidence(ep)
	var exists bool
	if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM identity_overflow WHERE podcast_id=? AND identity_sha256=?)`, podcast, key).Scan(&exists); e != nil {
		return e
	}
	if !exists && !budget.compactLoaded {
		if e = tx.QueryRowContext(ctx, `SELECT count(*) FROM identity_overflow WHERE podcast_id=?`, podcast).Scan(&budget.compactCount); e != nil {
			return e
		}
		budget.compactLoaded = true
	}
	if !exists && budget.compactCount >= limit {
		return errBudget

	}
	if !exists {
		if _, e = tx.ExecContext(ctx, `INSERT INTO identity_overflow VALUES(?,?,?,?,?,?)`, podcast, key, evidence, ep.EnclosureLength, source, !sufficient); e != nil {
			return e
		}
		budget.compactCount++
	} else {
		// Missing fields in a later response are not positive contradictory
		// evidence. An initially insufficient record remains conservative.
		if _, e = tx.ExecContext(ctx, `UPDATE identity_overflow SET ambiguous=ambiguous OR (? AND evidence_sha256!=?) OR (advisory_length>0 AND ?>0 AND advisory_length!=?) OR (? AND source_generation!=?),advisory_length=max(advisory_length,?) WHERE podcast_id=? AND identity_sha256=? AND ambiguous=0 AND ((? AND evidence_sha256!=?) OR (?>0 AND advisory_length!=?) OR (? AND source_generation!=?))`, sufficient, evidence, ep.EnclosureLength, ep.EnclosureLength, item.GUID == "", source, ep.EnclosureLength, podcast, key, sufficient, evidence, ep.EnclosureLength, ep.EnclosureLength, item.GUID == "", source); e != nil {
			return e
		}
	}
	// The feed transaction independently retains private locators. Their GUID
	// role is recoverable by comparing the domain-separated compact identity.
	return nil
}

func unallocatedOverflow(ctx context.Context, tx *sql.Tx, podcast string, ep EpisodeEntry, source int64) (bool, error) {
	var evidence string
	var length, gen int64
	var ambiguous bool
	e := tx.QueryRowContext(ctx, `SELECT evidence_sha256,advisory_length,source_generation,ambiguous FROM identity_overflow WHERE podcast_id=? AND identity_sha256=?`, podcast, compactIdentity(ep.GUID, ep.EnclosureURL, ep.IdentityKind == "locator")).Scan(&evidence, &length, &gen, &ambiguous)
	if e == sql.ErrNoRows {
		return false, nil
	}
	if e != nil {
		return false, e
	}

	current, sufficient := compactEvidence(ep)
	contradiction := sufficient && current != evidence || (length > 0 && ep.EnclosureLength > 0 && length != ep.EnclosureLength) || (ep.IdentityKind == "locator" && gen != source)
	if contradiction && !ambiguous {
		// A contradictory singleton is evidence too; do not later forget it
		// just because the original variant becomes visible again.
		if _, e = tx.ExecContext(ctx, `UPDATE identity_overflow SET ambiguous=1 WHERE podcast_id=? AND identity_sha256=?`, podcast, compactIdentity(ep.GUID, ep.EnclosureURL, ep.IdentityKind == "locator")); e != nil {
			return false, e
		}
	}
	return ambiguous || contradiction || !sufficient || !validNewLocator(ep.EnclosureURL), nil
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
		return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM episodes e WHERE e.podcast_id=? AND (e.locator_history_unknown=1 AND NOT EXISTS(SELECT 1 FROM locator_revalidations l JOIN podcasts p ON p.podcast_id=e.podcast_id WHERE l.episode_id=e.episode_id AND l.source_generation=p.source_generation AND l.generation=p.generation) OR e.error_code IN ('identity-conflict','identity-uncertain') OR EXISTS(SELECT 1 FROM observations o WHERE o.podcast_id=e.podcast_id AND o.episode_id=e.episode_id AND o.kind='conflict')) AND NOT EXISTS(SELECT 1 FROM intents i WHERE i.episode_id=e.episode_id))`, podcast).Scan(&pending)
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
			if e = recordLocatorRevalidation(ctx, tx, m, ep, p.source, p.generation); e != nil {
				return e
			}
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
