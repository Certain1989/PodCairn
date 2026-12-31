package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"path"
	"slices"
	"strings"
	"time"
)

// The accepted scope includes both requested and final resource and the
// source/auth generation. Until scoped conditional transport is enabled,
// production callers always fetch unconditionally and reject 304 responses.
const feedRepresentation = "rss-v1"
const maxPrivateObservation = 8 << 20

// One item may be as large as the feed that carries it.
const maxAcceptedItem = maxAcceptedFeedBytes

const maxObservationsPerPodcast = 200000

type feedScope struct {
	requested, effective string
	source, generation   int64
	validators           FeedValidators
}
type catalogueFilters struct {
	Retired        bool
	StrictMetadata bool
	SkipPatterns   []string
	RuleIDs        []string
	DownloadAfter  *time.Time
}

// Read policy and its bounded, ordered rules from the same catalogue snapshot.
func loadCatalogueFilters(ctx context.Context, q catalogueQuery, id string) (catalogueFilters, error) {
	var f catalogueFilters
	var cutoff sql.NullInt64
	if e := q.QueryRowContext(ctx, `SELECT retired,strict_metadata,download_after FROM podcasts WHERE podcast_id=?`, id).Scan(&f.Retired, &f.StrictMetadata, &cutoff); e != nil {
		return f, e
	}
	if cutoff.Valid {
		t := time.UnixMilli(cutoff.Int64).UTC()
		f.DownloadAfter = &t
	}
	rows, e := q.QueryContext(ctx, `SELECT rule_id,pattern FROM acquisition_rules WHERE podcast_id=? ORDER BY position`, id)
	if e != nil {
		return f, e
	}
	defer rows.Close()
	for rows.Next() {
		var id, pattern string
		if e = rows.Scan(&id, &pattern); e != nil {
			return f, e
		}
		f.RuleIDs = append(f.RuleIDs, id)
		f.SkipPatterns = append(f.SkipPatterns, pattern)
	}
	if e = rows.Err(); e != nil {
		return f, e
	}
	if !validCatalogueRules(f.RuleIDs, f.SkipPatterns) {
		return f, errSettings
	}
	return f, nil
}

// Publication chronology is signed UTC Unix milliseconds. NULL means absent
// or invalid; the separate submillisecond remainder preserves the exact parsed
// publisher instant for identity corroboration and metadata, not sort order.
type publicationDate struct {
	ms    sql.NullInt64
	subms int64
}

func (d publicationDate) Time() time.Time {
	if !d.ms.Valid {
		return time.Time{}
	}
	return time.UnixMilli(d.ms.Int64).UTC().Add(time.Duration(d.subms))
}

func dbTime(t time.Time) any {
	if t.IsZero() || t.UTC().Year() < 0 || t.UTC().Year() > 9999 {
		return nil
	}
	return t.UnixMilli()
}
func dbSubms(t time.Time) int64 {
	if dbTime(t) == nil {
		return 0
	}
	return int64(t.Nanosecond() % 1000000)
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
	source, generation, next                                                                                   int64
	acceptedSource, acceptedGeneration                                                                         sql.NullInt64
	locator, hash, requested, effective, representation, etag, lastModified, title, author, description, image string
	paused, metadataUnknown, indexUnknown                                                                      bool
	held                                                                                                       string
	filters                                                                                                    catalogueFilters
}

