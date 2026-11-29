package podstash

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"slices"
	"time"
)

// The accepted scope includes both requested and final resource and the
// source/auth generation. Until scoped conditional transport is enabled,
// production callers always fetch unconditionally and reject 304 responses.
const feedRepresentation = "rss-v1"
const maxPrivateObservation = 128 << 10
const maxObservationsPerPodcast = 200000

type feedScope struct {
	requested, effective string
	source, generation   int64
	validators           FeedValidators
}
type catalogueFilters struct {
	Version       int        `json:"version"`
	SkipPatterns  []string   `json:"skip_patterns,omitempty"`
	DownloadAfter *time.Time `json:"download_after,omitempty"`
}

func decodeCatalogueFilters(raw string) (catalogueFilters, error) {
	var f catalogueFilters
	if len(raw) > 65536 || json.Unmarshal([]byte(raw), &f) != nil || f.Version != 1 || len(f.SkipPatterns) > maxFilterCount {
		return f, errSettings
	}
	for _, p := range f.SkipPatterns {
		if len(p) > maxFilterBytes {
			return f, errSettings
		}
	}
	return f, nil
}
func dbTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC().Format(time.RFC3339Nano)
}
func dbPositive(v int64) any {
	if v <= 0 {
		return nil
	}
	return v
}
func dbText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

type feedControl struct {
	source, generation, next                                                                                            int64
	acceptedSource, acceptedGeneration                                                                                  sql.NullInt64
	locator, filters, hash, requested, effective, representation, etag, lastModified, title, author, description, image string
	paused, metadataUnknown, indexUnknown                                                                               bool
	held                                                                                                                string
}

func loadFeedControl(ctx context.Context, q catalogueQuery, id string) (feedControl, error) {
	var p feedControl
	e := q.QueryRowContext(ctx, `SELECT source_generation,generation,next_ordinal,accepted_source_generation,accepted_generation,source_url,filters,coalesce(snapshot_sha256,''),coalesce(validator_requested,''),coalesce(validator_effective,''),coalesce(validator_representation,''),coalesce(etag,''),coalesce(last_modified,''),title,author,description,image_url,paused,metadata_history_unknown,index_history_unknown,coalesce(held_reason,'') FROM podcasts WHERE podcast_id=?`, id).Scan(&p.source, &p.generation, &p.next, &p.acceptedSource, &p.acceptedGeneration, &p.locator, &p.filters, &p.hash, &p.requested, &p.effective, &p.representation, &p.etag, &p.lastModified, &p.title, &p.author, &p.description, &p.image, &p.paused, &p.metadataUnknown, &p.indexUnknown, &p.held)
	return p, e
}
func (p feedControl) current(s feedScope) bool {
	return !p.paused && p.held == "" && p.source == s.source && p.generation == s.generation && p.locator == s.requested
}
func (p feedControl) accepted(s feedScope) bool {
	return p.acceptedSource.Valid && p.acceptedGeneration.Valid && p.acceptedSource.Int64 == s.source && p.acceptedGeneration.Int64 == s.generation && p.requested == s.requested && p.effective == s.effective && p.representation == feedRepresentation && p.hash != ""
}

type catalogueObservation struct {
	ep       EpisodeEntry
	item     RSSItem
	position int
}

func validatedFeedObservations(feed *RSSFeed) (map[string][]catalogueObservation, []string, string, error) {
	if feed == nil || len(feed.Channel.Items) > maxFeedItems {
		return nil, nil, "", errXMLBounds
	}
	// Hash only the accepted representation, not mutable LastBuildDate or
	// validator churn. Preserve exact item order for stable ordinal ties.
	snapshot := struct {
		Title, Author, Description, Image, ITunesImage string
		Items                                          []RSSItem
	}{feed.Channel.Title, feed.Channel.Author(), feed.Channel.Description, feed.Channel.Image.URL, feed.Channel.ITunesImage, feed.Channel.Items}
	raw, e := json.Marshal(snapshot)
	if e != nil || len(raw) > 4*maxFeedSize {
		return nil, nil, "", errXMLBounds
	}
	groups := map[string][]catalogueObservation{}
	var order []string
	for i, item := range feed.Channel.Items {
		ep, e := observe(item)
		if e != nil {
			return nil, nil, "", e
		}
		if len(ep.GUID) > maxLocatorBytes || len(ep.EnclosureURL) > maxLocatorBytes {
			return nil, nil, "", errXMLBounds
		}
		key := identityKey(ep)
		if ep.GUID == "" {
			key = "missing\x00" + catalogueDigest([]byte(item.Title+"\x00"+item.PubDate+"\x00"+item.Description))
		}
		if len(groups[key]) == 0 {
			order = append(order, key)
		}
		if !slices.ContainsFunc(groups[key], func(v catalogueObservation) bool { return v.item == item }) {
			if len(groups[key]) >= 8 {
				return nil, nil, "", errXMLBounds
			}
			groups[key] = append(groups[key], catalogueObservation{ep, item, i})
		}
	}
	return groups, order, catalogueDigest(raw), nil
}

