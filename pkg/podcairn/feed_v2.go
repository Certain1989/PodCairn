package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"time"
)

// The accepted scope includes both requested and final resource and the
// source/auth generation. Until scoped conditional transport is enabled,
// production callers always fetch unconditionally and reject 304 responses.
const feedRepresentation = "rss-v1"
const maxPrivateObservation = 128 << 10
const maxAcceptedItemV4 = 4 << 20

func maxAcceptedItem(version int) int {
	if version >= 4 {
		return maxAcceptedItemV4
	}
	return maxPrivateObservation
}

const maxObservationsPerPodcast = 200000

type feedScope struct {
	requested, effective string
	source, generation   int64
	validators           FeedValidators
}
type catalogueFilters struct {
	Version        int        `json:"version"`
	Retired        bool       `json:"retired,omitempty"`
	StrictMetadata bool       `json:"strict_metadata,omitempty"`
	SkipPatterns   []string   `json:"skip_patterns,omitempty"`
	DownloadAfter  *time.Time `json:"download_after,omitempty"`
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
		Title, Author, Description, Image, ITunesImage   string
		Items                                            []RSSItem
		ContentEncoded, ITunesSummary, PublisherMetadata string `json:",omitempty"`
	}{feed.Channel.Title, feed.Channel.Author(), feed.Channel.Description, feed.Channel.Image.URL, feed.Channel.ITunesImage, feed.Channel.Items, feed.Channel.ContentEncoded, feed.Channel.ITunesSummary, feed.Channel.PublisherMetadata}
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
// A v4 snapshot transaction loads the historical budget at most once;
// physical storage is bounded independently of ordinary feed refresh.
type observationBudget struct {
	loaded        bool
	count         int
	bytes         int64
	compactLoaded bool
	compactCount  int
}

func insertFeedObservation(ctx context.Context, tx *sql.Tx, podcast, episode string, source int64, kind, reason string, item any, budgets ...*observationBudget) error {
	return insertFeedObservationBounded(ctx, tx, podcast, episode, source, kind, reason, item, maxObservationsPerPodcast, 64<<20, budgets...)
}