func loadFeedControl(ctx context.Context, q catalogueQuery, id string) (feedControl, error) {
	var p feedControl
	e := q.QueryRowContext(ctx, `SELECT source_generation,generation,next_ordinal,accepted_source_generation,accepted_generation,source_url,coalesce(snapshot_sha256,''),coalesce(validator_requested,''),coalesce(validator_effective,''),coalesce(validator_representation,''),coalesce(etag,''),coalesce(last_modified,''),title,author,description,image_url,paused,metadata_history_unknown,index_history_unknown,coalesce(held_reason,'') FROM podcasts WHERE podcast_id=?`, id).Scan(&p.source, &p.generation, &p.next, &p.acceptedSource, &p.acceptedGeneration, &p.locator, &p.hash, &p.requested, &p.effective, &p.representation, &p.etag, &p.lastModified, &p.title, &p.author, &p.description, &p.image, &p.paused, &p.metadataUnknown, &p.indexUnknown, &p.held)
	if e == nil {
		p.filters, e = loadCatalogueFilters(ctx, q, id)
	}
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
	if feed == nil {
		return nil, nil, "", errXMLBounds
	}
	limits := feed.feedLimits()
	if len(feed.Channel.Items) > limits.FeedItems {
		return nil, nil, "", errFeedCapacity
	}
	hash, e := acceptedFeedDigest(feed, 4*limits.FeedBytes)
	if e != nil {
		return nil, nil, "", e
	}
	groups := map[string][]catalogueObservation{}
	var order []string
	for i, item := range feed.Channel.Items {
		if item.AlternateJSON != "" {
			var variants []RSSEnclosure
			if json.Unmarshal([]byte(item.AlternateJSON), &variants) != nil || len(variants) > 64 {
				return nil, nil, "", errXMLBounds
			}
		}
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
		groups[key], e = appendCatalogueObservation(groups[key], item, ep, i)
		if e != nil {
			return nil, nil, "", e
		}
	}
	for _, key := range order {
		groups[key], e = reconcileAdvisoryItems(groups[key])
		if e != nil {
			return nil, nil, "", e
		}
	}
	return groups, order, hash, nil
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
	if v, ok := item.(RSSItem); ok {
		// Only independent identity evidence belongs in a historical
		// observation. The accepted snapshot retains the exact current
		// item; all locators are protected separately before commit.
		v.Description = ""
		v.ContentEncoded = ""
		v.NoteBases = publisherNoteBases{}
		v.ITunesSummary = ""
		v.ITunesImage.Href = ""
		v.CompanionJSON = ""
		v.PublisherMetadata = ""
		v.CompanionOmitted = ""
		item = v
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
	if episode == "" {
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
	if episode == "" {
		if !budget.loaded {
			query := `SELECT count(*),coalesce(sum(length(private_data)),0) FROM observations WHERE podcast_id=? AND episode_id IS NULL`

			if e = tx.QueryRowContext(ctx, query, podcast).Scan(&budget.count, &budget.bytes); e != nil {
				return e
			}
			budget.loaded = true
		}
		if budget.count >= maxCount || (int64(len(data)) > maxBytes-budget.bytes) {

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
	_, e = tx.ExecContext(ctx, `INSERT INTO observations(observation_id,podcast_id,episode_id,source_generation,kind,fingerprint,private_data,reason,identity_guid,identity_locator) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		id, podcast, dbText(episode), source,
		kind, fingerprint, data, reason,
		guid, locator)
	if e == nil && (episode == "") {
		budget.count++
		budget.bytes += int64(len(data))
	}
	return e
}

type matchedEpisode struct {
	id, phase, kind, firstTitle, firstLocator, currentLocator, errorCode string
	firstPublished                                                       publicationDate
	length                                                               int64
	source                                                               sql.NullInt64
	confirmed                                                            bool
	confirmedSource                                                      int64
	confirmedLocator                                                     string
}

// The original publisher key and a separately confirmed additional key are
// disjoint indexed claims. Neither changes the local episode identity.
func feedIdentitySeek(kind string) string {
	columns := `e.episode_id,e.phase,e.identity_kind,e.first_title,coalesce(e.exact_locator,''),coalesce(e.current_locator,''),e.first_published,e.first_published_subms,coalesce(e.advisory_length,0),e.locator_source_generation,coalesce(e.error_code,'')`
	original := `e.identity_kind='guid' AND e.guid=?2`
	if kind == "locator" {
		original = `e.identity_kind='guidless' AND e.exact_locator=?2`
	}
	return `SELECT ` + columns + `,0,0,'' FROM episodes e WHERE e.podcast_id=?1 AND ` + original + ` UNION ALL SELECT ` + columns + `,1,l.source_generation,l.locator FROM publisher_identity_links l JOIN episodes e ON e.podcast_id=l.podcast_id AND e.episode_id=l.episode_id WHERE l.podcast_id=?1 AND l.value=?2 AND l.kind=?3 LIMIT 9`
}

func lookupFeedIdentity(ctx context.Context, tx catalogueQuery, podcast string, ep EpisodeEntry) ([]matchedEpisode, error) {
	kind, key := reconciliationKey(ep)
	return scanFeedIdentity(tx.QueryContext(ctx, feedIdentitySeek(kind), podcast, key, kind))
}

func scanFeedIdentity(rows *sql.Rows, e error) ([]matchedEpisode, error) {
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var found []matchedEpisode
	for rows.Next() {
		var m matchedEpisode
		if e = rows.Scan(&m.id, &m.phase, &m.kind, &m.firstTitle, &m.firstLocator, &m.currentLocator, &m.firstPublished.ms, &m.firstPublished.subms, &m.length, &m.source, &m.errorCode, &m.confirmed, &m.confirmedSource, &m.confirmedLocator); e != nil {
			return nil, e
		}
		found = append(found, m)
	}
	return found, rows.Err()
}
func corroborateCatalogue(m matchedEpisode, ep EpisodeEntry, source int64) bool {
	date := m.firstPublished.Time()
	if !date.IsZero() && !ep.PubDate.IsZero() && !date.Equal(ep.PubDate) {
		return false
	}
	independent := !date.IsZero() && date.Equal(ep.PubDate) && m.firstTitle != "" && m.firstTitle == ep.Title
	// The same GUID item declares the accepted locator and the selected one
	// as editions of one episode (an operator format choice). That is not a
	// relocation; the editions naturally differ in advisory size.
	edition := !m.confirmed && ep.IdentityKind == "guid" && m.kind != "guidless" && m.currentLocator != "" && slices.Contains(ep.editions, m.currentLocator) && slices.Contains(ep.editions, ep.EnclosureURL) && m.source.Valid && m.source.Int64 == source
	if edition {
		return true
	}
	if m.confirmed {
		// An explicit mapping identifies the recording, not its current bytes.
		// Require independent current evidence rather than treating an old
		// confirmation or a matching URL as perpetual acquisition authority.
		if m.length > 0 && ep.EnclosureLength > 0 && m.length != ep.EnclosureLength {
			return false
		}
		// An already accepted exact GUID and locator in this source, with
		// matching first date, permits a descriptive correction without
		// redefining the immutable original or blessing a different locator.
		if ep.IdentityKind == "guid" && m.confirmedSource == source && m.confirmedLocator == ep.EnclosureURL && ep.EnclosureURL != "" && !date.IsZero() && date.Equal(ep.PubDate) {
			return true
		}
		if !independent {
			return false
		}
		return ep.IdentityKind == "guid" || m.confirmedSource == source || m.length > 0 && m.length == ep.EnclosureLength
	}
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

// sameDeclaredEpisode accepts ordinary publisher corrections. Within one
// source an episode's own GUID still names that episode when its title, its
// date or the file its address points to is unchanged; signatures, advisory
// lengths and the other details may all have changed. The first observed
// values stay recorded. When all three differ, the publisher may have reused
// the GUID for another recording, so the episode is held instead. An archived
// episode must not silently absorb a new recording either: an equal date needs
// the title or the file to agree, and without an equal date its title, file and
// declared length have to be unchanged. Without a
// GUID the address is the identity, and an unchanged date confirms it. Repair and
// requalification keep the stricter corroborateCatalogue.
func sameDeclaredEpisode(m matchedEpisode, ep EpisodeEntry, source int64) bool {
	if m.confirmed || !m.source.Valid || m.source.Int64 != source || ep.EnclosureURL == "" {
		return false
	}
	date := m.firstPublished.Time()
	sameDate := !date.IsZero() && date.Equal(ep.PubDate)
	if m.kind == "guidless" {
		return sameDate && m.firstLocator == ep.EnclosureURL
	}
	if m.kind != "guid" || ep.IdentityKind != "guid" {
		return false
	}
	sameTitle := m.firstTitle != "" && m.firstTitle == ep.Title
	sameFile := sameAudioFile(m.currentLocator, ep.EnclosureURL)
	if m.phase != "archived" {
		return sameDate || sameTitle || sameFile
	}
	if sameDate {
		return sameTitle || sameFile
	}
	return sameTitle && sameFile && (m.length <= 0 || ep.EnclosureLength <= 0 || m.length == ep.EnclosureLength)
}

func sameAudioFile(a, b string) bool {
	if a == b {
		return true
	}
	// A script address names the file in its query, so only a path that is
	// itself an audio file identifies it without the query.
	hostA, fileA := audioAddress(a)
	hostB, fileB := audioAddress(b)
	return audioFormatExtensions[strings.ToLower(path.Ext(fileA))] != "" && hostA == hostB && fileA == fileB
}

func stableAdvisoryIdentity(m matchedEpisode, ep EpisodeEntry, source int64) bool {
	date := m.firstPublished.Time()
	return !date.IsZero() && date.Equal(ep.PubDate) && m.firstTitle != "" && m.firstTitle == ep.Title && m.currentLocator == ep.EnclosureURL && ep.EnclosureURL != "" && m.source.Valid && m.source.Int64 == source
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
	if episode != "" {
		// The known episode and current accepted snapshot retain the identity
		// and current contradiction. Retaining every old response is not
		// needed; all seen locators remain protected independently.
		if _, e := tx.ExecContext(ctx, `DELETE FROM observations WHERE podcast_id=? AND episode_id=? AND kind='conflict' AND reason IN ('identity-conflict','identity-uncertain') AND (identity_guid IS NULL OR EXISTS(SELECT 1 FROM episodes e WHERE e.episode_id=observations.episode_id AND (e.guid=observations.identity_guid OR EXISTS(SELECT 1 FROM publisher_identity_links l WHERE l.podcast_id=e.podcast_id AND l.episode_id=e.episode_id AND l.kind='guid' AND l.value=observations.identity_guid))))`, podcast, episode); e != nil {
			return e
		}
	}
	if episode != "" {
		variants = variants[:1]
	}
	for _, v := range variants {
		if e := insertFeedObservation(ctx, tx, podcast, episode, source, "conflict", reason, v.item, budget); e != nil {
			return e
		}
	}
	return nil
}

// Repeated feed and inventory operations reuse a small fixed set of SQL
// statements on the checked transaction. Prepare only on first actual use:
// the catalogue authorizer observes preparation for mutation/capture scope.
// Close statements before returning from the transaction callback.
type feedMutationQuery interface {
	catalogueQuery
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

type transactionStatements struct {
	*sql.Tx
	statements map[string]*sql.Stmt
}

func (b *transactionStatements) statement(ctx context.Context, query string) (*sql.Stmt, error) {
	stmt := b.statements[query]
	if stmt == nil {
		var err error
		stmt, err = b.Tx.PrepareContext(ctx, query)
		if err != nil {
			return nil, err
		}
		b.statements[query] = stmt
	}
	return stmt, nil
}

func (b *transactionStatements) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	stmt, err := b.statement(ctx, query)
	if err != nil {
		return nil, err
	}
	return stmt.ExecContext(ctx, args...)
}

// Repeated singleton reads share the transaction-owned statement cache.
// Other checked query owners use the ordinary direct read.
func scanCatalogueRow(ctx context.Context, q catalogueQuery, query string, args []any, dest ...any) error {
	if batch, ok := q.(*transactionStatements); ok {
		stmt, err := batch.statement(ctx, query)
		if err != nil {
			return err
		}
		return stmt.QueryRowContext(ctx, args...).Scan(dest...)
	}
	return q.QueryRowContext(ctx, query, args...).Scan(dest...)
}

func (b *transactionStatements) close() {
	for _, stmt := range b.statements {
		_ = stmt.Close()
	}
}

// All accepted observations, pending identities, scope and generation change
// in one transaction. This function does not perform network or filesystem
// work. Caller serializes control and publication for this podcast.
func mergeCatalogueFeed(ctx context.Context, c *catalogue, podcast string, scope feedScope, feed *RSSFeed) error {
	e := commitCatalogueFeed(ctx, c, podcast, scope, feed, nil)
	if errors.Is(e, errIdentityCapacity) {
		if proofErr := revalidateCapacityLimitedFeed(ctx, c, podcast, scope, feed); proofErr != nil {
			return proofErr
		}
	}
	return e
}

// growth is the most that saving a feed adds to the catalogue, as measured
// with room to spare. Texts and declarations are kept in several forms, and
// each episode has rows and index entries of its own.
func (f *RSSFeed) growth() (n int64) {
	for i := range f.Channel.Items {
		n += 4*int64(f.Channel.Items[i].keptSize()) + 6<<10
	}
	return n
}

// For a new subscription, create its row and folder claim in the same
// transaction as the first accepted snapshot and full redaction context.
func commitCatalogueFeed(ctx context.Context, c *catalogue, podcast string, scope feedScope, feed *RSSFeed, create func(*sql.Tx) error) error {
	return commitCatalogueFeedReconciled(ctx, c, podcast, scope, feed, create, nil)
}

func commitCatalogueFeedReconciled(ctx context.Context, c *catalogue, podcast string, scope feedScope, feed *RSSFeed, create func(*sql.Tx) error, confirmation *reconciliationConfirmation) error {
	if !validNewLocator(scope.requested) || !validNewLocator(scope.effective) {
		return errOutboundPolicy
	}
	if e := prepareFeedIdentities(ctx, c, podcast, feed, create != nil); e != nil {
		return e
	}
	groups, order, hash, e := validatedFeedObservations(feed)
	if e != nil {
		return e
	}
	privacy := collectFeedPrivacy(feed, scope.requested, scope.effective)
	if privacy.refusal != nil {
		return privacy.refusal
	}
	hint := feedRelocationHint(feed, scope.requested, scope.effective)
	etag := boundedValidator(scope.validators.ETag)
	lm := usableLastModified(scope.validators.LastModified, scope.requested)
	if feed.partial {
		etag, lm = "", "" // read the feed again in full next time
	}
	if confirmation != nil && confirmation.token == "" && confirmation.snapshot != hash {
		return errStaleReconciliation
	}
	var carried *carriedItems
	// Unchanged accepted snapshots can refresh validators without reallocating identities.
	if create == nil && confirmation == nil {
		var before feedControl
		var limited, scanned, incomplete bool
		var oldHint relocationHint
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
			scanned, e = companionScanComplete(ctx, conn, podcast)
			if _, read := c.factsRead.Load(podcast); e == nil && !read {
				incomplete, e = feedFactsMissing(ctx, conn, podcast)
			}
			if e == nil {
				oldHint, e = currentRelocationHint(ctx, conn, podcast, before)
			}
			return e
		})
		if e != nil {
			return e
		}
		if !before.current(scope) {
			return errAcquisitionHeld
		}
		if scanned && !limited && !incomplete && before.accepted(scope) && before.hash == hash {
			if e = reconcileQuietIdentity(ctx, c, podcast, scope, groups); e != nil {
				return e
			}
			// Only a previously absent validator may be gained on a quiet poll.
			if (before.etag != "" || etag == "") && (before.lastModified != "" || lm == "") && oldHint == hint {
				return clearAcceptedFeedFailure(ctx, c, podcast, scope, hash)
			}
			return c.write(ctx, func(tx *sql.Tx) error {
				if oldHint != hint {
					if e := storeRelocationHint(ctx, tx, podcast, scope.source, scope.generation, hint); e != nil {
						return e
					}
				}
				return exactlyOne(tx.ExecContext(ctx, `UPDATE podcasts SET etag=coalesce(etag,?),last_modified=coalesce(last_modified,?),feed_failed_at=NULL,feed_failures=0,feed_failure_state='none' WHERE podcast_id=? AND source_generation=? AND generation=? AND snapshot_sha256=?`, dbText(etag), dbText(lm), podcast, scope.source, scope.generation, hash))
			})
		}
	}
	if create == nil && confirmation == nil {
		if carried, e = loadCarriedItems(ctx, c, podcast, scope); e != nil {
			return e
		}
	}
	// All subsequent identity, evidence and accepted-snapshot changes share one transaction.
	e = c.writeLarge(ctx, feed.growth(), func(tx *sql.Tx) error {
		if create != nil {
			if e := create(tx); e != nil {
				return e
			}
		}
		p, e := loadFeedControl(ctx, tx, podcast)
		if e != nil {
			return e
		}
		if confirmation != nil {
			if p.source != confirmation.source || p.generation != confirmation.generation || p.locator != confirmation.original || p.held != "" || p.filters.Retired {
				return errStaleReconciliation
			}
			if p.locator != scope.requested {
				if e = rotateCatalogueSourceTx(ctx, tx, podcast, p, scope.requested); e != nil {
					return e
				}
				p, e = loadFeedControl(ctx, tx, podcast)
				if e != nil {
					return e
				}
			}
		}
		if (confirmation == nil && !p.current(scope)) || (confirmation != nil && (p.held != "" || p.source != scope.source || p.generation != scope.generation || p.locator != scope.requested)) || p.generation == math.MaxInt64 {
			return errAcquisitionHeld
		}
		// A prepared or acquiring intent must reconcile before accepting a
		// new generation. Never invalidate a publication in the middle.
		var inflight bool
		if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM intents i JOIN episodes e ON e.episode_id=i.episode_id WHERE e.podcast_id=? AND i.held_reason IS NULL)`, podcast).Scan(&inflight); e != nil || inflight {
			return errAcquisitionHeld
		}
		audio, e := newAudioLocators(ctx, tx, podcast, feed, privacy)
		if e != nil {
			return e
		}
		if e = retainFeedPrivacy(ctx, tx, podcast, privacy, p); e != nil {
			return e
		}
		if e = audio.record(ctx, tx, podcast, feed.partial, time.Now()); e != nil {
			return e
		}
		f := p.filters
		filters := CompileSkipPatterns(f.SkipPatterns)
		skipped := func(ep EpisodeEntry) bool {
			return excludedByAcquisitionFilters(filters, f.DownloadAfter, ep.Title, ep.Description, ep.PubDate)
		}
		// Episodes that an incomplete read does not show may still be in the feed.
		var unknownSince map[string]bool
		if !feed.partial {
			if unknownSince, e = undatedAbsences(ctx, tx, podcast); e != nil {
				return e
			}
			if _, e = tx.ExecContext(ctx, `UPDATE episodes SET availability='absent' WHERE podcast_id=? AND availability='present'`, podcast); e != nil {
				return e
			}
		}
		var latest publicationDate
		if e = tx.QueryRowContext(ctx, `SELECT first_published,first_published_subms FROM episodes WHERE podcast_id=? AND ordinal IS NOT NULL AND first_published IS NOT NULL ORDER BY first_published DESC,first_published_subms DESC LIMIT 1`, podcast).Scan(&latest.ms, &latest.subms); e != nil && !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		lastDate := latest.Time()
		companions := newCompanionBatch()

		var newItems []catalogueObservation
		budget := &observationBudget{}
		// Queue evidence writes for the net-capacity phase, after allocation
		// has released any resolved records. Queueing cannot fail.
		var deferredEvidence []func() error
		deferEvidence := func(write func() error) {
			deferredEvidence = append(deferredEvidence, write)
		}
		matches, competing, e := currentPublisherMatches(ctx, tx, podcast, groups, order)
		if e != nil {
			return e
		}
		plan, e := planPublisherReconciliation(ctx, tx, podcast, p, groups, order, matches, competing, lastDate)
		if e != nil {
			return e
		}
		var distinct map[string]bool
		newMappings := map[string]bool{}
		if confirmation != nil {
			for k := range plan.entries {
				newMappings[k] = true
			}
			distinct, e = applyPublisherConfirmation(ctx, tx, podcast, p, scope, hash, &plan, matches, confirmation)
			if e != nil {
				return e
			}
		}
		writes := &transactionStatements{Tx: tx, statements: make(map[string]*sql.Stmt)}
		defer writes.close()
		if e = carried.admit(ctx, tx, podcast, p); e != nil {
			return e
		}
		facts, e := loadFeedFacts(ctx, tx, podcast)
		if e != nil {
			return e
		}
		// Match existing identities first; collect only eligible unallocated items.
		for _, key := range order {
			variants := groups[key]
			ep := variants[0].ep
			found := matches[key]
			if entry, isDeferred := plan.entries[key]; isDeferred && len(found) == 0 {
				for _, variant := range variants {
					if !validNewLocator(variant.ep.EnclosureURL) {
						continue
					}
					entry.kind, entry.value = reconciliationKey(variant.ep)
					entry.observation = variant
					if e = retainPublisherDeferral(ctx, writes, podcast, p.source, p.generation+1, entry); e != nil {
						return e
					}
				}
				continue
			}
			if len(variants) > 1 || len(found) > 1 || len(found) == 1 && competing[found[0].id] > 1 {
				deferEvidence(func() error {
					return holdMatchedObservation(ctx, tx, podcast, p.source, found, variants, "identity-conflict", budget)
				})
				continue
			}
			if len(found) == 1 {
				m := found[0]
				replaced, e := observeAudioChange(ctx, writes, podcast, m, ep, time.Now())
				if e != nil {
					return e
				}
				if ep.EnclosureURL == "" || !replaced && !sameDeclaredEpisode(m, ep, p.source) && !corroborateCatalogue(m, ep, p.source) {
					if e = holdMatchedObservation(ctx, tx, podcast, p.source, found, variants, "identity-uncertain", budget); e != nil {
						return e
					}
					continue
				}
				if e = facts.record(ctx, writes, m.id, declaredFacts(variants[0].item)); e != nil {
					return e
				}
				// Update the advisory observation, never the acquired byte identity,
				// only when the exact accepted identity is independently corroborated.
				_, validLength, e := itemAdvisoryLength(variants[0].item)
				if e != nil {
					return e
				}
				if validLength && stableAdvisoryIdentity(m, ep, p.source) {
					if _, e = writes.ExecContext(ctx, `UPDATE episodes SET advisory_length=? WHERE episode_id=? AND NOT EXISTS(SELECT 1 FROM intents WHERE episode_id=episodes.episode_id)`, dbPositive(ep.EnclosureLength), m.id); e != nil {
						return e
					}
				}

				if e = recordAudioAlternate(ctx, writes, m.id, p.source, p.generation+1, scope.effective, variants[0].item); e != nil {
					return e
				}
				// Per-episode policy must not carry over to another item. Only
				// the locator map is shared across the accepted snapshot.
				episodeCompanions := companionBatch{
					locators:           companions.locators,
					corroborated:       replaced || independentlyCorroborated(m, ep, p.source),
					preserveHistorical: confirmation != nil && (newMappings[key] && m.confirmed || confirmation.original != scope.requested),
				}
				if m.phase == "archived" {
					if e = recordPublisherProjection(ctx, writes, podcast, m.id, p.source, p.generation+1, ep); e != nil {
						return e
					}
				}
				same, e := carried.take(m, variants[0].item)
				if e != nil {
					return e
				}
				if !same {
					if e = recordEpisodeCompanions(ctx, writes, &episodeCompanions, podcast, m.id, p.source, p.generation+1, scope.effective, variants[0].item); e != nil {
						return e
					}
				}

				// A fresh singleton must independently corroborate the immutable
				// first identity before removing an earlier contradiction. An
				// unchanged locator alone is not sufficient after a conflict.

				independent := independentlyCorroborated(m, ep, p.source)
				if independent || replaced {
					if independent {
						if e = recordLocatorRevalidation(ctx, writes, m, ep, p.source, p.generation+1); e != nil {
							return e
						}
					}
					if e = clearMatchedObservation(ctx, writes, podcast, m, ep, p.source, skipped(ep)); e != nil {
						return e
					}
					if m.errorCode == "identity-conflict" || m.errorCode == "identity-uncertain" {
						// Reopen only never-published work; archived identity and
						// bytes remain immutable and must be verified separately.
						continue
					}
				}

				if m.phase == "archived" || m.phase == "held" || m.errorCode != "" {
					if m.phase == "held" {
						if _, e = writes.ExecContext(ctx, `UPDATE episodes SET title=?,description=?,published=?,published_subms=? WHERE episode_id=? AND final_sha256 IS NULL AND NOT EXISTS(SELECT 1 FROM intents WHERE episode_id=episodes.episode_id)`, ep.Title, ep.Description, dbTime(ep.PubDate), dbSubms(ep.PubDate), m.id); e != nil {
							return e
						}
					}
					if _, e = writes.ExecContext(ctx, `UPDATE episodes SET availability='present' WHERE episode_id=?`, m.id); e != nil {
						return e
					}

					continue
				}
				phase := "pending"
				if skipped(ep) {
					phase = "skipped"
				}
				resume, e := addressRenewed(ctx, writes, m, ep.EnclosureURL, p.source)
				if e != nil {
					return e
				}
				// All known locators are retained in private_locators before
				// committing the snapshot. Privacy holds remain sticky.
				if _, e = writes.ExecContext(ctx, `UPDATE episodes SET availability='present',phase=?,title=?,description=?,published=?,published_subms=?,advisory_length=CASE WHEN current_locator IS ? THEN coalesce(advisory_length,?) ELSE ? END,current_locator=?,locator_source_generation=? WHERE episode_id=? AND phase IN ('pending','skipped')`, phase, ep.Title, ep.Description, dbTime(ep.PubDate), dbSubms(ep.PubDate), ep.EnclosureURL, dbPositive(ep.EnclosureLength), dbPositive(ep.EnclosureLength), ep.EnclosureURL, p.source, m.id); e != nil {
					return e
				}
				if e = resume(); e != nil {
					return e
				}
				continue
			}
			if ep.EnclosureURL == "" || ep.IdentityKind == "locator" && (ep.PubDate.IsZero() || ep.Title == "") {
				deferEvidence(func() error {
					return insertFeedObservation(ctx, tx, podcast, "", p.source, "unresolved", "insufficient-identity", variants[0].item, budget)
				})
				continue
			}

			blocked, err := unallocatedOverflow(ctx, tx, podcast, ep, p.source)
			if err != nil {
				return err
			}
			if blocked {
				deferEvidence(func() error {
					return insertFeedObservation(ctx, tx, podcast, "", p.source, "unresolved", "historical-ambiguity", variants[0].item, budget)
				})
				continue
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

				resolved, err := corroborateUnallocated(ctx, tx, podcast, ep, p.source)
				if err != nil {
					return err
				}
				if resolved {
					newItems = append(newItems, variants[0])
				} else {
					deferEvidence(func() error {
						return insertFeedObservation(ctx, tx, podcast, "", p.source, "unresolved", "historical-ambiguity", variants[0].item, budget)
					})
				}
				continue
			}
			newItems = append(newItems, variants[0])
		}
		if e = carried.carry(ctx, tx, podcast, p); e != nil {
			return e
		}
		// Allocate new identities in stable publication-date order.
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
			if p.indexUnknown {
				deferEvidence(func() error {
					return insertFeedObservation(ctx, tx, podcast, "", p.source, "unresolved", "index-history-unavailable", v.item, budget)
				})
				continue
			}

			blocked, err := unallocatedOverflow(ctx, tx, podcast, ep, p.source)
			if err != nil {
				return err
			}
			if blocked {
				continue
			}

			if p.next > math.MaxUint32 {
				deferEvidence(func() error {
					return insertFeedObservation(ctx, tx, podcast, "", p.source, "unresolved", "ordinal-overflow", v.item, budget)
				})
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
			publishedMillis := dbTime(ep.PubDate)
			publishedSubms := dbSubms(ep.PubDate)
			advisoryLength := dbPositive(ep.EnclosureLength)
			if _, e = writes.ExecContext(ctx, `INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,exact_locator,first_title,first_published,first_published_subms,advisory_length,current_locator,locator_source_generation,title,description,published,published_subms,availability,phase,ordinal,backfill) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,'present',?,?,?)`,
				id, podcast, time.Now().UnixMilli(),
				kind, guid, ep.EnclosureURL, ep.Title, publishedMillis, publishedSubms,
				advisoryLength, ep.EnclosureURL, p.source,
				ep.Title, ep.Description, publishedMillis, publishedSubms,
				phase, p.next, backfill); e != nil {
				return e
			}

			if _, e = writes.ExecContext(ctx, `DELETE FROM identity_overflow WHERE podcast_id=? AND identity_sha256=?`, podcast, compactIdentity(ep.GUID, ep.EnclosureURL, ep.IdentityKind == "locator")); e != nil {
				return e
			}
			if _, e = writes.ExecContext(ctx, `DELETE FROM observations WHERE podcast_id=? AND episode_id IS NULL AND kind IN ('conflict','unresolved') AND identity_guid IS ? AND (identity_guid IS NOT NULL OR identity_locator=?)`, podcast, guid, ep.EnclosureURL); e != nil {
				return e
			}

			if e = facts.record(ctx, writes, id, declaredFacts(v.item)); e != nil {
				return e
			}
			if e = recordAudioAlternate(ctx, writes, id, p.source, p.generation+1, scope.effective, v.item); e != nil {
				return e
			}
			episodeCompanions := companionBatch{locators: companions.locators, corroborated: true, newEpisode: true}
			if e = recordEpisodeCompanions(ctx, writes, &episodeCompanions, podcast, id, p.source, p.generation+1, scope.effective, v.item); e != nil {
				return e
			}

			p.next++
		}
		// Release proven records before reserving new evidence. Recount after
		// allocation so the transaction uses net capacity rather than order.
		shared := make(map[string]bool)
		for _, item := range feed.Channel.Items {
			if item.SharedGUID != "" && !shared[item.SharedGUID] {
				shared[item.SharedGUID] = true
				if e = clearSharedConflict(ctx, writes, podcast, item.SharedGUID); e != nil {
					return e
				}
			}
		}
		if len(deferredEvidence) > 0 {
			*budget = observationBudget{}
			for _, writeEvidence := range deferredEvidence {
				if e = writeEvidence(); e != nil {
					return e
				}
			}
		}
		// An explicit distinct-acquisition authorization is atomic with actual
		// ordinary allocation. A blocked or contradictory item cannot silently
		// lose its deferral or partially consume a confirmation.
		for key := range distinct {
			found, err := lookupFeedIdentity(ctx, tx, podcast, groups[key][0].ep)
			if err != nil {
				return err
			}
			if len(found) != 1 || found[0].confirmed {
				return errStaleReconciliation
			}
		}
		// Exact accepted items and their complete known private context are
		// committed with the new generation. Overflow rejects the snapshot.
		if _, e = writes.ExecContext(ctx, `DELETE FROM accepted_items WHERE podcast_id=?`, podcast); e != nil {
			return e
		}
		for i, item := range feed.Channel.Items {
			raw, e := json.Marshal(item)
			if e != nil || len(raw) > maxAcceptedItem {
				return errXMLBounds
			}
			if _, e = writes.ExecContext(ctx, `INSERT INTO accepted_items(podcast_id,item_ordinal,raw_item) VALUES(?,?,?)`, podcast, i, raw); e != nil {
				return e
			}
		}

		if e = recordAbsences(ctx, tx, podcast, unknownSince, !feed.partial, time.Now()); e != nil {
			return e
		}
		if e = recordDamagedEntries(ctx, tx, podcast, p.source, feed.omitted); e != nil {
			return e
		}
		companions.preserveHistorical = plan.bulk || confirmation != nil && (confirmation.original != scope.requested || confirmation.mappings)
		if e = recordShowCompanions(ctx, writes, companions, podcast, p.source, p.generation+1, scope.effective, feed.Channel); e != nil {
			return e
		}
		if e = companions.retain(ctx, tx, podcast); e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, `INSERT INTO companion_scans(podcast_id) VALUES(?) ON CONFLICT DO NOTHING`, podcast); e != nil {
			return e
		}

		if _, e = tx.ExecContext(ctx, `INSERT INTO publisher_show_origin(podcast_id,source_generation,generation,title,author,description) VALUES(?,?,?,?,?,?) ON CONFLICT(podcast_id) DO NOTHING`, podcast, p.source, p.generation+1, feed.Channel.Title, feed.Channel.Author(), feed.Channel.Description); e != nil {
			return e
		}
		image := feed.Channel.ImageURL()
		unknown := p.metadataUnknown

		if _, e = tx.ExecContext(ctx, `DELETE FROM feed_capacity_limits WHERE podcast_id=?`, podcast); e != nil {
			return e
		}

		next := p.generation + 1
		if e = storeRelocationHint(ctx, tx, podcast, p.source, next, hint); e != nil {
			return e
		}
		return exactlyOne(tx.ExecContext(ctx, `UPDATE podcasts SET generation=?,accepted_source_generation=?,accepted_generation=?,snapshot_sha256=?,validator_requested=?,validator_effective=?,validator_representation=?,validator_auth_generation=?,etag=?,last_modified=?,title=?,author=?,description=?,cover_failed_at=CASE WHEN image_url!=? THEN NULL ELSE cover_failed_at END,cover_failures=CASE WHEN image_url!=? THEN 0 ELSE cover_failures END,cover_failure_state=CASE WHEN image_url!=? THEN 'none' ELSE cover_failure_state END,image_url=?,show_guid=?,audio_formats_offered=?,metadata_history_unknown=?,next_ordinal=?,observed_item_count=?,feed_pages=?,complete=?,last_changed_at=?,feed_failed_at=NULL,feed_failures=0,feed_failure_state='none' WHERE podcast_id=? AND source_generation=? AND generation=?`,
			next, p.source, next, hash,
			scope.requested, scope.effective, feedRepresentation, p.source, dbText(etag), dbText(lm),
			feed.Channel.Title, feed.Channel.Author(), feed.Channel.Description,
			image, image, image, image, dbText(feed.Channel.show.guid()), offeredAudioFormatList(feed),
			unknown, p.next, len(feed.Channel.Items), max(1, feed.pages), feed.Channel.complete(), time.Now().UnixMilli(),
			podcast, p.source, p.generation))
	})
	if e == nil {
		c.recordedFeeds.Store(podcast, scope.source)
		c.factsRead.Store(podcast, true)
	}
	return e
}

// Reject a 304 without a durable accepted snapshot of the same effective
// scope. Existing validators are preserved; gain only missing ones. The
// checked runtime path cannot reach this method on an unsolicited 304.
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
		return clearAcceptedFeedFailure(ctx, c, podcast, scope, p.hash)
	}
	return c.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE podcasts SET etag=coalesce(etag,?),last_modified=coalesce(last_modified,?),feed_failed_at=NULL,feed_failures=0,feed_failure_state='none' WHERE podcast_id=? AND source_generation=? AND generation=? AND snapshot_sha256=?`, dbText(etag), dbText(lm), podcast, p.source, p.generation, p.hash))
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
		return rotateCatalogueSourceTx(ctx, tx, podcast, p, locator)
	})
}

func rotateCatalogueSourceTx(ctx context.Context, tx *sql.Tx, podcast string, p feedControl, locator string) error {
	if !validNewLocator(locator) {
		return errSettings
	}
	var e error
	if p.source == math.MaxInt64 || p.generation == math.MaxInt64 || p.locator == locator {
		return errSettings
	}
	// Check the exact requested source under the same serialized write as
	// creation and rotation. Effective URLs and distinct signed URLs are
	// not interchangeable subscription identities.
	var occupied bool
	if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM podcasts WHERE source_url=? AND podcast_id!=?)`, locator, podcast).Scan(&occupied); e != nil {
		return e
	}
	if occupied {
		return errOccupied
	}
	var busy bool
	if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM intents i JOIN episodes e ON e.episode_id=i.episode_id WHERE e.podcast_id=? AND i.held_reason IS NULL)`, podcast).Scan(&busy); e != nil || busy {
		return errAcquisitionHeld
	}
	if e = retainPrivateLocators(ctx, tx, podcast, map[string]bool{p.image: true}); e != nil {
		return e
	}
	if e = retainLocatorRole(ctx, tx, podcast, map[string]bool{p.locator: true, locator: true}, locatorRoleFeed); e != nil {
		return e
	}
	if e = forgetRefusals(ctx, tx, podcast); e != nil {
		return e
	}
	if _, e = tx.ExecContext(ctx, `DELETE FROM server_answers WHERE podcast_id=?`, podcast); e != nil {
		return e
	}
	if feedOrigin(p.locator) != feedOrigin(locator) {
		// A login belongs to the server it was entered for.
		if e = storeFeedLogin(ctx, tx, podcast, nil); e != nil {
			return e
		}
	}
	if _, e = tx.ExecContext(ctx, `DELETE FROM accepted_items WHERE podcast_id=?`, podcast); e != nil {
		return e
	}
	return exactlyOne(tx.ExecContext(ctx, `UPDATE podcasts SET source_url=?,source_generation=source_generation+1,generation=generation+1,feed_failed_at=NULL,feed_failures=0,feed_failure_state='none',cover_failed_at=NULL,cover_failures=0,cover_failure_state='none',accepted_source_generation=NULL,accepted_generation=NULL,snapshot_sha256=NULL,validator_requested=NULL,validator_effective=NULL,validator_representation=NULL,validator_auth_generation=NULL,etag=NULL,last_modified=NULL WHERE podcast_id=?`, locator, podcast))
}

// Retain the complete known locator history without an aggregate limit.
// A bounded incoming snapshot and the per-record schema limit protect
// ingestion. A storage failure rejects the enclosing transaction. Preserve
// the existing restricted-context policy: an interrupted or incomplete
// history remains restricted and receives no new locator records.
func retainPrivateLocators(ctx context.Context, tx *sql.Tx, podcast string, values map[string]bool) error {
	for v := range values {
		if e := locatorUsed(ctx, tx, podcast, v); e != nil {
			return e
		}
	}
	return retainLocatorRole(ctx, tx, podcast, values, locatorRoleLocator)
}

const (
	locatorRoleFeed    = "feed" // the subscription's own address, now or earlier
	locatorRoleLocator = "locator"
	locatorRoleLink    = "link"
)

// A retained address only ever becomes stricter: a locator observation
// upgrades an earlier link, the feed's own address upgrades both, and a later
// weaker observation never relaxes it.
func retainLocatorRole(ctx context.Context, tx *sql.Tx, podcast string, values map[string]bool, role string) error {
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
	stmt, e := tx.PrepareContext(ctx, `INSERT INTO private_locators(podcast_id,value,role) VALUES(?,?,?) ON CONFLICT(podcast_id,value) DO UPDATE SET role=excluded.role WHERE role='link' AND excluded.role<>'link' OR role='locator' AND excluded.role='feed'`)
	if e != nil {
		return e
	}
	defer stmt.Close()
	for v := range values {
		if v == "" {
			continue
		}
		if _, e = stmt.ExecContext(ctx, podcast, v, role); e != nil {
			return e
		}
	}
	return nil
}

// Older snapshots can contain original artwork without role evidence. A
// normal unconditional refresh must observe the current declaration before
// the quiet-poll shortcut (or a 304) can skip recording its association.
func companionScanComplete(ctx context.Context, q catalogueQuery, podcast string) (bool, error) {

	var scanned bool
	query := `SELECT EXISTS(SELECT 1 FROM companion_scans WHERE podcast_id=?1) AND EXISTS(SELECT 1 FROM artwork_roles WHERE podcast_id=?1 AND episode_key='')`

	e := q.QueryRowContext(ctx, query, podcast).Scan(&scanned)
	return scanned, e
}