// Reuse identical observation records, including unresolved GUID-less items.
// Every conflict retains the exact private observation; a cap failure rolls
// back the entire feed rather than acknowledging an incomplete snapshot.
func insertFeedObservation(ctx context.Context, tx *sql.Tx, podcast, episode string, source int64, kind, reason string, item any) error {
	data, e := json.Marshal(item)
	if e != nil || len(data) > maxPrivateObservation {
		return errXMLBounds
	}
	fingerprint := catalogueDigest(append([]byte(kind+"\x00"+reason+"\x00"), data...))
	var exists bool
	if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM observations WHERE podcast_id=? AND source_generation=? AND fingerprint=?)`, podcast, source, fingerprint).Scan(&exists); e != nil {
		return e
	}
	if exists {
		return nil
	}
	var n int
	if e = tx.QueryRowContext(ctx, `SELECT count(*) FROM observations WHERE podcast_id=?`, podcast).Scan(&n); e != nil {
		return e
	}
	if n >= maxObservationsPerPodcast {
		return errBudget
	}
	id, e := randomName("")
	if e != nil {
		return e
	}
	var guid, locator any
	if v, ok := item.(RSSItem); ok {
		guid, locator = dbText(v.GUID), dbText(v.Enclosure.URL)
	}
	_, e = tx.ExecContext(ctx, `INSERT INTO observations(observation_id,podcast_id,episode_id,source_generation,kind,fingerprint,private_data,reason,identity_guid,identity_locator) VALUES(?,?,?,?,?,?,?,?,?,?)`, id, podcast, dbText(episode), source, kind, fingerprint, data, reason, guid, locator)
	return e
}

type matchedEpisode struct {
	id, phase, kind, firstTitle, firstLocator, currentLocator, firstPublished, errorCode string
	length                                                                               int64
	source                                                                               sql.NullInt64
	legacyUnknown                                                                        bool
}

func lookupFeedIdentity(ctx context.Context, tx *sql.Tx, podcast string, ep EpisodeEntry) ([]matchedEpisode, error) {
	// Historical ambiguous GUID and raw locators stay reserved through
	// migration. Matching legacy rows can never silently rebind archived data.
	query := `SELECT episode_id,phase,identity_kind,first_title,coalesce(exact_locator,''),coalesce(current_locator,''),coalesce(first_published,''),coalesce(advisory_length,0),locator_source_generation,coalesce(error_code,''),locator_history_unknown FROM episodes WHERE podcast_id=? AND `
	var args []any
	if ep.IdentityKind == "guid" {
		query += `((identity_kind='guid' AND guid=?) OR (identity_kind='legacy' AND (exact_locator=? OR EXISTS(SELECT 1 FROM legacy_rows l WHERE l.episode_id=episodes.episode_id AND l.podcast_id=episodes.podcast_id AND l.raw_guid=?))))`
		args = []any{podcast, ep.GUID, ep.EnclosureURL, ep.GUID}
	} else {
		query += `identity_kind IN ('guidless','legacy') AND exact_locator=?`
		args = []any{podcast, ep.EnclosureURL}
	}
	query += ` LIMIT 9`
	rows, e := tx.QueryContext(ctx, query, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var found []matchedEpisode
	for rows.Next() {
		var m matchedEpisode
		if e = rows.Scan(&m.id, &m.phase, &m.kind, &m.firstTitle, &m.firstLocator, &m.currentLocator, &m.firstPublished, &m.length, &m.source, &m.errorCode, &m.legacyUnknown); e != nil {
			return nil, e
		}
		found = append(found, m)
	}
	return found, rows.Err()
}
func corroborateCatalogue(m matchedEpisode, ep EpisodeEntry, source int64) bool {
	// Legacy provenance must be resolved by the migration-specific matcher,
	// not by treating a URL-shaped fallback GUID as a real upstream GUID.
	if m.kind == "legacy" {
		return false
	}
	date, _ := time.Parse(time.RFC3339Nano, m.firstPublished)
	if !date.IsZero() && !ep.PubDate.IsZero() && !date.Equal(ep.PubDate) || m.length > 0 && ep.EnclosureLength > 0 && m.length != ep.EnclosureLength {
		return false
	}
	independent := !date.IsZero() && date.Equal(ep.PubDate) && m.firstTitle != "" && m.firstTitle == ep.Title
	if m.kind == "guidless" {
		return independent && m.firstLocator == ep.EnclosureURL && m.source.Valid && m.source.Int64 == source
	}
	if m.currentLocator == ep.EnclosureURL && ep.EnclosureURL != "" && m.source.Valid && m.source.Int64 == source {
		return true
	}
	return independent
}
func holdMatchedObservation(ctx context.Context, tx *sql.Tx, podcast string, source int64, found []matchedEpisode, variants []catalogueObservation, reason string) error {
	for _, m := range found {
		if _, e := tx.ExecContext(ctx, `UPDATE episodes SET phase=CASE WHEN phase='archived' THEN phase ELSE 'held' END,error_code=coalesce(error_code,?),availability='present' WHERE episode_id=? AND phase NOT IN ('acquiring','prepared')`, reason, m.id); e != nil {
			return e
		}
	}
	var episode string
	if len(found) == 1 {
		episode = found[0].id
	}
	for _, v := range variants {
		if e := insertFeedObservation(ctx, tx, podcast, episode, source, "conflict", reason, v.item); e != nil {
			return e
		}
	}
	return nil
}

// All accepted observations, pending identities, scope and generation change
// in one transaction. This function does not perform network or filesystem
// work. Caller serializes control and publication for this podcast.
func mergeCatalogueFeed(ctx context.Context, c *catalogue, podcast string, scope feedScope, feed *RSSFeed) error {
	if !validNewLocator(scope.requested) || !validNewLocator(scope.effective) {
		return errOutboundPolicy
	}
	groups, order, hash, e := validatedFeedObservations(feed)
	if e != nil {
		return e
	}
	var before feedControl
	e = c.read(ctx, func(conn *sql.Conn) error { var e error; before, e = loadFeedControl(ctx, conn, podcast); return e })
	if e != nil {
		return e
	}
	if !before.current(scope) {
		return errAcquisitionHeld
	}
	etag := boundedValidator(scope.validators.ETag)
	lm := usableLastModified(scope.validators.LastModified, scope.requested)
	if before.accepted(scope) && before.hash == hash {
		// Only a previously absent validator may be gained on a quiet poll.
		if (before.etag != "" || etag == "") && (before.lastModified != "" || lm == "") {
			return nil
		}
		return c.write(ctx, func(tx *sql.Tx) error {
			return exactlyOne(tx.ExecContext(ctx, `UPDATE podcasts SET etag=coalesce(etag,?),last_modified=coalesce(last_modified,?) WHERE podcast_id=? AND source_generation=? AND generation=? AND snapshot_sha256=?`, dbText(etag), dbText(lm), podcast, scope.source, scope.generation, hash))
		})
	}
	return c.write(ctx, func(tx *sql.Tx) error {
		p, e := loadFeedControl(ctx, tx, podcast)
		if e != nil {
			return e
		}
		if !p.current(scope) || p.generation == math.MaxInt64 {
			return errAcquisitionHeld
		}
		// A prepared or acquiring intent must reconcile before accepting a
		// new generation. Never invalidate a publication in the middle.
		var inflight bool
		if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM intents i JOIN episodes e ON e.episode_id=i.episode_id WHERE e.podcast_id=? AND i.held_reason IS NULL)`, podcast).Scan(&inflight); e != nil || inflight {
			return errAcquisitionHeld
		}
		f, e := decodeCatalogueFilters(p.filters)
		if e != nil {
			return e
		}
		filters := CompileSkipPatterns(f.SkipPatterns)
		skipped := func(ep EpisodeEntry) bool {
			return MatchesSkipPattern(filters, ep.Title, ep.Description) || (f.DownloadAfter != nil && !ep.PubDate.IsZero() && ep.PubDate.Before(*f.DownloadAfter))
		}
		if _, e = tx.ExecContext(ctx, `UPDATE episodes SET availability='absent' WHERE podcast_id=? AND availability='present'`, podcast); e != nil {
			return e
		}
		var latest string
		if e = tx.QueryRowContext(ctx, `SELECT coalesce(max(first_published),'') FROM episodes WHERE podcast_id=? AND ordinal IS NOT NULL`, podcast).Scan(&latest); e != nil {
			return e
		}
		lastDate, _ := time.Parse(time.RFC3339Nano, latest)
		var newItems []catalogueObservation
		for _, key := range order {
			variants := groups[key]
			ep := variants[0].ep
			found, e := lookupFeedIdentity(ctx, tx, podcast, ep)
			if e != nil {
				return e
			}
			if len(variants) > 1 || len(found) > 1 {
				if e = holdMatchedObservation(ctx, tx, podcast, p.source, found, variants, "identity-conflict"); e != nil {
					return e
				}
				continue
			}
			if len(found) == 1 {
				m := found[0]
				// A legacy pending/skipped row may be promoted only by an
				// exact independently corroborated current observation. Never
				// reinterpret an archived or uncertain publication claim.
				if m.kind == "legacy" && (m.phase == "pending" || m.phase == "skipped") && m.errorCode == "legacy-awaiting-corroboration" && !m.legacyUnknown && !p.metadataUnknown && !p.indexUnknown && p.next <= math.MaxUint32 {
					date, _ := time.Parse(time.RFC3339Nano, m.firstPublished)
					var rawGUID, rawKind string
					var claim bool
					e = tx.QueryRowContext(ctx, `SELECT coalesce(raw_guid,''),coalesce(raw_identity_kind,'') FROM legacy_rows WHERE episode_id=? AND disposition IN ('pending','skipped')`, m.id).Scan(&rawGUID, &rawKind)
					if e != nil {
						return e
					}
					if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM path_claims WHERE episode_id=?)`, m.id).Scan(&claim); e != nil {
						return e
					}
					exact := m.firstLocator == ep.EnclosureURL && ep.EnclosureURL != ""
					guidMatch := ep.IdentityKind == "guid" && rawKind == "guid" && rawGUID == ep.GUID
					corroborated := !claim && !date.IsZero() && date.Equal(ep.PubDate) && m.firstTitle != "" && m.firstTitle == ep.Title && (m.length == 0 || ep.EnclosureLength == 0 || m.length == ep.EnclosureLength) && (exact || guidMatch) && (rawKind != "guid" || guidMatch)
					if corroborated {
						kind := "guid"
						var guid any = ep.GUID
						if ep.IdentityKind == "locator" {
							kind = "guidless"
							guid = nil
						}
						phase := "pending"
						if skipped(ep) {
							phase = "skipped"
						}
						backfill := !lastDate.IsZero() && !ep.PubDate.IsZero() && ep.PubDate.Before(lastDate)
						if _, e = tx.ExecContext(ctx, `UPDATE episodes SET identity_kind=?,guid=?,current_locator=?,locator_source_generation=?,phase=?,availability='present',ordinal=?,backfill=?,error_code=NULL WHERE episode_id=?`, kind, guid, ep.EnclosureURL, p.source, phase, p.next, backfill, m.id); e != nil {
							return e
						}
						if _, e = tx.ExecContext(ctx, `UPDATE legacy_rows SET disposition='matched',reason=NULL WHERE episode_id=?`, m.id); e != nil {
							return e
						}
						p.next++
						continue
					}
				}
				if ep.EnclosureURL == "" || !corroborateCatalogue(m, ep, p.source) {
					if e = holdMatchedObservation(ctx, tx, podcast, p.source, found, variants, "identity-uncertain"); e != nil {
						return e
					}
					continue
				}
				if m.phase == "archived" || m.phase == "held" || m.errorCode != "" {
					if _, e = tx.ExecContext(ctx, `UPDATE episodes SET availability='present' WHERE episode_id=?`, m.id); e != nil {
						return e
					}
					if ep.EnclosureURL != m.currentLocator && ep.EnclosureURL != m.firstLocator {
						if e = insertFeedObservation(ctx, tx, podcast, m.id, p.source, "unresolved", "retained-historic-locator", variants[0].item); e != nil {
							return e
						}
					}
					continue
				}
				phase := "pending"
				if skipped(ep) {
					phase = "skipped"
				}
				// All known locators are retained in private_locators before
				// committing the snapshot. Imported sticky flags remain sticky.
				lost := false
				if _, e = tx.ExecContext(ctx, `UPDATE episodes SET availability='present',phase=?,title=?,description=?,published=?,current_locator=?,locator_source_generation=?,locator_history_unknown=max(locator_history_unknown,?),advisory_length=coalesce(advisory_length,?) WHERE episode_id=? AND phase IN ('pending','skipped')`, phase, ep.Title, ep.Description, dbTime(ep.PubDate), ep.EnclosureURL, p.source, lost, dbPositive(ep.EnclosureLength), m.id); e != nil {
					return e
				}
				continue
			}
			if ep.EnclosureURL == "" || ep.IdentityKind == "locator" && (ep.PubDate.IsZero() || ep.Title == "") {
				if e = insertFeedObservation(ctx, tx, podcast, "", p.source, "unresolved", "insufficient-identity", variants[0].item); e != nil {
					return e
				}
				continue
			}
			// A previous unresolved conflict must not become an ordinary new
			// identity when only one variant remains visible. Check exact
			// raw GUID/locator fields in bounded indexed per-podcast history.
			var historic bool
			if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM observations WHERE podcast_id=? AND kind IN ('conflict','legacy_claim','unresolved') AND (identity_guid=? OR identity_locator=?))`, podcast, ep.GUID, ep.EnclosureURL).Scan(&historic); e != nil {
				return e
			}
			if historic {
				if e = insertFeedObservation(ctx, tx, podcast, "", p.source, "unresolved", "historical-ambiguity", variants[0].item); e != nil {
					return e
				}
				continue
			}
			newItems = append(newItems, variants[0])
		}
		slices.SortStableFunc(newItems, func(a, b catalogueObservation) int {
			ad, bd := a.ep.PubDate, b.ep.PubDate
			if ad.IsZero() != bd.IsZero() {
				if ad.IsZero() {
					return 1
				}
				return -1
			}
			return ad.Compare(bd)
		})
		for _, v := range newItems {
			ep := v.ep
			if p.next > math.MaxUint32 {
				if e = insertFeedObservation(ctx, tx, podcast, "", p.source, "unresolved", "ordinal-overflow", v.item); e != nil {
					return e
				}
				continue
			}
			id, e := randomName("")
			if e != nil {
				return e
			}
			kind := "guid"
			var guid any = ep.GUID
			if ep.IdentityKind == "locator" {
				kind = "guidless"
				guid = nil
			}
			phase := "pending"
			if skipped(ep) {
				phase = "skipped"
			}
			backfill := !lastDate.IsZero() && !ep.PubDate.IsZero() && ep.PubDate.Before(lastDate)
			if _, e = tx.ExecContext(ctx, `INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,exact_locator,first_title,first_published,advisory_length,current_locator,locator_source_generation,title,description,published,availability,phase,ordinal,backfill) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,'present',?,?,?)`, id, podcast, time.Now().UTC().Format(time.RFC3339Nano), kind, guid, ep.EnclosureURL, ep.Title, dbTime(ep.PubDate), dbPositive(ep.EnclosureLength), ep.EnclosureURL, p.source, ep.Title, ep.Description, dbTime(ep.PubDate), phase, p.next, backfill); e != nil {
				return e
			}
			p.next++
		}
		// Exact accepted items and their complete known private context are
		// committed with the new generation. Overflow rejects the snapshot.
		if _, e = tx.ExecContext(ctx, `DELETE FROM accepted_items WHERE podcast_id=?`, podcast); e != nil {
			return e
		}
		locators := map[string]bool{p.locator: true, scope.effective: true, p.image: true, feed.Channel.Image.URL: true, feed.Channel.ITunesImage: true}
		for i, item := range feed.Channel.Items {
			raw, e := json.Marshal(item)
			if e != nil || len(raw) > maxPrivateObservation {
				return errXMLBounds
			}
			if _, e = tx.ExecContext(ctx, `INSERT INTO accepted_items VALUES(?,?,?)`, podcast, i, raw); e != nil {
				return e
			}
			locators[item.GUID] = true
			locators[item.Enclosure.URL] = true
			locators[item.ITunesImage.Href] = true
		}
		if e = retainPrivateLocators(ctx, tx, podcast, locators); e != nil {
			return e
		}
		image := feed.Channel.ImageURL()
		unknown := p.metadataUnknown

		next := p.generation + 1
		return exactlyOne(tx.ExecContext(ctx, `UPDATE podcasts SET generation=?,accepted_source_generation=?,accepted_generation=?,snapshot_sha256=?,validator_requested=?,validator_effective=?,validator_representation=?,validator_auth_generation=?,etag=?,last_modified=?,title=?,author=?,description=?,image_url=?,metadata_history_unknown=?,next_ordinal=?,observed_item_count=?,last_changed_at=? WHERE podcast_id=? AND source_generation=? AND generation=?`, next, p.source, next, hash, scope.requested, scope.effective, feedRepresentation, p.source, dbText(etag), dbText(lm), feed.Channel.Title, feed.Channel.Author(), feed.Channel.Description, image, unknown, p.next, len(feed.Channel.Items), time.Now().UTC().Format(time.RFC3339Nano), podcast, p.source, p.generation))
	})
}