func insertFeedObservationBounded(ctx context.Context, tx *sql.Tx, podcast, episode string, source int64, kind, reason string, item any, maxCount int, maxBytes int64, budgets ...*observationBudget) error {
	budget := &observationBudget{}
	if len(budgets) > 0 {
		budget = budgets[0]
	}
	var version int
	if e := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); e != nil {
		return e
	}
	if version >= 4 {
		if v, ok := item.(RSSItem); ok {
			// Only independent identity evidence belongs in a historical
			// observation. The accepted snapshot retains the exact current
			// item; all locators are protected separately before commit.
			v.Description = ""
			v.ContentEncoded = ""
			v.ITunesSummary = ""
			v.ITunesImage.Href = ""
			v.CompanionJSON = ""
			v.PublisherMetadata = ""
			v.CompanionOmitted = ""
			item = v
		}
	}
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
	if version >= 4 && episode == "" {
		if v, ok := item.(RSSItem); ok {
			if v.GUID == "" && v.Enclosure.URL == "" {
				return nil
			}
			var compact bool
			if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM identity_overflow WHERE podcast_id=? AND identity_sha256=?)`, podcast, compactIdentity(v.GUID, v.Enclosure.URL, v.GUID == "")).Scan(&compact); e != nil {
				return e
			}
			if compact {
				return rememberUnallocatedOverflow(ctx, tx, podcast, source, v, budget)
			}
			// Normalize independent evidence, rather than counting alternate
			// date spellings or omitted advisory lengths as contradictions.
			count, covered, e := rawIdentityWitness(ctx, tx, podcast, source, v)
			if e != nil {
				return e
			}
			if covered {
				return nil
			}
			if count >= 2 {
				// Preserve further distinct evidence in the bounded compact tier.
				// A third response is not itself proof of a contradiction.
				return rememberUnallocatedOverflow(ctx, tx, podcast, source, v, budget)
			}
		}
	}
	// Allocated identities retain at most the current conflict per episode;
	// unallocated identity history has its own finite working budget.
	if version < 4 || episode == "" {
		if !budget.loaded {
			query := `SELECT count(*),coalesce(sum(length(private_data)),0) FROM observations WHERE podcast_id=?`
			if version >= 4 {
				query += ` AND episode_id IS NULL`
			}
			if e = tx.QueryRowContext(ctx, query, podcast).Scan(&budget.count, &budget.bytes); e != nil {
				return e
			}
			budget.loaded = true
		}
		if budget.count >= maxCount || (version >= 4 && int64(len(data)) > maxBytes-budget.bytes) {
			if version < 4 {
				return errBudget
			}
			v, ok := item.(RSSItem)
			if !ok {
				return errBudget
			}
			// No authority to forget an unresolved identity. At capacity,
			// retain compact identity evidence, without retaining an
			// unbounded item log or preventing unrelated known work.
			return rememberUnallocatedOverflow(ctx, tx, podcast, source, v, budget)
		}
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
	if e == nil && (version < 4 || episode == "") {
		budget.count++
		budget.bytes += int64(len(data))
	}
	return e
}

type matchedEpisode struct {
	id, phase, kind, firstTitle, firstLocator, currentLocator, firstPublished, errorCode string
	length                                                                               int64
	source                                                                               sql.NullInt64
}

func lookupFeedIdentity(ctx context.Context, tx *sql.Tx, podcast string, ep EpisodeEntry) ([]matchedEpisode, error) {
	query := `SELECT episode_id,phase,identity_kind,first_title,coalesce(exact_locator,''),coalesce(current_locator,''),coalesce(first_published,''),coalesce(advisory_length,0),locator_source_generation,coalesce(error_code,'') FROM episodes WHERE podcast_id=? AND `
	var args []any
	if ep.IdentityKind == "guid" {
		query += `identity_kind='guid' AND guid=?`
		args = []any{podcast, ep.GUID}
	} else {
		query += `identity_kind='guidless' AND exact_locator=?`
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
		if e = rows.Scan(&m.id, &m.phase, &m.kind, &m.firstTitle, &m.firstLocator, &m.currentLocator, &m.firstPublished, &m.length, &m.source, &m.errorCode); e != nil {
			return nil, e
		}
		found = append(found, m)
	}
	return found, rows.Err()
}
func corroborateCatalogue(m matchedEpisode, ep EpisodeEntry, source int64) bool {
	date, _ := time.Parse(time.RFC3339Nano, m.firstPublished)
	if !date.IsZero() && !ep.PubDate.IsZero() && !date.Equal(ep.PubDate) {
		return false
	}
	independent := !date.IsZero() && date.Equal(ep.PubDate) && m.firstTitle != "" && m.firstTitle == ep.Title
	// A publisher can correct advisory length without changing the episode.
	// Waive a positive length contradiction only with exact accepted locator,
	// source and independent first title/date evidence. Changed locators and
	// incomplete evidence retain the conservative conflict behavior.
	if m.length > 0 && ep.EnclosureLength > 0 && m.length != ep.EnclosureLength && !stableAdvisoryIdentity(m, ep, source) {
		return false
	}
	if m.kind == "guidless" {
		return independent && m.firstLocator == ep.EnclosureURL && m.source.Valid && m.source.Int64 == source
	}
	if m.currentLocator == ep.EnclosureURL && ep.EnclosureURL != "" && m.source.Valid && m.source.Int64 == source {
		return true
	}
	return independent
}
func stableAdvisoryIdentity(m matchedEpisode, ep EpisodeEntry, source int64) bool {
	date, e := time.Parse(time.RFC3339Nano, m.firstPublished)
	return e == nil && !date.IsZero() && date.Equal(ep.PubDate) && m.firstTitle != "" && m.firstTitle == ep.Title && m.currentLocator == ep.EnclosureURL && ep.EnclosureURL != "" && m.source.Valid && m.source.Int64 == source
}

func holdMatchedObservation(ctx context.Context, tx *sql.Tx, podcast string, source int64, found []matchedEpisode, variants []catalogueObservation, reason string, budget *observationBudget) error {
	for _, m := range found {
		if _, e := tx.ExecContext(ctx, `UPDATE episodes SET phase=CASE WHEN phase IN ('archived','skipped') THEN phase ELSE 'held' END,error_code=coalesce(error_code,?),availability='present' WHERE episode_id=? AND phase NOT IN ('acquiring','prepared')`, reason, m.id); e != nil {
			return e
		}
	}
	var episode string
	if len(found) == 1 {
		episode = found[0].id
	}
	var version int
	if e := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); e != nil {
		return e
	}
	if version >= 4 && episode != "" {
		// The known episode and current accepted snapshot retain the identity
		// and current contradiction. Retaining every old response is not
		// needed; all seen locators remain protected independently.
		if _, e := tx.ExecContext(ctx, `DELETE FROM observations WHERE podcast_id=? AND episode_id=? AND kind='conflict' AND reason IN ('identity-conflict','identity-uncertain') AND (identity_guid IS NULL OR EXISTS(SELECT 1 FROM episodes e WHERE e.episode_id=observations.episode_id AND e.guid=observations.identity_guid))`, podcast, episode); e != nil {
			return e
		}
	}
	if version >= 4 && episode != "" {
		variants = variants[:1]
	}
	for _, v := range variants {
		if e := insertFeedObservation(ctx, tx, podcast, episode, source, "conflict", reason, v.item, budget); e != nil {
			return e
		}
	}
	return nil
}

// All accepted observations, pending identities, scope and generation change
// in one transaction. This function does not perform network or filesystem
// work. Caller serializes control and publication for this podcast.
func mergeCatalogueFeed(ctx context.Context, c *catalogue, podcast string, scope feedScope, feed *RSSFeed) error {
	e := commitCatalogueFeed(ctx, c, podcast, scope, feed, nil)
	if c.version >= 4 && errors.Is(e, errIdentityCapacity) {
		if proofErr := revalidateCapacityLimitedFeed(ctx, c, podcast, scope, feed); proofErr != nil {
			return proofErr
		}
	}
	return e
}

// For a new subscription, create its row and folder claim in the same
// transaction as the first accepted snapshot and full redaction context.
func commitCatalogueFeed(ctx context.Context, c *catalogue, podcast string, scope feedScope, feed *RSSFeed, create func(*sql.Tx) error) error {
	if !validNewLocator(scope.requested) || !validNewLocator(scope.effective) {
		return errOutboundPolicy
	}
	groups, order, hash, e := validatedFeedObservations(feed)
	if e != nil {
		return e
	}
	etag := boundedValidator(scope.validators.ETag)
	lm := usableLastModified(scope.validators.LastModified, scope.requested)
	if create == nil {
		var before feedControl
		var limited, scanned bool
		e = c.read(ctx, func(conn *sql.Conn) error {
			var e error
			before, e = loadFeedControl(ctx, conn, podcast)
			if e != nil {
				return e
			}
			limited, e = capacityLimited(ctx, conn, podcast)
			if e != nil {
				return e
			}
			scanned, e = companionScanComplete(ctx, conn, c.version, podcast)
			return e
		})
		if e != nil {
			return e
		}
		if !before.current(scope) {
			return errAcquisitionHeld
		}
		if scanned && !limited && before.accepted(scope) && before.hash == hash {
			if e = reconcileQuietIdentity(ctx, c, podcast, scope, groups); e != nil {
				return e
			}
			// Only a previously absent validator may be gained on a quiet poll.
			if (before.etag != "" || etag == "") && (before.lastModified != "" || lm == "") {
				return nil
			}
			return c.write(ctx, func(tx *sql.Tx) error {
				return exactlyOne(tx.ExecContext(ctx, `UPDATE podcasts SET etag=coalesce(etag,?),last_modified=coalesce(last_modified,?) WHERE podcast_id=? AND source_generation=? AND generation=? AND snapshot_sha256=?`, dbText(etag), dbText(lm), podcast, scope.source, scope.generation, hash))
			})
		}
	}
	return c.write(ctx, func(tx *sql.Tx) error {
		if create != nil {
			if e := create(tx); e != nil {
				return e
			}
		}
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
			return excludedByAcquisitionFilters(filters, f.DownloadAfter, ep.Title, ep.Description, ep.PubDate)
		}
		if _, e = tx.ExecContext(ctx, `UPDATE episodes SET availability='absent' WHERE podcast_id=? AND availability='present'`, podcast); e != nil {
			return e
		}
		var latest string
		if e = tx.QueryRowContext(ctx, `SELECT coalesce(max(first_published),'') FROM episodes WHERE podcast_id=? AND ordinal IS NOT NULL`, podcast).Scan(&latest); e != nil {
			return e
		}
		lastDate, _ := time.Parse(time.RFC3339Nano, latest)
		var companions *companionBatch
		if c.version >= 4 {
			companions = newCompanionBatch(c.version)
		}
		var newItems []catalogueObservation
		budget := &observationBudget{}
		var deferred []func() error
		reserve := func(f func() error) error {
			if c.version < 4 {
				return f()
			}
			deferred = append(deferred, f)
			return nil
		}
		for _, key := range order {
			variants := groups[key]
			ep := variants[0].ep
			found, e := lookupFeedIdentity(ctx, tx, podcast, ep)
			if e != nil {
				return e
			}
			if len(variants) > 1 || len(found) > 1 {
				if e = reserve(func() error {
					return holdMatchedObservation(ctx, tx, podcast, p.source, found, variants, "identity-conflict", budget)
				}); e != nil {
					return e
				}
				continue
			}
			if len(found) == 1 {
				m := found[0]
				if ep.EnclosureURL == "" || !corroborateCatalogue(m, ep, p.source) {
					if e = holdMatchedObservation(ctx, tx, podcast, p.source, found, variants, "identity-uncertain", budget); e != nil {
						return e
					}
					continue
				}
				// Update the advisory observation, never the acquired byte identity,
				// only when the exact accepted identity is independently corroborated.
				if stableAdvisoryIdentity(m, ep, p.source) {
					if _, e = tx.ExecContext(ctx, `UPDATE episodes SET advisory_length=? WHERE episode_id=? AND NOT EXISTS(SELECT 1 FROM intents WHERE episode_id=episodes.episode_id)`, dbPositive(ep.EnclosureLength), m.id); e != nil {
						return e
					}
				}
				if c.version >= 4 {
					if e = recordAudioAlternate(ctx, tx, m.id, p.source, p.generation+1, scope.effective, variants[0].item); e != nil {
						return e
					}
					companions.corroborated = independentlyCorroborated(m, ep, p.source)
					if e = recordEpisodeCompanions(ctx, tx, companions, podcast, m.id, p.source, p.generation+1, scope.effective, variants[0].item); e != nil {
						return e
					}
				}
				// A fresh singleton must independently corroborate the immutable
				// first identity before removing an earlier contradiction. An
				// unchanged locator alone is not sufficient after a conflict.
				if c.version >= 4 {
					independent := independentlyCorroborated(m, ep, p.source)
					if independent {
						if e = recordLocatorRevalidation(ctx, tx, m, ep, p.source, p.generation+1); e != nil {
							return e
						}
						if e = clearMatchedObservation(ctx, tx, podcast, m, ep, p.source, skipped(ep)); e != nil {
							return e
						}
						if m.errorCode == "identity-conflict" || m.errorCode == "identity-uncertain" {
							// Reopen only never-published work; archived identity and
							// bytes remain immutable and must be verified separately.
							continue
						}
					}
				}
				if m.phase == "archived" || m.phase == "held" || m.errorCode != "" {
					if c.version >= 4 && m.phase == "held" {
						if _, e = tx.ExecContext(ctx, `UPDATE episodes SET title=?,description=?,published=? WHERE episode_id=? AND final_sha256 IS NULL AND NOT EXISTS(SELECT 1 FROM intents WHERE episode_id=episodes.episode_id)`, ep.Title, ep.Description, dbTime(ep.PubDate), m.id); e != nil {
							return e
						}
					}
					if _, e = tx.ExecContext(ctx, `UPDATE episodes SET availability='present' WHERE episode_id=?`, m.id); e != nil {
						return e
					}
					if c.version < 4 && ep.EnclosureURL != m.currentLocator && ep.EnclosureURL != m.firstLocator {
						if e = insertFeedObservation(ctx, tx, podcast, m.id, p.source, "unresolved", "retained-historic-locator", variants[0].item, budget); e != nil {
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
				// committing the snapshot. Privacy holds remain sticky.
				if _, e = tx.ExecContext(ctx, `UPDATE episodes SET availability='present',phase=?,title=?,description=?,published=?,current_locator=?,locator_source_generation=?,advisory_length=coalesce(advisory_length,?) WHERE episode_id=? AND phase IN ('pending','skipped')`, phase, ep.Title, ep.Description, dbTime(ep.PubDate), ep.EnclosureURL, p.source, dbPositive(ep.EnclosureLength), m.id); e != nil {
					return e
				}
				continue
			}
			if ep.EnclosureURL == "" || ep.IdentityKind == "locator" && (ep.PubDate.IsZero() || ep.Title == "") {
				if e = reserve(func() error {
					return insertFeedObservation(ctx, tx, podcast, "", p.source, "unresolved", "insufficient-identity", variants[0].item, budget)
				}); e != nil {
					return e
				}
				continue
			}
			if c.version >= 4 {
				blocked, err := unallocatedOverflow(ctx, tx, podcast, ep, p.source)
				if err != nil {
					return err
				}
				if blocked {
					if e = reserve(func() error {
						return insertFeedObservation(ctx, tx, podcast, "", p.source, "unresolved", "historical-ambiguity", variants[0].item, budget)
					}); e != nil {
						return e
					}
					continue
				}
			}
			// A previous unresolved conflict must not become an ordinary new
			// identity when only one variant remains visible. Check exact
			// raw GUID/locator fields in bounded indexed per-podcast history.
			var historic bool
			query := `SELECT EXISTS(SELECT 1 FROM observations WHERE podcast_id=? AND kind IN ('conflict','unresolved') AND identity_guid=?)`
			value := ep.GUID
			if ep.IdentityKind == "locator" {
				query = `SELECT EXISTS(SELECT 1 FROM observations WHERE podcast_id=? AND kind IN ('conflict','unresolved') AND identity_guid IS NULL AND identity_locator=?)`
				value = ep.EnclosureURL
			}
			if e = tx.QueryRowContext(ctx, query, podcast, value).Scan(&historic); e != nil {
				return e
			}
			if historic {
				if c.version >= 4 {
					resolved, err := corroborateUnallocated(ctx, tx, podcast, ep, p.source)
					if err != nil {
						return err
					}
					if resolved {
						newItems = append(newItems, variants[0])
					} else if e = reserve(func() error {
						return insertFeedObservation(ctx, tx, podcast, "", p.source, "unresolved", "historical-ambiguity", variants[0].item, budget)
					}); e != nil {
						return e
					}
					continue
				}
				if e = insertFeedObservation(ctx, tx, podcast, "", p.source, "unresolved", "historical-ambiguity", variants[0].item, budget); e != nil {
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
			// The archive may have genuinely lost historical identities.
			// Known rows can still be corroborated, but a new unallocated
			// episode cannot be proven not to duplicate missing history.
			if c.version >= 4 && p.indexUnknown {
				if e = reserve(func() error {
					return insertFeedObservation(ctx, tx, podcast, "", p.source, "unresolved", "index-history-unavailable", v.item, budget)
				}); e != nil {
					return e
				}
				continue
			}
			if c.version >= 4 {
				blocked, err := unallocatedOverflow(ctx, tx, podcast, ep, p.source)
				if err != nil {
					return err
				}
				if blocked {
					continue
				}
			}
			if p.next > math.MaxUint32 {
				if e = reserve(func() error {
					return insertFeedObservation(ctx, tx, podcast, "", p.source, "unresolved", "ordinal-overflow", v.item, budget)
				}); e != nil {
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
			if c.version >= 4 {
				if _, e = tx.ExecContext(ctx, `DELETE FROM identity_overflow WHERE podcast_id=? AND identity_sha256=?`, podcast, compactIdentity(ep.GUID, ep.EnclosureURL, ep.IdentityKind == "locator")); e != nil {
					return e
				}
				if _, e = tx.ExecContext(ctx, `DELETE FROM observations WHERE podcast_id=? AND episode_id IS NULL AND kind IN ('conflict','unresolved') AND identity_guid IS ? AND (identity_guid IS NOT NULL OR identity_locator=?)`, podcast, guid, ep.EnclosureURL); e != nil {
					return e
				}
			}
			if c.version >= 4 {
				if e = recordAudioAlternate(ctx, tx, id, p.source, p.generation+1, scope.effective, v.item); e != nil {
					return e
				}
				companions.corroborated = true
				if e = recordEpisodeCompanions(ctx, tx, companions, podcast, id, p.source, p.generation+1, scope.effective, v.item); e != nil {
					return e
				}
			}
			p.next++
		}
		// Release proven records before reserving new evidence. Recount after
		// allocation so the transaction uses net capacity rather than order.
		if len(deferred) > 0 {
			*budget = observationBudget{}
			for _, f := range deferred {
				if e = f(); e != nil {
					return e
				}
			}
		}
		// Exact accepted items and their complete known private context are
		// committed with the new generation. Overflow rejects the snapshot.
		if _, e = tx.ExecContext(ctx, `DELETE FROM accepted_items WHERE podcast_id=?`, podcast); e != nil {
			return e
		}
		locators := map[string]bool{p.locator: true, scope.effective: true, p.image: true, feed.Channel.Image.URL: true, feed.Channel.ITunesImage: true}
		for i, item := range feed.Channel.Items {
			raw, e := json.Marshal(item)
			if e != nil || len(raw) > maxAcceptedItem(c.version) {
				return errXMLBounds
			}
			if _, e = tx.ExecContext(ctx, `INSERT INTO accepted_items VALUES(?,?,?)`, podcast, i, raw); e != nil {
				return e
			}
			locators[item.GUID] = true
			locators[item.Enclosure.URL] = true
			locators[item.ITunesImage.Href] = true
			if c.version >= 4 && item.AlternateOverflow {
				if e = restrictMediaContext(ctx, tx, podcast, "locator-capacity"); e != nil {
					return e
				}
			}
			if item.AlternateJSON != "" {
				var variants []RSSEnclosure
				if e = json.Unmarshal([]byte(item.AlternateJSON), &variants); e != nil {
					return errXMLBounds
				}
				for _, v := range variants {
					locators[v.URL] = true
					if loc := companionURL(scope.effective, v.URL); loc != "" {
						locators[loc] = true
					}
				}
			}
		}
		if e = retainPrivateLocators(ctx, tx, podcast, locators); e != nil {
			return e
		}
		if c.version >= 4 {
			if e = recordShowCompanions(ctx, tx, companions, podcast, p.source, p.generation+1, scope.effective, feed.Channel); e != nil {
				return e
			}
			if e = retainPrivateLocators(ctx, tx, podcast, companions.locators); e != nil {
				return e
			}
			if _, e = tx.ExecContext(ctx, `INSERT INTO companion_scans VALUES(?) ON CONFLICT DO NOTHING`, podcast); e != nil {
				return e
			}
		}
		image := feed.Channel.ImageURL()
		unknown := p.metadataUnknown

		if c.version >= 4 {
			if _, e = tx.ExecContext(ctx, `DELETE FROM feed_capacity_limits WHERE podcast_id=?`, podcast); e != nil {
				return e
			}
		}
		next := p.generation + 1
		return exactlyOne(tx.ExecContext(ctx, `UPDATE podcasts SET generation=?,accepted_source_generation=?,accepted_generation=?,snapshot_sha256=?,validator_requested=?,validator_effective=?,validator_representation=?,validator_auth_generation=?,etag=?,last_modified=?,title=?,author=?,description=?,image_url=?,metadata_history_unknown=?,next_ordinal=?,observed_item_count=?,last_changed_at=? WHERE podcast_id=? AND source_generation=? AND generation=?`, next, p.source, next, hash, scope.requested, scope.effective, feedRepresentation, p.source, dbText(etag), dbText(lm), feed.Channel.Title, feed.Channel.Author(), feed.Channel.Description, image, unknown, p.next, len(feed.Channel.Items), time.Now().UTC().Format(time.RFC3339Nano), podcast, p.source, p.generation))
	})
}

// Reject a 304 without a durable accepted snapshot of the same effective
// scope. Existing validators are preserved; gain only missing ones. The
// unconditional runtime path cannot reach this method on an unsolicited 304.
func acceptCatalogueNotModified(ctx context.Context, c *catalogue, podcast string, scope feedScope, sent FeedValidators) error {
	var p feedControl
	var limited bool
	e := c.read(ctx, func(conn *sql.Conn) error {
		var e error
		p, e = loadFeedControl(ctx, conn, podcast)
		if e != nil {
			return e
		}
		limited, e = capacityLimited(ctx, conn, podcast)
		return e
	})
	if e != nil {
		return e
	}
	if limited || !p.current(scope) || !p.accepted(scope) || sent.ETag == "" && sent.LastModified == "" || sent.ETag != p.etag || sent.LastModified != p.lastModified {
		return ErrFeedNotModified
	}
	if e = reconcileQuietIdentity(ctx, c, podcast, scope, nil); e != nil {
		return e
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

// Retain the complete known locator history without an aggregate limit.
// A bounded incoming snapshot and the per-record schema limit protect
// ingestion. A storage failure rejects the enclosing transaction. Preserve
// the existing restricted-context policy: an interrupted or incomplete
// history remains restricted and receives no new locator records.
func retainPrivateLocators(ctx context.Context, tx *sql.Tx, podcast string, values map[string]bool) error {
	for v := range values {
		if len(v) > maxLocatorBytes {
			return errXMLBounds
		}
	}
	if len(values) == 0 {
		return nil
	}
	restricted, e := contextRestricted(ctx, tx, podcast)
	if e != nil || restricted {
		return e
	}
	stmt, e := tx.PrepareContext(ctx, `INSERT INTO private_locators VALUES(?,?) ON CONFLICT DO NOTHING`)
	if e != nil {
		return e
	}
	defer stmt.Close()
	for v := range values {
		if v == "" {
			continue
		}
		if _, e = stmt.ExecContext(ctx, podcast, v); e != nil {
			return e
		}
	}
	return nil
}

// Older snapshots can contain original artwork without role evidence. A
// normal unconditional refresh must observe the current declaration before
// the quiet-poll shortcut (or a 304) can skip recording its association.
func companionScanComplete(ctx context.Context, q catalogueQuery, version int, podcast string) (bool, error) {
	if version < 4 {
		return true, nil
	}
	var scanned bool
	query := `SELECT EXISTS(SELECT 1 FROM companion_scans WHERE podcast_id=?1)`
	if version >= 16 {
		query += ` AND EXISTS(SELECT 1 FROM show_artwork_roles WHERE podcast_id=?1)`
	}
	e := q.QueryRowContext(ctx, query, podcast).Scan(&scanned)
	return scanned, e
}
