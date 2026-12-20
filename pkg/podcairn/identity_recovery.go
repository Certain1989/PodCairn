package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

func independentlyCorroborated(m matchedEpisode, ep EpisodeEntry, source int64) bool {
	first := m.firstPublished.Time()
	return !first.IsZero() && first.Equal(ep.PubDate) && m.firstTitle != "" && m.firstTitle == ep.Title && corroborateCatalogue(m, ep, source) && validNewLocator(ep.EnclosureURL)
}

// The current singleton and immutable first identity are stronger evidence
// than a past operational contradiction. Retain all archive claims and
// baseline provenance. Keep any unrelated observations, including an
// unallocated GUID that cannot be associated with this episode.
func clearMatchedObservation(ctx context.Context, tx feedMutationQuery, podcast string, m matchedEpisode, ep EpisodeEntry, source int64, skip bool) error {
	return clearMatchedObservationState(ctx, tx, podcast, m, ep, source, skip, true)
}

// A capacity-rejected snapshot can resolve an existing identity conflict,
// but cannot change its accepted metadata or locator.
func clearMatchedObservationState(ctx context.Context, tx feedMutationQuery, podcast string, m matchedEpisode, ep EpisodeEntry, source int64, skip, acceptMetadata bool) error {
	var blocked bool
	if e := scanCatalogueRow(ctx, tx, `SELECT EXISTS(SELECT 1 FROM intents WHERE episode_id=? AND (kind!='repair' OR episodes.phase!='archived')) FROM episodes WHERE episode_id=?`, []any{m.id, m.id}, &blocked); e != nil {
		return e
	}
	if blocked {
		_, e := tx.ExecContext(ctx, `UPDATE episodes SET availability='present' WHERE episode_id=?`, m.id)
		return e
	}
	if _, e := tx.ExecContext(ctx, `DELETE FROM observations WHERE podcast_id=? AND episode_id=? AND ((kind='conflict' AND reason IN ('identity-conflict','identity-uncertain')) OR (kind='unresolved' AND reason='retained-historic-locator')) AND (identity_guid IS NULL OR EXISTS(SELECT 1 FROM episodes e WHERE e.episode_id=observations.episode_id AND (e.guid=observations.identity_guid OR EXISTS(SELECT 1 FROM publisher_identity_links l WHERE l.podcast_id=e.podcast_id AND l.episode_id=e.episode_id AND l.kind='guid' AND l.value=observations.identity_guid))))`, podcast, m.id); e != nil {
		return e
	}
	if m.errorCode != "identity-conflict" && m.errorCode != "identity-uncertain" {
		return nil
	}
	if m.phase == "archived" {
		// Clearing publisher disagreement does not change local file evidence.
		// In particular, do not erase an independently observed mismatch.
		return exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET availability='present',error_code=NULL WHERE episode_id=? AND phase='archived' AND error_code=?`, m.id, m.errorCode))
	}
	phase := "pending"
	if skip {
		phase = "skipped"
	}
	if !acceptMetadata {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET availability='present',phase=?,error_code=NULL WHERE episode_id=? AND phase IN ('held','skipped','pending') AND error_code=? AND final_sha256 IS NULL`, phase, m.id, m.errorCode))
	}
	return exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET availability='present',phase=?,error_code=NULL,current_locator=?,locator_source_generation=?,title=?,description=?,published=?,published_subms=?,advisory_length=coalesce(advisory_length,?) WHERE episode_id=? AND phase IN ('held','skipped','pending') AND error_code=? AND final_sha256 IS NULL`, phase, ep.EnclosureURL, source, ep.Title, ep.Description, dbTime(ep.PubDate), dbSubms(ep.PubDate), dbPositive(ep.EnclosureLength), m.id, m.errorCode))
}

// Use only internal constant aliases.
func locatorEligibilitySQL(episode, podcast string) string {

	return "((" + episode + ".locator_history_unknown=0 OR EXISTS(SELECT 1 FROM locator_revalidations l WHERE l.episode_id=" + episode + ".episode_id AND l.source_generation=" + podcast + ".source_generation AND l.generation=" + podcast + ".generation AND l.locator=" + episode + ".current_locator)) AND " + capacityEligibilitySQL(episode, podcast) + " AND " + publisherWorkEligibilitySQL(episode) + ")"
}

// Called only for a unique independently corroborated current item, in the
// transaction accepting that snapshot, rechecking its exact quiet scope,
// or separately proving an unchanged accepted locator in a capacity rejection.
func recordLocatorRevalidation(ctx context.Context, tx feedMutationQuery, m matchedEpisode, ep EpisodeEntry, source, generation int64) error {
	if _, e := tx.ExecContext(ctx, `INSERT INTO locator_revalidations(episode_id,source_generation,generation,locator) SELECT e.episode_id,?,?,? FROM episodes e WHERE e.episode_id=? AND e.locator_history_unknown=1 AND NOT EXISTS(SELECT 1 FROM intents i WHERE i.episode_id=e.episode_id) ON CONFLICT(episode_id) DO UPDATE SET source_generation=excluded.source_generation,generation=excluded.generation,locator=excluded.locator WHERE source_generation!=excluded.source_generation OR generation!=excluded.generation OR locator!=excluded.locator`, source, generation, ep.EnclosureURL, m.id); e != nil {
		return e
	}
	return nil
}

// Keep scans bounded by the actual per-subscription evidence budget, not an
// arbitrary number of historic rotations. A raw witness is immutable until
// the identity is resolved; its protected locators are retained separately.
func visitRawIdentity(ctx context.Context, tx *sql.Tx, podcast string, ep EpisodeEntry, visit func(int64, EpisodeEntry, string) bool) (int, error) {
	var guid any = ep.GUID
	if ep.IdentityKind == "locator" {
		guid = nil
	}
	rows, e := tx.QueryContext(ctx, `SELECT source_generation,private_data,reason FROM observations WHERE podcast_id=? AND episode_id IS NULL AND kind IN ('conflict','unresolved') AND identity_guid IS ? AND (identity_guid IS NOT NULL OR identity_locator=?) LIMIT ?`, podcast, guid, ep.EnclosureURL, maxObservationsPerPodcast+1)
	if e != nil {
		return 0, e
	}
	defer rows.Close()
	count, total := 0, int64(0)
	for rows.Next() {
		var gen int64
		var raw []byte
		var reason string
		if e = rows.Scan(&gen, &raw, &reason); e != nil {
			return count, e
		}
		count++
		total += int64(len(raw))
		if count > maxObservationsPerPodcast || len(raw) > maxPrivateObservation || total > 64<<20 {
			return count, errBudget
		}
		var item RSSItem
		if json.Unmarshal(raw, &item) != nil {
			return count, errCatalogue
		}
		old, e := observe(item)
		if e != nil {
			return count, e
		}
		if !visit(gen, old, reason) {
			break
		}
	}
	return count, rows.Err()
}

func conflictingIndependentEvidence(a, b EpisodeEntry) bool {
	return a.Title != "" && b.Title != "" && a.Title != b.Title || !a.PubDate.IsZero() && !b.PubDate.IsZero() && !a.PubDate.Equal(b.PubDate) || a.EnclosureLength > 0 && b.EnclosureLength > 0 && a.EnclosureLength != b.EnclosureLength
}

// A complete witness covers later missing fields, but a newly supplied
// positive length is evidence and must be retained. GUID-less evidence is
// scoped to its exact locator and source generation.
func rawIdentityWitness(ctx context.Context, tx *sql.Tx, podcast string, source int64, item RSSItem) (int, bool, error) {
	ep, e := observe(item)
	if e != nil {
		return 0, false, e
	}
	covered := false
	count, e := visitRawIdentity(ctx, tx, podcast, ep, func(gen int64, old EpisodeEntry, reason string) bool {
		if reason == "historical-ambiguity-overflow" {
			covered = true
			return false
		}
		if ep.IdentityKind == "locator" && gen != source || conflictingIndependentEvidence(old, ep) {
			return true
		}
		if (old.Title != "" || ep.Title == "") && (!old.PubDate.IsZero() || ep.PubDate.IsZero()) && (old.EnclosureLength > 0 || ep.EnclosureLength == 0) {
			// An incomplete witness covers another incomplete observation only
			// within its original exact locator and source, not a rotation.
			covered = old.Title != "" && !old.PubDate.IsZero() || gen == source && old.EnclosureURL == ep.EnclosureURL
		}
		return !covered
	})
	return count, covered, e
}

// No allocated identity exists yet. Require positive current independent
// evidence and agreement with retained witnesses. An incomplete earlier GUID
// witness can be completed only at the same exact locator/source and with a
// matching known independent field. GUID-less identity still requires both.
func corroborateUnallocated(ctx context.Context, tx *sql.Tx, podcast string, ep EpisodeEntry, source int64) (bool, error) {
	if ep.Title == "" || ep.PubDate.IsZero() || !validNewLocator(ep.EnclosureURL) {
		return false, nil
	}
	agrees := true
	count, e := visitRawIdentity(ctx, tx, podcast, ep, func(gen int64, old EpisodeEntry, reason string) bool {
		agrees = reason != "historical-ambiguity-overflow" && !conflictingIndependentEvidence(old, ep)
		if ep.IdentityKind == "locator" {
			agrees = agrees && gen == source && old.EnclosureURL == ep.EnclosureURL && old.Title != "" && !old.PubDate.IsZero()
		} else if old.Title == "" || old.PubDate.IsZero() {
			agrees = agrees && gen == source && old.EnclosureURL == ep.EnclosureURL && (old.Title != "" || !old.PubDate.IsZero())
		}
		return agrees
	})
	return e == nil && agrees && count > 0, e
}

// The compact tier retains one fixed-size record per distinct unresolved
// identity, not per attempt. Growth is governed by the catalogue transaction's
// checked disk reservation and SQLite's actual storage availability, not a
// lifetime count of unresolved identities. A stricter admission failure can
// be injected for recovery qualification without manufacturing a production
// archive-size limit. The override can only refuse new reservations.
type compactIdentityLimitKey struct{}

func compactIdentity(guid, locator string, guidless bool) string {
	key := "guid\x00" + guid
	if guidless {
		key = "locator\x00" + locator
	}
	return catalogueDigest([]byte(key))
}

// Each independently known field is retained separately. Incomplete witnesses
// are not contradictions, but may be completed only within their exact scope.
type compactWitness struct {
	title, date, partialLocator string
	length, partialSource       int64
	// Source of an actually complete witness, not a combination of
	// individually incomplete observations. Partial scope is separate.
	source    sql.NullInt64
	ambiguous bool
}

func witnessDigest(value string) string {
	if value == "" {
		return ""
	}
	return catalogueDigest([]byte(value))
}

func currentWitness(ep EpisodeEntry, source int64) compactWitness {
	w := compactWitness{title: witnessDigest(ep.Title), length: ep.EnclosureLength}
	if !ep.PubDate.IsZero() {
		w.date = witnessDigest(ep.PubDate.UTC().Format(time.RFC3339Nano))
	}
	if w.title == "" || w.date == "" {
		w.partialLocator = witnessDigest(ep.EnclosureURL)
		w.partialSource = source
		// Neither field known (or incomplete GUID-less identity) cannot
		// establish the independent historical corroboration required.
		w.ambiguous = w.partialLocator == "" || (w.title == "" && w.date == "") || ep.IdentityKind == "locator"
	} else {
		w.source = sql.NullInt64{Int64: source, Valid: true}
	}
	return w
}
func loadCompactWitness(ctx context.Context, tx *sql.Tx, podcast, key string) (compactWitness, error) {
	var w compactWitness
	e := tx.QueryRowContext(ctx, `SELECT title_sha256,published_sha256,partial_locator_sha256,advisory_length,source_generation,partial_source_generation,ambiguous FROM identity_overflow WHERE podcast_id=? AND identity_sha256=?`, podcast, key).Scan(&w.title, &w.date, &w.partialLocator, &w.length, &w.source, &w.partialSource, &w.ambiguous)
	return w, e
}
func knownDigestConflict(a, b string) bool { return a != "" && b != "" && a != b }
func (w compactWitness) scopeSource() int64 {
	if w.source.Valid {
		return w.source.Int64
	}
	return w.partialSource
}
func (w compactWitness) conflicts(next compactWitness, guidless bool) bool {
	return knownDigestConflict(w.title, next.title) || knownDigestConflict(w.date, next.date) || (w.length > 0 && next.length > 0 && w.length != next.length) || (guidless && w.scopeSource() != next.scopeSource())
}
func rememberUnallocatedOverflow(ctx context.Context, tx *sql.Tx, podcast string, source int64, item RSSItem, budget *observationBudget) error {
	limit := -1
	if n, ok := ctx.Value(compactIdentityLimitKey{}).(int); ok && n >= 0 {
		limit = n
	}
	return rememberCompactIdentity(ctx, tx, podcast, source, item, budget, limit)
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
	next := currentWitness(ep, source)
	old, e := loadCompactWitness(ctx, tx, podcast, key)
	if e == sql.ErrNoRows {
		if limit >= 0 && !budget.compactLoaded {
			if e = tx.QueryRowContext(ctx, `SELECT count(*) FROM identity_overflow WHERE podcast_id=?`, podcast).Scan(&budget.compactCount); e != nil {
				return e
			}
			budget.compactLoaded = true
		}
		if limit >= 0 && budget.compactCount >= limit {
			return errIdentityCapacity
		}
		_, e = tx.ExecContext(ctx, `INSERT INTO identity_overflow(podcast_id,identity_sha256,title_sha256,published_sha256,partial_locator_sha256,advisory_length,source_generation,partial_source_generation,ambiguous) VALUES(?,?,?,?,?,?,?,?,?)`, podcast, key, next.title, next.date, next.partialLocator, next.length, next.source, next.partialSource, next.ambiguous)
		if e == nil && limit >= 0 {
			budget.compactCount++
		}
		return e
	}
	if e != nil {
		return e
	}
	if old.ambiguous {
		return nil
	}
	merged := old
	// A complete retained witness already covers omissions in a later
	// observation. Compare every supplied field first, including length,
	// but do not turn an omitted field into permanent ambiguity or add a
	// new partial-scope restriction to a complete witness. Keep any scope
	// restriction that was already necessary for older incomplete evidence.
	complete := old.source.Valid
	samePartialScope := old.partialLocator != "" && old.partialLocator == next.partialLocator && old.partialSource == next.partialSource
	coveredFields := (old.title != "" || next.title == "") && (old.date != "" || next.date == "") && (old.length > 0 || next.length == 0)
	coveredOmission := coveredFields && (complete || samePartialScope)
	merged.ambiguous = old.conflicts(next, ep.IdentityKind == "locator") || (!coveredOmission && (next.ambiguous || (old.partialLocator != "" && next.partialLocator != "" && !samePartialScope)))
	if merged.title == "" {
		merged.title = next.title
	}
	if merged.date == "" {
		merged.date = next.date
	}
	if merged.length == 0 {
		merged.length = next.length
	}
	if !coveredOmission && merged.partialLocator == "" {
		merged.partialLocator = next.partialLocator
		merged.partialSource = next.partialSource
	}
	if !merged.source.Valid && next.source.Valid {
		merged.source = next.source
	}
	if merged == old {
		return nil
	}
	_, e = tx.ExecContext(ctx, `UPDATE identity_overflow SET title_sha256=?,published_sha256=?,partial_locator_sha256=?,advisory_length=?,source_generation=?,partial_source_generation=?,ambiguous=? WHERE podcast_id=? AND identity_sha256=?`, merged.title, merged.date, merged.partialLocator, merged.length, merged.source, merged.partialSource, merged.ambiguous, podcast, key)
	return e
}
func unallocatedOverflow(ctx context.Context, tx *sql.Tx, podcast string, ep EpisodeEntry, source int64) (bool, error) {
	key := compactIdentity(ep.GUID, ep.EnclosureURL, ep.IdentityKind == "locator")
	old, e := loadCompactWitness(ctx, tx, podcast, key)
	if e == sql.ErrNoRows {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	next := currentWitness(ep, source)
	contradiction := old.conflicts(next, ep.IdentityKind == "locator")
	if contradiction && !old.ambiguous {
		if _, e = tx.ExecContext(ctx, `UPDATE identity_overflow SET ambiguous=1 WHERE podcast_id=? AND identity_sha256=?`, podcast, key); e != nil {
			return false, e
		}
	}
	scopeMismatch := old.partialLocator != "" && (old.partialLocator != witnessDigest(ep.EnclosureURL) || old.partialSource != source)
	return old.ambiguous || contradiction || scopeMismatch || next.title == "" || next.date == "" || !validNewLocator(ep.EnclosureURL), nil
}

// A conditional 304 or byte-identical fresh feed is still current evidence.
// A previous journal may have prevented identity clearance at snapshot commit.
// Do not manufacture a new generation or observation on such a quiet poll.
func reconcileQuietIdentity(ctx context.Context, c *catalogue, podcast string, scope feedScope, groups map[string][]catalogueObservation) error {

	var pending bool
	if e := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM episodes e WHERE e.podcast_id=? AND (e.locator_history_unknown=1 AND NOT EXISTS(SELECT 1 FROM locator_revalidations l JOIN podcasts p ON p.podcast_id=e.podcast_id WHERE l.episode_id=e.episode_id AND l.source_generation=p.source_generation AND l.generation=p.generation) OR e.error_code IN ('identity-conflict','identity-uncertain') OR EXISTS(SELECT 1 FROM observations o WHERE o.podcast_id=e.podcast_id AND o.episode_id=e.episode_id AND o.kind='conflict')) AND NOT EXISTS(SELECT 1 FROM intents i WHERE i.episode_id=e.episode_id AND (i.kind!='repair' OR e.phase!='archived')))`, podcast).Scan(&pending)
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
			rows, e := tx.QueryContext(ctx, `SELECT raw_item FROM accepted_items WHERE podcast_id=? ORDER BY item_ordinal LIMIT ?`, podcast, maxSupportedFeedItems+1)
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
				if len(raw) > maxAcceptedItem || total > maxAcceptedFeedBytes || len(feed.Channel.Items) >= maxSupportedFeedItems {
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
		f := p.filters
		filters := CompileSkipPatterns(f.SkipPatterns)
		order := make([]string, 0, len(groups))
		for key := range groups {
			order = append(order, key)
		}
		matches, competing, e := currentPublisherMatches(ctx, tx, podcast, groups, order)
		if e != nil {
			return e
		}
		for key, variants := range groups {
			if len(variants) != 1 {
				continue
			}
			ep := variants[0].ep
			found := matches[key]
			if len(found) != 1 || competing[found[0].id] > 1 || !independentlyCorroborated(found[0], ep, p.source) {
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
			skip := excludedByAcquisitionFilters(filters, f.DownloadAfter, ep.Title, ep.Description, ep.PubDate)
			if e = clearMatchedObservation(ctx, tx, podcast, m, ep, p.source, skip); e != nil {
				return e
			}
		}
		return nil
	})
}