// Reject a 304 without a durable accepted snapshot of the same effective
// scope. Existing validators are preserved; gain only missing ones. The
// unconditional runtime path cannot reach this method on an unsolicited 304.
func acceptCatalogueNotModified(ctx context.Context, c *catalogue, podcast string, scope feedScope, sent FeedValidators) error {
	var p feedControl
	e := c.read(ctx, func(conn *sql.Conn) error { var e error; p, e = loadFeedControl(ctx, conn, podcast); return e })
	if e != nil {
		return e
	}
	if !p.current(scope) || !p.accepted(scope) || sent.ETag == "" && sent.LastModified == "" || sent.ETag != p.etag || sent.LastModified != p.lastModified {
		return ErrFeedNotModified
	}
	etag, lm := boundedValidator(scope.validators.ETag), usableLastModified(scope.validators.LastModified, scope.requested)
	if (p.etag != "" || etag == "") && (p.lastModified != "" || lm == "") {
		return nil
	}
	return c.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE podcasts SET etag=coalesce(etag,?),last_modified=coalesce(last_modified,?) WHERE podcast_id=? AND source_generation=? AND generation=? AND snapshot_sha256=?`, dbText(etag), dbText(lm), podcast, p.source, p.generation, p.hash))
	})
}

// Source rotation is explicit, invalidates the accepted scope, and never
// changes a stable folder or old claim. Existing intent ownership is held.
func rotateCatalogueSource(ctx context.Context, c *catalogue, podcast, locator string) error {
	if !validNewLocator(locator) {
		return errSettings
	}
	return c.write(ctx, func(tx *sql.Tx) error {
		p, e := loadFeedControl(ctx, tx, podcast)
		if e != nil {
			return e
		}
		if p.source == math.MaxInt64 || p.generation == math.MaxInt64 || p.locator == locator {
			return errSettings
		}
		var busy bool
		if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM intents i JOIN episodes e ON e.episode_id=i.episode_id WHERE e.podcast_id=? AND i.held_reason IS NULL)`, podcast).Scan(&busy); e != nil || busy {
			return errAcquisitionHeld
		}
		if e = retainPrivateLocators(ctx, tx, podcast, map[string]bool{p.locator: true, p.image: true, locator: true}); e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, `DELETE FROM accepted_items WHERE podcast_id=?`, podcast); e != nil {
			return e
		}
		return exactlyOne(tx.ExecContext(ctx, `UPDATE podcasts SET source_url=?,source_generation=source_generation+1,generation=generation+1,accepted_source_generation=NULL,accepted_generation=NULL,snapshot_sha256=NULL,validator_requested=NULL,validator_effective=NULL,validator_representation=NULL,validator_auth_generation=NULL,etag=NULL,last_modified=NULL WHERE podcast_id=?`, locator, podcast))
	})
}

// Storage has a finite per-podcast bound. Refuse new observations rather than
// evicting credential context. Display/tag classification has its own much
// smaller working-set bound and falls back to generic labels.
func retainPrivateLocators(ctx context.Context, tx *sql.Tx, podcast string, values map[string]bool) error {
	var count int
	if e := tx.QueryRowContext(ctx, `SELECT count(*) FROM private_locators WHERE podcast_id=?`, podcast).Scan(&count); e != nil {
		return e
	}
	for v := range values {
		if v == "" {
			continue
		}
		if len(v) > maxLocatorBytes {
			return errXMLBounds
		}
		result, e := tx.ExecContext(ctx, `INSERT INTO private_locators VALUES(?,?) ON CONFLICT DO NOTHING`, podcast, v)
		if e != nil {
			return e
		}
		n, e := result.RowsAffected()
		if e != nil {
			return e
		}
		count += int(n)
		if count > maxObservationsPerPodcast {
			return errBudget
		}
	}
	return nil
}
